package backup

import (
	"reflect"
	"testing"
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
