package backup

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/server"
)

// All accepted data comes through the canonical project/job/summary handlers.
func seedBackupJobSummaries(t *testing.T, f *restoreFixture) string {
	t.Helper()
	job := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	base := "/api/v1/projects/" + f.project + "/jobs/" + job
	f.request(t, "PUT", base+"/summary", map[string]any{"expected_job_revision": 1, "expected_revision": 0, "title": "First concise title", "body": "Original selected summary <literal> 雪\n\tline"})
	f.request(t, "PATCH", base, map[string]any{"expected_revision": 1, "brief": "Private standing instructions change without rewriting summary history"})
	f.request(t, "PUT", base+"/summary", map[string]any{"expected_job_revision": 2, "expected_revision": 1, "title": "Independent second summary", "body": "Separate authored body"})
	f.request(t, "PUT", base+"/summary", map[string]any{"expected_job_revision": 2, "expected_revision": 2, "title": "", "body": ""})
	f.request(t, "PUT", base+"/summary", map[string]any{"expected_job_revision": 2, "expected_revision": 3, "title": strings.Repeat("<", 240), "body": strings.Repeat("<", 1990) + "雪\r\n\tend"})
	return job
}

func TestSharedProjectBackupRetainsHandlesAndExactSummaryHistory(t *testing.T) {
	f := newRestoreFixture(t)
	seedBackupJobSummaries(t, f)
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil || restored.State != "inactive" || restored.InstanceID == f.store.InstanceID() {
		t.Fatal(restored, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && after[table] != rows {
			t.Fatal("retained table changed", table)
		}
	}
	if got := restoreRows(t, db, `SELECT count(*) FROM credentials WHERE revoked=0`)[0][0].(int64); got != 0 {
		t.Fatal("restored access revived")
	}
	if len(restoreRows(t, db, `SELECT * FROM job_summary_history`)) != 4 || len(restoreRows(t, db, `SELECT * FROM project_handles`)) != 1 {
		t.Fatal("new records missing")
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("source or immutable bundle changed")
	}
}

func TestSharedProjectBackupAcceptsPriorJobsSixAndAbsentHandlesWithoutMigration(t *testing.T) {
	f := newRestoreFixture(t)
	if err := restoreFixtureJobsVersion(t.Context(), f.store, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`DROP TABLE project_handles;DELETE FROM metadata WHERE key='schema:project_handles'`); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "old-inactive")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, target, `SELECT value FROM metadata WHERE key='schema:jobs'`)[0][0]; got != "6" {
		t.Fatal("predecessor schema changed", got)
	}
	if rows := generationRead(t, target, `SELECT name FROM sqlite_schema WHERE name IN ('project_handles','job_summaries','job_summary_history')`); len(rows) != 0 {
		t.Fatal("inspection or restore migrated predecessor")
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("predecessor bundle changed")
	}
}

func assertSharedProjectBundleRefused(t *testing.T, path string) {
	t.Helper()
	before := restoreTree(t, path)
	_, err := Inspect(t.Context(), path)
	backupCode(t, err, "backup_invalid")
	destination := filepath.Join(t.TempDir(), "refused")
	_, err = Restore(t.Context(), path, destination)
	backupCode(t, err, "backup_invalid")
	if _, err = os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid bundle created restore destination", err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, path)) {
		t.Fatal("refused bundle changed")
	}
}

func TestSharedProjectBackupRefusesResealedSemanticAndPhysicalCorruption(t *testing.T) {
	f := newRestoreFixture(t)
	seedBackupJobSummaries(t, f)
	before := backupRows(t, f.store.DB())
	copyBundle := historyInventoryBundleCopies(restoreBundle(t, f))
	cases := []struct{ name, sql string }{
		{"missing-handle", `DELETE FROM project_handles`},
		{"handle-blob", `PRAGMA ignore_check_constraints=ON;UPDATE project_handles SET handle=CAST(handle AS BLOB);PRAGMA ignore_check_constraints=OFF`},
		{"missing-summary-first", `DELETE FROM job_summary_history WHERE revision=1`},
		{"missing-summary-latest", `DELETE FROM job_summary_history WHERE revision=4`},
		{"missing-summary-current", `DELETE FROM job_summaries`},
		{"divergent-current", `UPDATE job_summaries SET body='Different current prose'`},
		{"future-source-job-revision", `UPDATE job_summaries SET job_revision=99;UPDATE job_summary_history SET job_revision=99 WHERE revision=4`},
		{"invalid-historical-actor", `UPDATE job_summary_history SET actor_id='../other' WHERE revision=1`},
		{"oversized-escaped-original", `UPDATE job_summary_history SET body=replace(hex(zeroblob(1001)),'0','<') WHERE revision=1`},
		{"historical-body-blob", `UPDATE job_summary_history SET body=CAST(body AS BLOB) WHERE revision=1`},
		{"unexpected-summary-index", `CREATE INDEX unexpected_summary ON job_summary_history(body)`},
		{"changed-handle-check", `PRAGMA writable_schema=ON;UPDATE sqlite_schema SET sql=replace(sql,'BETWEEN 1 AND 63','BETWEEN 1 AND 64') WHERE name='project_handles';PRAGMA writable_schema=OFF`},
		{"changed-summary-type", `PRAGMA writable_schema=ON;UPDATE sqlite_schema SET sql=replace(sql,'revision INTEGER NOT NULL CHECK (revision >= 1)','revision REAL NOT NULL CHECK (revision >= 1)') WHERE name='job_summaries';PRAGMA writable_schema=OFF`},
		{"changed-summary-foreign-action", `PRAGMA writable_schema=ON;UPDATE sqlite_schema SET sql=replace(sql,'ON DELETE CASCADE','ON DELETE RESTRICT') WHERE name='job_summary_history';PRAGMA writable_schema=OFF`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bundle := copyBundle(t)
			mutateBundleSQL(t, bundle.Path, tc.sql)
			assertSharedProjectBundleRefused(t, bundle.Path)
		})
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("corruption tests changed canonical source")
	}
}

func TestSharedProjectBackupRefusesOtherProjectsPublicationSlug(t *testing.T) {
	f, _ := publicSiteRestoreFixture(t, true)
	originalHandler, originalWorker := f.handler, f.worker
	f.worker = ""
	f.handler = server.New(f.store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 992, FullName: "synthetic/other"}, nil
	}))
	second := f.request(t, http.MethodPost, "/api/v1/projects", map[string]any{"name": "Second project", "repository": "synthetic/other"})["id"].(string)
	f.handler, f.worker = originalHandler, originalWorker
	// The public manifest and retained public snapshots remain valid; only the
	// other project's handle is resealed into an ambiguous publication address.
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE project_handles SET handle='restore-showcase' WHERE project_id=?`, second)
	assertSharedProjectBundleRefused(t, bundle.Path)
}

// Retained linked sources are authored through their native HTTP handlers. No
// source tables or publication snapshots are fabricated for the valid fixture.
