package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// wakeLocation is where a worker's agent last said it lives, so a local wake
// helper knows which chat to wake. Last claim wins; see docs/worker-wake.md.
type wakeLocation struct {
	WorkerID      string `json:"worker_id"`
	Revision      int64  `json:"revision"`
	Kind          string `json:"kind,omitempty"`
	Host          string `json:"host,omitempty"`
	Target        string `json:"target,omitempty"`
	ClaimedAt     string `json:"claimed_at,omitempty"`
	HostWake      bool   `json:"host_wake,omitempty"`
	ActorWorkerID string `json:"-"`
}

type wakeLocationClaim struct {
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Target   string `json:"target"`
	HostWake bool   `json:"host_wake,omitempty"`
}

const wakeLocationSchemaSQL = `CREATE TABLE worker_wake_locations (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 kind TEXT NOT NULL CHECK (kind IN ('codex','claude','routine')),
 host TEXT NOT NULL,
 target TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 claimed_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
);`

// HostWakeClaimSchemaSQL is the canonical v13 opt-in table. Existing workers are not enrolled on
// upgrade. The event sequence is the claim generation and its replay floor.
const HostWakeClaimSchemaSQL = `CREATE TABLE worker_host_wake_claims (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 generation INTEGER NOT NULL CHECK (generation >= 1),
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES worker_wake_locations(project_id,worker_id) ON DELETE CASCADE
);`

func wakeToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-:", r)) {
			return false
		}
	}
	return true
}

// validWakeClaim: a Codex or Claude Code chat names its machine; a claude.ai
// routine has no machine, since any helper holding its token can fire it.
func validWakeClaim(c wakeLocationClaim) bool {
	if c.HostWake && c.Kind != "codex" {
		return false
	}
	switch c.Kind {
	case "codex", "claude":
		return wakeToken(c.Host, 253) && wakeToken(c.Target, 200)
	case "routine":
		return c.Host == "" && strings.HasPrefix(c.Target, "trig_") && wakeToken(c.Target, 200)
	}
	return false
}

func readWakeLocation(ctx context.Context, tx *sql.Tx, project, worker string) (wakeLocation, error) {
	result := wakeLocation{WorkerID: worker}
	err := tx.QueryRowContext(ctx, `SELECT revision,kind,host,target,claimed_at,actor_worker_id,EXISTS(
            SELECT 1 FROM worker_host_wake_claims h WHERE h.project_id=l.project_id AND h.worker_id=l.worker_id)
            FROM worker_wake_locations l WHERE project_id=? AND worker_id=?`, project, worker).Scan(&result.Revision, &result.Kind, &result.Host, &result.Target, &result.ClaimedAt, &result.ActorWorkerID, &result.HostWake)
	if errors.Is(err, sql.ErrNoRows) {
		return wakeLocation{WorkerID: worker}, nil
	}
	if err != nil {
		return wakeLocation{}, err
	}
	if result.Revision < 1 || result.HostWake && result.Kind == "routine" || !validWakeClaim(wakeLocationClaim{Kind: result.Kind, Host: result.Host, Target: result.Target}) {
		return wakeLocation{}, core.Fail("storage_unavailable", "Stored wake location is unavailable.", http.StatusInternalServerError)
	}
	return result, nil
}

func wakeLocationWorker(w http.ResponseWriter, r *http.Request) (string, bool) {
	if _, err := core.QueryKeys(r, "invalid_query"); err != nil {
		core.WriteError(w, err)
		return "", false
	}
	worker := r.PathValue("worker_id")
	if !validPrimaryID(worker) {
		core.WriteError(w, core.Fail("validation_failed", "Select a valid worker identity.", 400))
		return "", false
	}
	return worker, true
}

func getWakeLocation(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		worker, ok := wakeLocationWorker(w, r)
		if !ok {
			return
		}
		var result wakeLocation
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if err := primaryWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return err
			}
			result, err = readWakeLocation(ctx, tx, scope.ProjectID, worker)
			return err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, result)
	}
}

