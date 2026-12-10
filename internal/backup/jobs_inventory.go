package backup

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

// Bind schema-eight keys, checks, sequence allocation and indexes to the job
// owner's exact DDL. Older bundles are inspected at their retained version.
func validateUnifiedJobProgressPhysicalSchema(ctx context.Context, db sqlReader, retentionIndex bool) error {
	mismatch := func() error {
		if ctx.Err() != nil {
			return unavailable()
		}
		return invalid()
	}

	type object struct{ kind, definition string }
	expected := map[string]object{}
	definitions := jobs.ProgressSchemaSQL()
	if retentionIndex {
		definitions = append(definitions, jobs.ProgressRetentionIndexSQL)
	}
	for _, definition := range definitions {
		fields := strings.Fields(definition)
		if len(fields) < 4 || fields[0] != "CREATE" {
			return mismatch()
		}
		var kind, name string
		switch fields[1] {
		case "TABLE":
			kind, name = "table", strings.SplitN(fields[2], "(", 2)[0]
		case "INDEX":
			kind, name = "index", fields[2]
		default:
			return mismatch()
		}
		if _, duplicate := expected[name]; duplicate {
			return mismatch()
		}
		expected[name] = object{kind, historyDefinitionSQL(definition)}
	}
	if len(expected) != len(definitions) {
		return mismatch()
	}
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name END,CASE WHEN length(CAST(sql AS BLOB))<=8192 THEN sql END FROM sqlite_schema WHERE tbl_name IN ('job_progress','job_progress_history') AND (type='table' OR (type='index' AND sql IS NOT NULL)) LIMIT ?`, len(expected)+1)
	if err != nil {
		return jobsInventoryReadError(ctx, err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind string
		var name, definition sql.NullString
		if err := rows.Scan(&kind, &name, &definition); err != nil {
			return jobsInventoryReadError(ctx, err)
		}
		if !name.Valid || !definition.Valid || seen[name.String] {
			return mismatch()
		}
		wanted, ok := expected[name.String]
		if !ok || kind != wanted.kind || historyDefinitionSQL(definition.String) != wanted.definition {
			return mismatch()
		}
		seen[name.String] = true
	}
	if err := rows.Err(); err != nil {
		return jobsInventoryReadError(ctx, err)
	}
	if len(seen) != len(expected) {
		return mismatch()
	}
	return nil
}

// Jobs v10 owns exactly this index. Earlier layouts are inspected and
// restored unchanged, without installing the index during backup operations.
func validateJobsWorkerStatusIndex(ctx context.Context, db sqlReader, version int) error {
	var table, kind string
	var definition sql.NullString
	err := db.QueryRowContext(ctx, `SELECT tbl_name,type,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE name='jobs_project_worker_status_order'`).Scan(&table, &kind, &definition)
	if ctx.Err() != nil {
		return unavailable()
	}
	if errors.Is(err, sql.ErrNoRows) {
		if version < 10 {
			return nil
		}
		return invalid()
	}
	if err != nil {
		return jobsInventoryReadError(ctx, err)
	}
	if version < 10 || table != "jobs" || kind != "index" || !definition.Valid || historyDefinitionSQL(definition.String) != historyDefinitionSQL(jobs.WorkerStatusIndexSQL) {
		return invalid()
	}
	return nil
}

func summaryIdentity(value string) bool {
	return value != "" && len(value) <= 128 && utf8.ValidString(value) && value != "." && value != ".." && !strings.ContainsAny(value, "/\\%?#") && strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}
func validRetainedSummary(title, body string) bool {
	if title == "" && body == "" {
		return true
	}
	if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" || len(title) > 240 || len(body) > 2000 || !utf8.ValidString(title) || !utf8.ValidString(body) {
		return false
	}
	if strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return false
	}
	for _, r := range body {
		if r < 0x20 && r != '\t' && r != '\r' && r != '\n' || r == 0x7f {
			return false
		}
	}
	return true
}

// SQL bounds each field before scanning so resealed oversized SQLite values
// never allocate unbounded Go strings. Allow for UTF-16 storage while keeping
// decoded limits in Go. Use the authoritative project's row identity for
// grouping without scanning its opaque text; a missing project fails Scan.
// Stream indexed history, one job at a time.
const boundedSummaryColumns = `(SELECT p._rowid_ FROM projects p WHERE p.id=s.project_id),
 CASE WHEN typeof(job_id)='text' AND octet_length(job_id)<=128*octet_length('a') THEN job_id END,
 CASE WHEN typeof(revision)='integer' THEN revision END,
 CASE WHEN typeof(job_revision)='integer' THEN job_revision END,
 CASE WHEN typeof(title)='text' AND octet_length(title)<=240*octet_length('a') THEN title END,
 CASE WHEN typeof(body)='text' AND octet_length(body)<=2000*octet_length('a') THEN body END,
 CASE WHEN typeof(actor_id)='text' AND octet_length(actor_id)<=128*octet_length('a') THEN actor_id END,
 CASE WHEN typeof(worker_id)='text' AND octet_length(worker_id)<=128*octet_length('a') THEN worker_id END,
 CASE WHEN typeof(created_at)='text' AND octet_length(created_at)<=64*octet_length('a') THEN created_at END`

type retainedSummary struct {
	project, revision, jobRevision      int64
	job                                 string
	title, body, actor, worker, created string
}

func validateJobSummaryRows(ctx context.Context, db sqlReader) error {
	// Current rows must equal every retained field of their latest revision.
	var bad int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM job_summaries c WHERE NOT EXISTS(SELECT 1 FROM job_summary_history h WHERE h.project_id=c.project_id AND h.job_id=c.job_id AND h.revision=c.revision AND h.job_revision=c.job_revision AND h.title=c.title AND h.body=c.body AND h.actor_id=c.actor_id AND h.worker_id=c.worker_id AND h.created_at=c.created_at) OR EXISTS(SELECT 1 FROM job_summary_history h WHERE h.project_id=c.project_id AND h.job_id=c.job_id AND h.revision>c.revision) LIMIT 1`).Scan(&bad)
	if err == nil {
		return invalid()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A historical source revision may have aged out of the job archive. Its
	// owning job and valid source revision range must still hold.
	err = db.QueryRowContext(ctx, `SELECT 1 FROM job_summary_history h WHERE NOT EXISTS(SELECT 1 FROM job_summaries c WHERE c.project_id=h.project_id AND c.job_id=h.job_id) OR NOT EXISTS(SELECT 1 FROM jobs j WHERE j.project_id=h.project_id AND j.id=h.job_id AND j.revision>=h.job_revision) LIMIT 1`).Scan(&bad)
	if err == nil {
		return invalid()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, table := range []string{"job_summaries", "job_summary_history"} {
		rows, err := db.QueryContext(ctx, `SELECT `+boundedSummaryColumns+` FROM `+table+` s ORDER BY s.project_id,s.job_id,s.revision`)
		if err != nil {
			return err
		}
		var previous retainedSummary
		for rows.Next() {
			var project, revision, jobRevision sql.NullInt64
			var job, title, body, actor, worker, created sql.NullString
			if err := rows.Scan(&project, &job, &revision, &jobRevision, &title, &body, &actor, &worker, &created); err != nil {
				rows.Close()
				return err
			}
			if !project.Valid || !job.Valid || !revision.Valid || !jobRevision.Valid || !title.Valid || !body.Valid || !actor.Valid || !worker.Valid || !created.Valid {
				rows.Close()
				return invalid()
			}
			row := retainedSummary{project: project.Int64, revision: revision.Int64, jobRevision: jobRevision.Int64, job: job.String,
				title: title.String, body: body.String, actor: actor.String, worker: worker.String, created: created.String}
			if !summaryIdentity(row.job) || row.revision < 1 || row.jobRevision < 1 || !validRetainedSummary(row.title, row.body) || !summaryIdentity(row.actor) || !jobs.ValidSummaryWorkerID(row.worker) {
				rows.Close()
				return invalid()
			}
			at, err := time.Parse(time.RFC3339Nano, row.created)
			if err != nil || at.IsZero() || len(row.created) > 64 {
				rows.Close()
				return invalid()
			}
			if table == "job_summary_history" {
				if previous.project == row.project && previous.job == row.job {
					if row.revision <= previous.revision {
						rows.Close()
						return invalid()
					}
				} else if row.revision != 1 {
					rows.Close()
					return invalid()
				}
			}
			previous = row
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func validateJobsOwnedSchema(ctx context.Context, db sqlReader, versions map[string]int) error {
	version := versions["jobs"]
	retention := versions[jobs.ProgressRetentionDomain]
	assignment := versions[jobs.AssignmentProvenanceDomain]
	if retention > 0 && version < 8 || assignment > 0 && (version < 10 || retention != 1) {
		return invalid()
	}
	if retention == 0 {
		// An unstamped retention domain needs its index name free at startup.
		if err := validateDomainPhysicalSchemaMode(ctx, db, false, []string{jobs.ProgressRetentionIndexSQL}, false, jobsInventoryReadError); err != nil {
			return err
		}
	}
	if version >= 7 {
		if err := validateDomainPhysicalSchemaMode(ctx, db, true, jobs.BackupOwnedMigrationSQL(7), false, jobsInventoryReadError, "job_summaries", "job_summary_history"); err != nil {
			return err
		}
	}
	// A predecessor's table inventory cannot see an index or view using
	// a table name required by the next Jobs migrations.
	var reserved []any
	if version < 7 {
		reserved = append(reserved, "job_summaries", "job_summary_history")
	}
	if version < 8 {
		reserved = append(reserved, "job_progress", "job_progress_history")
	}
	if version < 9 {
		reserved = append(reserved, "job_blockers")
	}
	if len(reserved) != 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(reserved)), ",")
		var exists bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type IN ('table','view','index') AND name COLLATE NOCASE IN (`+placeholders+`))`, reserved...).Scan(&exists)
		if err != nil {
			return jobsInventoryReadError(ctx, err)
		}
		if exists {
			return invalid()
		}
	}
	if version >= 8 {
		if err := validateUnifiedJobProgressPhysicalSchema(ctx, db, retention == 1); err != nil {
			return err
		}
	}
	if version >= 9 {
		if err := validateDomainPhysicalSchemaMode(ctx, db, true, jobs.BackupOwnedMigrationSQL(9), false, jobsInventoryReadError, "job_blockers"); err != nil {
			return err
		}
	}
	if assignment > 0 {
		if err := validateJobAssignmentPhysicalSchema(ctx, db); err != nil {
			return err
		}
	} else if err := validateDomainPhysicalSchemaMode(ctx, db, false, jobs.AssignmentProvenanceSchemaSQL(), false, jobsInventoryReadError, "job_assignment_cutover", "job_assignment_provenance"); err != nil {
		return err
	}
	return validateJobsWorkerStatusIndex(ctx, db, version)
}

func validateJobAssignmentPhysicalSchema(ctx context.Context, db sqlReader) error {
	if err := validateDomainPhysicalSchemaMode(ctx, db, true, jobs.AssignmentProvenanceSchemaSQL(), false, jobsInventoryReadError, "job_assignment_cutover", "job_assignment_provenance"); err != nil {
		return err
	}
	if err := jobs.ValidateAssignmentProvenanceLayoutForBackup(ctx, db); err != nil {
		return jobsInventoryReadError(ctx, err)
	}
	return nil
}

// The jobs validators report proven data mismatches with typed errors; raw
// errors mean SQLite did not complete the verification. Do not tell an
// operator the backup is invalid when that read never finished.
func jobsInventoryReadError(ctx context.Context, err error) error {
	if contextErr := checkContext(ctx); contextErr != nil {
		return contextErr
	}
	var failure *core.Error
	if errors.As(err, &failure) && (failure.Code == "backup_invalid" || failure.Code == "schema_invalid" || failure.Code == "storage_unavailable") {
		return invalid()
	}
	return unavailable()
}

func validateJobsOwnedRows(ctx context.Context, tx *sql.Tx, versions map[string]int) error {
	version := versions["jobs"]
	if version >= 7 {
		if err := jobs.ValidateHistorySnapshot(ctx, tx); err != nil {
			return jobsInventoryReadError(ctx, err)
		}
		if err := validateJobSummaryRows(ctx, tx); err != nil {
			return jobsInventoryReadError(ctx, err)
		}
	}
	if version >= 8 {
		if err := jobs.ValidateProgressSnapshot(ctx, tx); err != nil {
			return jobsInventoryReadError(ctx, err)
		}
	}
	if version >= 9 {
		if err := jobs.ValidateBlockersSnapshot(ctx, tx); err != nil {
			return jobsInventoryReadError(ctx, err)
		}
	}
	if versions[jobs.AssignmentProvenanceDomain] > 0 {
		boundary, err := core.ReadAssignmentEventBoundary(ctx, tx)
		if err == nil {
			err = boundary.ValidatePostCutoverAssignmentEvents(ctx, tx)
		}
		if err != nil {
			return jobsInventoryReadError(ctx, err)
		}
	}
	return nil
}
