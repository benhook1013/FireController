package core

import (
	"context"
	"database/sql"
	"net/http"
)

// InsertWorker creates one active worker in scope.ProjectID.
func InsertWorker(ctx context.Context, tx *sql.Tx, scope Scope, name string) (string, error) {
	if err := CheckWorkerNameAvailable(ctx, tx, scope.ProjectID, name); err != nil {
		return "", err
	}
	id := NewID("worker")
	if _, err := tx.ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", scope.ProjectID, id, name); err != nil {
		return "", err
	}
	if err := AppendEvent(ctx, tx, scope, "workers.created", id, 1, map[string]string{"id": id}); err != nil {
		return "", err
	}
	return id, nil
}

// CheckWorkerNameAvailable must run inside the same serialized mutation as the write.
func CheckWorkerNameAvailable(ctx context.Context, tx *sql.Tx, projectID, name string) error {
	var duplicate bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workers w
		WHERE w.project_id=? AND w.name=? AND NOT EXISTS(
			SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id))`, projectID, name).Scan(&duplicate); err != nil {
		return err
	}
	if duplicate {
		return Fail("worker_already_configured", "An active worker with this name already exists in the selected project.", http.StatusConflict)
	}
	return nil
}
