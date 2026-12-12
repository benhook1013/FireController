package jobs

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// WorkerStatusIndexSQL is the canonical jobs v10 index. Equality selectors
// precede the continuation key so a page never walks another worker or status.
const WorkerStatusIndexSQL = `CREATE INDEX jobs_project_worker_status_order ON jobs(project_id,worker_id,status,id)`

// These expressions normalize RFC3339Nano without rounding fractional seconds.
const progressTimestampZone = "CASE WHEN substr(created_at,-1)='Z' THEN 1 ELSE 6 END"
const ProgressTimestampSeconds = "unixepoch(substr(created_at,1,19)||substr(created_at,-(" + progressTimestampZone + ")))"
const ProgressTimestampNanos = "CAST(substr((CASE WHEN substr(created_at,20,1)='.' THEN substr(created_at,21,length(created_at)-20-(" + progressTimestampZone + ")) ELSE '' END)||'000000000',1,9) AS INTEGER)"

// Treat rows without a parseable second as protected, as the old retention
// ranking did. One sentinel past SQLite's date range keeps them first.
const ProgressRetentionSeconds = "COALESCE(" + ProgressTimestampSeconds + ",253402300800)"
const ProgressRetentionDomain = "job_progress_retention"
const ProgressRetentionIndexSQL = "CREATE INDEX job_progress_history_retention ON job_progress_history(project_id,job_id,job_revision," + ProgressRetentionSeconds + " DESC," + ProgressTimestampNanos + " DESC)"

const workerStatusIndexName = "jobs_project_worker_status_order"

// EnsureSchema checks the jobs schema during exclusive startup, before the
// API begins serving requests. Runtime handlers never perform schema changes.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	if err := store.EnsureSchema(ctx, "jobs"); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, ProgressRetentionDomain)
}
