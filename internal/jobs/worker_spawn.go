package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/apiroutes"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

const WorkerLaunchSchemaSQL = `CREATE TABLE worker_launches (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 instance_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 host TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('codex','claude')),
 state TEXT NOT NULL CHECK(state IN ('pending','claimed','started','failed','unknown')),
 reason TEXT NOT NULL DEFAULT '',
 chat_id TEXT NOT NULL DEFAULT '',
 launch_json TEXT NOT NULL,
 claim_key TEXT NOT NULL DEFAULT '',
 created_unix INTEGER NOT NULL,
 claimed_unix INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(project_id,id),
 UNIQUE(project_id,worker_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
);`

const WorkerLaunchQueueIndexSQL = `CREATE INDEX worker_launch_queue ON worker_launches(project_id,instance_id,host,created_unix,id) WHERE state='pending'`

const (
	launchMaxPending  = time.Hour
	launchResultGrace = 2 * time.Minute
)

func registerWorkerSpawn(mux apiroutes.Registrar, store *core.Store, config registration) {
	const project = "/api/v1/projects/{project_id}"
	apiroutes.Client(mux).HandleFunc("POST "+project+"/workers/spawn", spawnWorker(store, config))
	host := apiroutes.Private(mux)
	host.HandleFunc("GET "+project+"/wake/launches/next", nextWorkerLaunch(store))
	host.HandleFunc("POST "+project+"/wake/launches/{launch_id}/claim", claimWorkerLaunch(store))
	host.HandleFunc("POST "+project+"/wake/launches/{launch_id}/finish", finishWorkerLaunch(store))
}

func spawnWorker(store *core.Store, config registration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Write, like worker creation and job assignment: a launch only runs
		// on a host whose operator opted the project in with spawn_roots, and
		// the host's own claim/finish routes stay manager-only.
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err := core.QueryKeys(r, "invalid_query"); err != nil {
			core.WriteError(w, err)
			return
		}
		var req workerspawn.Request
		if err := core.ReadJSONLimit(w, r, &req, workerspawn.MaxRequestBytes); err != nil {
			core.WriteError(w, err)
			return
		}
		req.Host = strings.ToLower(req.Host)
		if !req.Valid() || !validRoleBrief(req.RoleBrief) {
			core.WriteError(w, core.Fail("validation_failed", "Supply a name, role brief, valid host and launch settings, and either a title and brief for a new job or an existing job ID with its current revision.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		raw, err := store.Mutate(r.Context(), scope, core.Mutation{
			Operation: "workers.spawn", Target: "workers", Key: key, Request: req,
		}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return provisionWorkerLaunch(ctx, tx, store.InstanceID(), scope, config, req)
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var result workerspawn.Receipt
		if err = json.Unmarshal(raw, &result); err == nil {
			err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
				return readWorkerLaunchResult(ctx, tx, scope.ProjectID, store.InstanceID(), &result)
			})
		}
		if err != nil {
			core.WriteError(w, core.Fail("outcome_unknown", "The launch receipt was unavailable. Replay the original request and key to recover it.", 503))
			return
		}
		core.WriteJSON(w, http.StatusOK, result)
	}
}

