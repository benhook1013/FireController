package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

type workerRetirementItems struct {
	Count int64    `json:"count"`
	IDs   []string `json:"ids"`
}
type workerRetirementBlockers struct {
	Jobs     workerRetirementItems `json:"jobs"`
	Notes    workerRetirementItems `json:"notes"`
	Messages workerRetirementItems `json:"messages"`
}
type workerRetirementStatus struct {
	WorkerID  string                   `json:"worker_id"`
	Retired   bool                     `json:"retired"`
	CanRetire bool                     `json:"can_retire"`
	Blockers  workerRetirementBlockers `json:"blockers"`
}

// Drive each arm from the target worker's own index range. The jobs-first
// CROSS JOIN keeps the second arm from scanning a project's unrelated notes.
// UNION counts a note that matches both its direct and job target only once.
const workerRetirementPendingNotes = `SELECT id,count(*) OVER() FROM (
 SELECT n.id FROM notes AS n INDEXED BY notes_project_worker_created
 WHERE n.project_id=? AND n.worker_id=? AND n.status='pending'
 UNION
 SELECT n.id FROM jobs AS j INDEXED BY jobs_project_worker_order
 CROSS JOIN notes AS n INDEXED BY notes_project_job_created
 ON n.project_id=j.project_id AND n.job_id=j.id
 WHERE j.project_id=? AND j.worker_id=? AND n.status='pending'
)`

func retirementItems(ctx context.Context, tx *sql.Tx, query string, args ...any) (workerRetirementItems, error) {
	items := workerRetirementItems{IDs: []string{}}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT 20`, args...)
	if err != nil {
		return items, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id, &items.Count); err != nil {
			return items, err
		}
		items.IDs = append(items.IDs, id)
	}
	return items, rows.Err()
}

func readWorkerRetirement(ctx context.Context, tx *sql.Tx, project, worker string) (workerRetirementStatus, error) {
	status := workerRetirementStatus{WorkerID: worker}
	if err := core.CheckWorker(ctx, tx, project, worker); err != nil {
		return status, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_retirements WHERE project_id=? AND worker_id=?)`, project, worker).Scan(&status.Retired); err != nil {
		return status, err
	}
	var err error
	status.Blockers.Jobs, err = retirementItems(ctx, tx, `SELECT id,count(*) OVER() FROM jobs WHERE project_id=? AND worker_id=? AND status<>'completed'`, project, worker)
	if err != nil {
		return status, err
	}
	status.Blockers.Notes, err = retirementItems(ctx, tx, workerRetirementPendingNotes, project, worker, project, worker)
	if err != nil {
		return status, err
	}
	status.Blockers.Messages, err = retirementItems(ctx, tx, `SELECT m.id,count(*) OVER() FROM inbox_messages m LEFT JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id WHERE m.project_id=? AND m.recipient_worker_id=? AND COALESCE(r.acknowledged,0)=0`, project, worker)
	status.CanRetire = !status.Retired && status.Blockers.Jobs.Count == 0 && status.Blockers.Notes.Count == 0 && status.Blockers.Messages.Count == 0
	return status, err
}

func (a *api) workerRetirement(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var status workerRetirementStatus
	err = a.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		status, err = readWorkerRetirement(ctx, tx, scope.ProjectID, r.PathValue("worker_id"))
		return err
	})
	complete(w, status, err)
}

func retirementAuthorizationFailed(err error) bool {
	var failure *core.Error
	return errors.As(err, &failure) && failure.Code == "unauthorized"
}

func (a *api) retireWorker(w http.ResponseWriter, r *http.Request) {
	scope, scopeErr := a.store.ScopeForWorkerControl(r)
	if scopeErr != nil && !core.IsRetiredConnectorBindingRefusal(scopeErr) {
		core.WriteError(w, scopeErr)
		return
	}
	if scopeErr != nil {
		// Keep authentication ahead of consuming the body. This preflight
		// discards the receipt; recoverReceipt rechecks current access after
		// the handler has validated the exact request.
		k, err := key(r)
		if err != nil {
			core.WriteError(w, scopeErr)
			return
		}
		if _, err = a.store.ReplayRetiredConnectorRetirement(r, k); err != nil {
			if retirementAuthorizationFailed(err) {
				err = scopeErr
			}
			core.WriteError(w, err)
			return
		}
	}
	invalid := func(err error) {
		if scopeErr != nil {
			err = scopeErr
		}
		core.WriteError(w, err)
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		invalid(err)
		return
	}
	var request struct{}
	if err := core.ReadJSON(w, r, &request); err != nil {
		invalid(err)
		return
	}
	k, err := key(r)
	if err != nil {
		invalid(err)
		return
	}
	recoverReceipt := func(req *http.Request, original error) {
		result, err := a.store.ReplayRetiredConnectorRetirement(req, k)
		if retirementAuthorizationFailed(err) {
			err = original
		}
		complete(w, result, err)
	}
	if scopeErr != nil {
		recoverReceipt(r, scopeErr)
		return
	}
	id := r.PathValue("worker_id")
	result, err := a.store.Mutate(r.Context(), scope, core.Mutation{Operation: "workers.retire", Target: id, Key: k, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		status, err := readWorkerRetirement(ctx, tx, scope.ProjectID, id)
		if err != nil {
			return nil, err
		}
		outcome := "unchanged"
		if !status.Retired {
			if !status.CanRetire {
				var actions []string
				hasNotes := status.Blockers.Notes.Count > 0
				hasMessages := status.Blockers.Messages.Count > 0
				if status.Blockers.Jobs.Count > 0 {
					if hasNotes {
						actions = append(actions, "Complete or reassign listed jobs.")
					} else {
						actions = append(actions, "Complete or reassign the listed jobs, then refresh the retirement preview.")
					}
				}
				if hasNotes {
					actions = append(actions, "Reassign only this worker's completed jobs; don't reopen. Clear listed notes only with stable ownership.")
				}
				if hasMessages {
					actions = append(actions, "Acknowledge listed messages using Idempotency-Key. Read Controller notices with X-FC-Inbox-Origin: controller-v1 and check origin_kind. Recipients acknowledge with {} when selected with X-FC-Worker. If direct selection is unavailable, a project manager sets X-FC-Worker to the acting worker and puts the recipient ID in body field worker_id.")
				}
				if hasNotes || hasMessages || status.Blockers.Jobs.Count == 0 {
					actions = append(actions, "Refresh the retirement preview.")
				}
				return nil, &core.Error{Code: "worker_retirement_blocked", Message: strings.Join(actions, " "), Status: 409, Details: status.Blockers}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,?)`, scope.ProjectID, id, time.Now().UTC().Format(time.RFC3339Nano), scope.PrincipalID); err != nil {
				return nil, err
			}
			// The project feed identifies the worker by resource ID; do not
			// duplicate an admitted retained identity in the bounded payload.
			if err := core.AppendEvent(ctx, tx, scope, "workers.retired", id, 2, struct{}{}); err != nil {
				return nil, err
			}
			outcome = "retired"
		}
		return map[string]any{"id": id, "revision": 2, "outcome": outcome}, nil
	})
	// A concurrent exact request may have retired the caller after request
	// authorization but before the mutation transaction started.
	if core.IsRetiredConnectorBindingRefusal(err) {
		recoverReceipt(r, err)
		return
	}
	complete(w, result, err)
}
