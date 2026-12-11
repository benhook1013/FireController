package backup

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/jobs"
)

func seedUnifiedJobProgress(t *testing.T, f *restoreFixture) string {
	t.Helper()
	id := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	path := "/api/v1/projects/" + f.project + "/jobs/" + id
	f.request(t, "PATCH", path, map[string]any{"expected_revision": 1, "status": "blocked", "progress": map[string]any{"summary": "Verified current work <literal> 雪", "next": "Wait for the selected dependency", "blocker": "Dependency remains open", "evidence": []string{"commit:synthetic", "test:focused"}}})
	f.request(t, "PATCH", path, map[string]any{"expected_revision": 2, "progress": map[string]any{"summary": "Dependency resolved", "next": "Run the actual workload", "blocker": "", "evidence": []string{}}})
	return id
}

func TestUnifiedJobProgressBackupPreservesCurrentAndHistory(t *testing.T) {
	f := newRestoreFixture(t)
	seedUnifiedJobProgress(t, f)
	wantFirst := []any{int64(2), "Verified current work <literal> 雪", "Wait for the selected dependency", "Dependency remains open", `["commit:synthetic","test:focused"]`}
	wantSecond := []any{int64(3), "Dependency resolved", "Run the actual workload", "", "[]"}
	const projection = `SELECT job_revision,summary,next,blocker,evidence_json FROM `
	if got := restoreRows(t, f.store.DB(), projection+`job_progress_history ORDER BY sequence`); !reflect.DeepEqual(got, [][]any{wantFirst, wantSecond}) {
		t.Fatalf("source fixture did not retain both progress revisions: %#v", got)
	}
	if got := restoreRows(t, f.store.DB(), projection+`job_progress`); !reflect.DeepEqual(got, [][]any{wantSecond}) {
		t.Fatalf("source fixture's second progress revision is not current: %#v", got)
	}
	tables := []string{"jobs", "job_history", "job_progress", "job_progress_history", "job_checkpoints", "job_updates", "receipts", "events"}
	before := map[string][][]any{}
	for _, table := range tables {
		before[table] = restoreRows(t, f.store.DB(), `SELECT * FROM `+table+` ORDER BY rowid`)
	}
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		query := `SELECT * FROM ` + table + ` ORDER BY rowid`
		if !reflect.DeepEqual(before[table], generationRead(t, destination, query)) {
			t.Fatal("inactive restore changed job records", table)
		}
		if !reflect.DeepEqual(before[table], restoreRows(t, f.store.DB(), query)) {
			t.Fatal("inspection changed source", table)
		}
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore changed bundle")
	}
}

func TestUnifiedJobProgressBackupRefusesResealedCorruption(t *testing.T) {
	for _, test := range []struct{ name, sql string }{
		{"unexpected-progress-trigger", `CREATE TRIGGER fixture_unexpected_progress_trigger AFTER UPDATE ON job_progress BEGIN SELECT 1; END`},
		{"missing-current", `DELETE FROM job_progress`},
		{"mismatched-current", `UPDATE job_progress SET summary='Not the retained latest state'`},
		{"future-revision", `UPDATE job_progress SET job_revision=999`},
		{"null-evidence", `UPDATE job_progress_history SET evidence_json='null' WHERE sequence=(SELECT MAX(sequence) FROM job_progress_history); UPDATE job_progress SET evidence_json='null'`},
		{"cross-job-current", `PRAGMA foreign_keys=OFF;UPDATE job_progress SET job_id='job_missing'`},
		{"missing-retention-index", `DROP INDEX job_progress_history_retention`},
		{"unstamped-retention-index", `DELETE FROM metadata WHERE key='schema:job_progress_retention'`},
		{"missing-history-index", `DROP INDEX job_progress_history_project_job_sequence`},
		{"wrong-history-index", `DROP INDEX job_progress_history_project_job_sequence;CREATE INDEX job_progress_history_project_job_sequence ON job_progress_history(project_id,job_id,sequence ASC)`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRestoreFixture(t)
			seedUnifiedJobProgress(t, f)
			bundle := restoreBundle(t, f)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal("valid baseline", err)
			}
			mutateBundleSQL(t, bundle.Path, test.sql)
			immutable := restoreTree(t, bundle.Path)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
				t.Fatal("failed inspection changed bundle")
			}
		})
	}
}

func TestUnifiedJobProgressPredecessorBackupStaysUnmodified(t *testing.T) {
	f := newRestoreFixture(t)
	if err := restoreFixtureJobsVersion(t.Context(), f.store, 7); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("supported schema-seven bundle refused", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, destination, `SELECT value FROM metadata WHERE key='schema:jobs'`)[0][0]; got != "7" {
		t.Fatal("inactive inspection migrated historical jobs", got)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("historical bundle modified")
	}
}

func TestRetainedJobSchemaCanceledReadIsUnavailable(t *testing.T) {
	f := newRestoreFixture(t)
	for _, check := range []struct {
		name     string
		validate func(context.Context) error
	}{
		{"progress", func(ctx context.Context) error {
			return validateUnifiedJobProgressPhysicalSchema(ctx, f.store.DB(), true)
		}},
		{"shared", func(ctx context.Context) error {
			return validateJobsOwnedSchema(ctx, f.store.DB(), map[string]int{"jobs": 10, jobs.ProgressRetentionDomain: 1, jobs.AssignmentProvenanceDomain: 1})
		}},
	} {
		t.Run(check.name, func(t *testing.T) {
			if err := check.validate(t.Context()); err != nil {
				t.Fatal("valid schema must pass", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			backupCode(t, check.validate(ctx), "backup_unavailable")
		})
	}
}

func TestUnifiedJobProgressRetentionIndexPredecessor(t *testing.T) {
	f := newRestoreFixture(t)
	seedUnifiedJobProgress(t, f)
	if err := restoreFixtureJobsVersion(t.Context(), f.store, 9); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	if rows := generationRead(t, destination, `SELECT name FROM sqlite_schema WHERE name='job_progress_history_retention'`); len(rows) != 0 {
		t.Fatal("inactive restore installed a newer index", rows)
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("restore modified predecessor bundle")
	}
}
