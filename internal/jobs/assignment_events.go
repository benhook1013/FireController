package jobs

import (
	"context"
	"database/sql"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Assignment attention is committed with ownership, without manufacturing an
// inbox message or notifying the worker who just performed the change.
func appendAssignmentEvents(ctx context.Context, tx *sql.Tx, scope core.Scope, previousWorker string, next job) error {
	if previousWorker == next.WorkerID {
		return nil
	}
	for _, change := range []struct{ kind, worker string }{{"job.unassigned", previousWorker}, {"job.assigned", next.WorkerID}} {
		if change.worker == "" || change.worker == scope.WorkerID {
			continue
		}
		payload := struct {
			RecipientWorkerID string `json:"recipient_worker_id"`
			SenderWorkerID    string `json:"sender_worker_id,omitempty"`
		}{change.worker, scope.WorkerID}
		if err := core.AppendEvent(ctx, tx, scope, change.kind, next.ID, next.Revision, payload); err != nil {
			return err
		}
	}
	return nil
}

// appendReadyEvent tells the assigned worker that a job is ready to start: it
// became active (created active, assigned while active, set active from parked
// or blocked, or released by its last blocker). Parked, blocked and completed
// jobs never send it, so assigning planned work does not wake anyone. The
// worker who made the change gets no self-notification. previousStatus and
// previousWorker are empty for a new job.
func appendReadyEvent(ctx context.Context, tx *sql.Tx, scope core.Scope, previousWorker, previousStatus string, next job) error {
	if next.Status != "active" || next.WorkerID == "" || next.WorkerID == scope.WorkerID {
		return nil
	}
	if previousStatus == "active" && previousWorker == next.WorkerID {
		return nil
	}
	payload := struct {
		RecipientWorkerID string `json:"recipient_worker_id"`
		SenderWorkerID    string `json:"sender_worker_id,omitempty"`
	}{next.WorkerID, scope.WorkerID}
	return core.AppendEvent(ctx, tx, scope, "job.ready", next.ID, next.Revision, payload)
}
