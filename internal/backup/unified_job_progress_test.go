package backup

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

func seedUnifiedJobProgress(t *testing.T, f *restoreFixture) string {
	t.Helper()
	id := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	path := "/api/v1/projects/" + f.project + "/jobs/" + id
	f.request(t, "PATCH", path, map[string]any{"expected_revision": 1, "status": "blocked", "progress": map[string]any{"summary": "Verified current work <literal> 雪", "next": "Wait for the selected dependency", "blocker": "Dependency remains open", "evidence": []string{"commit:synthetic", "test:focused"}}})
	f.request(t, "PATCH", path, map[string]any{"expected_revision": 2, "progress": map[string]any{"summary": "Dependency resolved", "next": "Run the actual workload", "blocker": "", "evidence": []string{}}})
	return id
}

func TestUnifiedJobProgressBackupRefusesResealedCorruption(t *testing.T) {
	f := newRestoreFixture(t)
	seedUnifiedJobProgress(t, f)
	sealed := restoreBundle(t, f)
	for _, test := range []struct{ name, sql string }{
		{"cross-job-current", `PRAGMA foreign_keys=OFF;UPDATE job_progress SET job_id='job_missing'`},
		{"unstamped-retention-index", `DELETE FROM metadata WHERE key='schema:job_progress_retention'`},
		{"wrong-history-index", `DROP INDEX job_progress_history_project_job_sequence;CREATE INDEX job_progress_history_project_job_sequence ON job_progress_history(project_id,job_id,sequence ASC)`},
	} {
		t.Run(test.name, func(t *testing.T) {
			bundle := bundleCopy(t, sealed)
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
			return validateSharedProjectPhysicalSchema(ctx, f.store.DB(), map[string]int{"jobs": 8, "project_handles": 1})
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
	wakePath := "/api/v1/projects/" + f.project + "/workers/" + f.worker + "/wake-location"
	f.request(t, "PUT", wakePath, map[string]any{"kind": "codex", "host": "test-host", "target": "test-chat"})
	wake := f.request(t, "GET", wakePath, nil)
	if wake["target"] != "test-chat" || wake["revision"] != float64(1) {
		t.Fatal("missing actual wake claim", wake)
	}
	beforeWake := restoreRows(t, f.store.DB(), "SELECT * FROM worker_wake_locations")
	if _, err := f.store.DB().Exec(`DROP INDEX job_progress_history_retention; DELETE FROM metadata WHERE key='schema:job_progress_retention'`); err != nil {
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
	if !reflect.DeepEqual(beforeWake, generationRead(t, destination, "SELECT * FROM worker_wake_locations")) {
		t.Fatal("restoring published jobs v11 changed its wake claim")
	}
	for range 2 {
		if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.request(t, "GET", wakePath, nil); !reflect.DeepEqual(wake, got) {
		t.Fatal("progress index migration changed a wake claim", got)
	}
	after := restoreBundle(t, f)
	migrated := filepath.Join(t.TempDir(), "migrated")
	if _, err := Restore(t.Context(), after.Path, migrated); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeWake, generationRead(t, migrated, "SELECT * FROM worker_wake_locations")) {
		t.Fatal("restored current schema changed the wake claim")
	}
	if ddl := generationRead(t, migrated, "SELECT sql FROM sqlite_schema WHERE name='job_progress_history_retention'"); !reflect.DeepEqual(ddl, [][]any{{jobs.ProgressRetentionIndexSQL}}) {
		t.Fatal("restored current schema lost its canonical retention index", ddl)
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("restore modified predecessor bundle")
	}
}