// claimWakeLocation records where the worker's agent lives now. There is no
// revision guard: the newest claim wins, and an identical claim is unchanged.
func claimWakeLocation(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		worker, ok := wakeLocationWorker(w, r)
		if !ok {
			return
		}
		var req wakeLocationClaim
		if err = core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		if !validWakeClaim(req) {
			core.WriteError(w, core.Fail("validation_failed", "Supply kind codex or claude with host and chat target, or kind routine with a trig_ target and no host. Host wakes are for Codex only. Use letters, digits and . _ - : only.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "workers.wake_location", Target: worker, Key: key, Request: req}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := activePrimaryWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return nil, err
			}
			enroll := req.Kind == "codex" && scope.WorkerID == worker
			// A manager-launched Claude Code chat can use its launch host
			// for later wakes even without a per-worker local profile.
			if req.Kind == "claude" && scope.WorkerID == worker {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_launches
                    WHERE project_id=? AND worker_id=? AND instance_id=? AND host=? AND kind='claude'
                    AND state IN ('claimed','started','unknown'))`, scope.ProjectID, worker, store.InstanceID(), strings.ToLower(req.Host)).Scan(&enroll); err != nil {
					return nil, err
				}
			}
			current, err := readWakeLocation(ctx, tx, scope.ProjectID, worker)
			if err != nil {
				return nil, err
			}
			value := receipt{ID: worker, Revision: current.Revision, Outcome: "unchanged"}
			// Repeating the current location changes nothing, so an enrolled
			// self-claim keeps its attribution when another client repeats it.
			sameLocation := current.Kind == req.Kind && current.Host == req.Host && current.Target == req.Target
			if sameLocation && (current.HostWake || !enroll) {
				return value, nil
			}
			value.Revision = current.Revision + 1
			value.Outcome = "updated"
			if sameLocation {
				// An older self-claim made before enrollment was automatic.
				_, err = tx.ExecContext(ctx, `UPDATE worker_wake_locations SET revision=?,actor_id=?,actor_worker_id=? WHERE project_id=? AND worker_id=?`, value.Revision, scope.PrincipalID, scope.WorkerID, scope.ProjectID, worker)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO worker_wake_locations(project_id,worker_id,revision,kind,host,target,actor_id,actor_worker_id,claimed_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(project_id,worker_id) DO UPDATE SET revision=excluded.revision,kind=excluded.kind,host=excluded.host,target=excluded.target,actor_id=excluded.actor_id,actor_worker_id=excluded.actor_worker_id,claimed_at=excluded.claimed_at`, scope.ProjectID, worker, value.Revision, req.Kind, req.Host, req.Target, scope.PrincipalID, scope.WorkerID, timestamp())
			}
			if err != nil {
				return nil, err
			}
			if !enroll {
				if current.HostWake {
					_, err = tx.ExecContext(ctx, `DELETE FROM worker_host_wake_claims WHERE project_id=? AND worker_id=?`, scope.ProjectID, worker)
				}
				return value, err
			}
			if err = core.AppendEvent(ctx, tx, scope, "worker.host_wake_claimed", worker, value.Revision, struct{}{}); err != nil {
				return nil, err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO worker_host_wake_claims(project_id,worker_id,generation)
                SELECT ?,?,max(sequence) FROM events WHERE project_id=?
                ON CONFLICT(project_id,worker_id) DO UPDATE SET generation=excluded.generation`, scope.ProjectID, worker, scope.ProjectID)
			return value, err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, json.RawMessage(result))
	}
}

// clearWakeLocation removes a worker's claim so wakes stop going anywhere
// until the next claim. Clearing an unclaimed worker is unchanged.
func clearWakeLocation(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		worker, ok := wakeLocationWorker(w, r)
		if !ok {
			return
		}
		var req struct{}
		if err = core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "workers.wake_location.clear", Target: worker, Key: key, Request: req}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := primaryWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return nil, err
			}
			current, err := readWakeLocation(ctx, tx, scope.ProjectID, worker)
			if err != nil {
				return nil, err
			}
			if current.Revision == 0 {
				return receipt{ID: worker, Outcome: "unchanged"}, nil
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM worker_wake_locations WHERE project_id=? AND worker_id=?`, scope.ProjectID, worker); err != nil {
				return nil, err
			}
			return receipt{ID: worker, Revision: current.Revision, Outcome: "cleared"}, nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, json.RawMessage(result))
	}
}
