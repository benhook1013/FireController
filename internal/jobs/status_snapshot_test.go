package jobs

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

type interleavedJobStatusQuery struct {
	*sql.Tx
	beforeProgress func()
}

func (q interleavedJobStatusQuery) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "FROM job_progress ") {
		q.beforeProgress()
	}
	return q.Tx.QueryRowContext(ctx, query, args...)
}

func TestJobStatusKeepsSnapshotWhenProgressCommitsBetweenQueries(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "status-interleave"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	_, err = store.DB().ExecContext(ctx, `INSERT INTO projects VALUES('project_1','Test',991,'synthetic/status');
		INSERT INTO jobs(project_id,id,title,brief,status,revision,created_at,updated_at)
		VALUES('project_1','job_1','Original title','','active',2,'2026-01-01T00:00:00Z','2026-01-01T00:00:01Z');
		INSERT INTO job_progress VALUES('project_1','job_1',2,'progress revision 2','next revision 2','','[]');`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	calls := 0
	read := interleavedJobStatusQuery{Tx: tx, beforeProgress: func() {
		calls++
		writer, err := store.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		if _, err := writer.ExecContext(ctx, `UPDATE jobs SET title='New title',revision=3,updated_at='2026-01-01T00:00:02Z' WHERE id='job_1';
			UPDATE job_progress SET job_revision=3,summary='progress revision 3',next='next revision 3' WHERE job_id='job_1';`); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
	}}
	var out jobStatus
	if err := readJobStatusSnapshot(ctx, read, "project_1", "job_1", &out); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || out.Revision != 2 || out.Title != "Original title" || out.ProgressSummary != "progress revision 2" || out.Next != "next revision 2" {
		t.Fatalf("status combined different snapshots: commits=%d result=%+v", calls, out)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var current jobStatus
	if err := readJobStatusSnapshot(ctx, store.DB(), "project_1", "job_1", &current); err != nil {
		t.Fatal(err)
	}
	if current.Revision != 3 || current.Title != "New title" || current.ProgressSummary != "progress revision 3" {
		t.Fatalf("writer did not commit the newer snapshot: %+v", current)
	}
}