func provisionWorkerLaunch(ctx context.Context, tx *sql.Tx, instance string, scope core.Scope, config registration, req workerspawn.Request) (workerspawn.Receipt, error) {
	var result workerspawn.Receipt
	if scope.WorkerID != "" {
		if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, scope.WorkerID); err != nil {
			return result, err
		}
	}
	if req.JobID != "" {
		current, err := readJob(ctx, tx, scope.ProjectID, req.JobID)
		if err != nil {
			return result, err
		}
		if current.Revision != req.ExpectedRevision {
			return result, revisionConflict(current.Revision)
		}
		if current.Status != "active" {
			return result, core.Fail("job_not_active", "Only an active job can start a new worker chat.", 409)
		}
	}
	worker, err := core.InsertWorker(ctx, tx, scope, req.Name)
	if err != nil {
		return result, err
	}
	if err := storeRoleBrief(ctx, tx, scope, worker, 1, req.RoleBrief); err != nil {
		return result, err
	}
	var assigned receipt
	if req.JobID == "" {
		assigned, err = insertJob(ctx, tx, scope, createRequest{Title: req.Title, Brief: req.Brief, WorkerID: worker, Status: "active"})
	} else {
		assigned, err = applyJobEdit(ctx, tx, scope, req.JobID, editRequest{ExpectedRevision: req.ExpectedRevision, WorkerID: &worker}, config.publicProjection)
	}
	if err != nil {
		return result, err
	}

	result = workerspawn.Receipt{LaunchID: core.NewID("worker_launch"), WorkerID: worker, JobID: assigned.ID, Host: req.Host, Kind: req.Kind, State: "pending"}
	launch := req.Launch(workerFirstMessage(scope, result, req))
	payload, err := json.Marshal(launch)
	if err != nil {
		return result, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO worker_launches(project_id,id,instance_id,worker_id,job_id,host,kind,state,launch_json,created_unix)
		VALUES(?,?,?,?,?,?,?,'pending',?,?)`, scope.ProjectID, result.LaunchID, instance, worker, assigned.ID, req.Host, req.Kind, string(payload), time.Now().Unix()); err != nil {
		return result, err
	}
	return result, core.AppendEvent(ctx, tx, scope, core.WorkerLaunchQueuedEvent, result.LaunchID, 1, struct{}{})
}

func workerFirstMessage(scope core.Scope, result workerspawn.Receipt, req workerspawn.Request) string {
	sessionVariable := "$CODEX_THREAD_ID"
	if req.Kind == "claude" {
		sessionVariable = "$CLAUDE_CODE_SESSION_ID"
	}
	msg := fmt.Sprintf(`You are the FireController worker %q (%s) in project %s. On every FireController MCP call, use project %q and as_worker %q. Other workers' connectors or configuration entries in this environment are not yours.

1. Run doctor and read your role brief. Claim wakes for this chat with worker_wake_location_claim. Use kind %s, target %s, and host %q.
2. Read job %s with job_read. Follow the assigned brief and record progress with job_update using the current revision and an explicit idempotency key.
3. Complete the job when verified, or record what blocks it, then report the result`, req.Name, result.WorkerID, scope.ProjectID, scope.ProjectID, result.WorkerID, req.Kind, sessionVariable, result.Host, result.JobID)
	if scope.WorkerID != "" {
		msg += fmt.Sprintf(" via inbox_send to the worker who spawned you (%s).", scope.WorkerID)
	} else {
		msg += " via inbox_send to the project contact (recipient project)."
	}
	if req.ExtraInstructions != "" {
		msg += "\n\nAdditional instructions from the requester:\n" + req.ExtraInstructions
	}
	return msg
}

func readWorkerLaunchResult(ctx context.Context, tx *sql.Tx, project, instance string, result *workerspawn.Receipt) error {
	var origin string
	var created, claimed int64
	err := tx.QueryRowContext(ctx, `SELECT instance_id,state,reason,chat_id,created_unix,claimed_unix
		FROM worker_launches WHERE project_id=? AND id=?`, project, result.LaunchID).
		Scan(&origin, &result.State, &result.Reason, &result.ChatID, &created, &claimed)
	if err != nil {
		return err
	}
	now := time.Now()
	switch {
	case result.State == "pending" && origin != instance:
		result.State, result.Reason = "failed", "instance_changed"
	case result.State == "pending" && created <= now.Add(-launchMaxPending).Unix():
		result.State, result.Reason = "failed", "host_unavailable"
	case result.State == "claimed" && (origin != instance || claimed <= now.Add(-launchResultGrace).Unix()):
		result.State, result.Reason = "unknown", "result_unreported"
	}
	return nil
}

func nextWorkerLaunch(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.WakeManagerScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		q, err := core.QueryKeys(r, "invalid_query", "host")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		host := strings.ToLower(q.Get("host"))
		if !workerspawn.Token(host, 253) {
			core.WriteError(w, core.Fail("validation_failed", "Supply one valid host.", 400))
			return
		}
		result, err := store.WaitForWorkerLaunch(r.Context(), scope, workerspawn.HostWaitSeconds*time.Second, func() (string, error) {
			var next string
			err := store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
				err := tx.QueryRowContext(ctx, `SELECT id FROM worker_launches
					WHERE project_id=? AND instance_id=? AND host=? AND state='pending' AND created_unix>?
					ORDER BY created_unix,id LIMIT 1`, scope.ProjectID, store.InstanceID(), host, time.Now().Add(-launchMaxPending).Unix()).Scan(&next)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			})
			return next, err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, struct {
			LaunchID string `json:"launch_id"`
		}{result})
	}
}

func claimWorkerLaunch(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host string `json:"host"`
		}
		scope, id, key, err := workerLaunchRequest(w, r, store, &req)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		req.Host = strings.ToLower(req.Host)
		if !workerspawn.Token(req.Host, 253) {
			core.WriteError(w, core.Fail("validation_failed", "Supply one valid host.", 400))
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{
			Operation: "worker.launch.claim", Target: id, Key: key, Request: req,
		}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return takeWorkerLaunch(ctx, tx, scope.ProjectID, store.InstanceID(), id, req.Host, key)
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, result)
	}
}

func takeWorkerLaunch(ctx context.Context, tx *sql.Tx, project, instance, id, host, key string) (workerspawn.Claim, error) {
	var payload string
	var eligible bool
	now := time.Now()
	where := ` WHERE project_id=? AND instance_id=? AND id=? AND host=? AND state='pending' AND created_unix>?`
	args := []any{project, instance, id, host, now.Add(-launchMaxPending).Unix()}
	err := tx.QueryRowContext(ctx, `SELECT launch_json, EXISTS(
		SELECT 1 FROM jobs j JOIN workers w ON w.project_id=j.project_id AND w.id=j.worker_id
		WHERE j.project_id=worker_launches.project_id AND j.id=worker_launches.job_id AND w.id=worker_launches.worker_id AND j.status='active'
		AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)
		AND NOT EXISTS(SELECT 1 FROM worker_pause_state p WHERE p.project_id=w.project_id AND p.worker_id=w.id AND p.paused<>0)
	) FROM worker_launches`+where, args...).Scan(&payload, &eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return workerspawn.Claim{}, nil
	}
	if err != nil {
		return workerspawn.Claim{}, err
	}
	if !eligible {
		_, err = tx.ExecContext(ctx, `UPDATE worker_launches SET state='failed',reason='worker_or_job_unavailable',launch_json=''`+where, args...)
		return workerspawn.Claim{}, err
	}
	var launch workerspawn.Launch
	if err = json.Unmarshal([]byte(payload), &launch); err != nil || !launch.Valid() || launch.Host != host {
		return workerspawn.Claim{}, core.Fail("storage_unavailable", "The stored worker launch is unavailable.", 500)
	}
	_, err = tx.ExecContext(ctx, `UPDATE worker_launches SET state='claimed',claim_key=?,claimed_unix=?,launch_json=''`+where, append([]any{key, now.Unix()}, args...)...)
	return workerspawn.Claim{Launch: &launch}, err
}

func finishWorkerLaunch(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workerspawn.Finish
		scope, id, key, err := workerLaunchRequest(w, r, store, &req)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		req.Host = strings.ToLower(req.Host)
		if !req.Valid() {
			core.WriteError(w, core.Fail("validation_failed", "Supply the claiming host, key and a valid launch result.", 400))
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{
			Operation: "worker.launch.finish", Target: id, Key: key, Request: req,
		}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			state := "started"
			switch req.Reason {
			case "directory_unavailable":
				state = "failed"
			case "launch_unconfirmed":
				state = "unknown"
			}
			res, err := tx.ExecContext(ctx, `UPDATE worker_launches SET state=?,reason=?,chat_id=?
				WHERE project_id=? AND instance_id=? AND id=? AND host=? AND claim_key=? AND state='claimed'`,
				state, req.Reason, req.ChatID, scope.ProjectID, store.InstanceID(), id, req.Host, req.Claim)
			if err != nil {
				return nil, err
			}
			count, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if count != 1 {
				return nil, core.Fail("launch_claim_unavailable", "The claiming host and key no longer hold this launch.", 409)
			}
			return struct{}{}, nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, result)
	}
}

func workerLaunchRequest(w http.ResponseWriter, r *http.Request, store *core.Store, dst any) (core.Scope, string, string, error) {
	scope, err := store.WakeManagerScope(r)
	if err != nil {
		return scope, "", "", err
	}
	id := r.PathValue("launch_id")
	if !workerspawn.Token(id, 128) {
		return scope, "", "", core.Fail("validation_failed", "Supply a valid launch ID.", 400)
	}
	if _, err := core.QueryKeys(r, "invalid_query"); err != nil {
		return scope, "", "", err
	}
	if err := core.ReadJSONLimit(w, r, dst, 2<<10); err != nil {
		return scope, "", "", err
	}
	key, err := core.IdempotencyKey(r, "idempotency_key_required")
	if err == nil && !workerspawn.Token(key, 128) {
		err = core.Fail("validation_failed", "Supply a valid host operation key.", 400)
	}
	return scope, id, key, err
}
