package backup

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/adoptionholds"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/projectmap"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/server"
)

// Real Store startup and Jobs API writes create the owner bytes. Legacy cases
// remove the later additive objects and their stamps; older writers never
// created these objects. The original store is never reopened/migrated by
// backup, inspect, or inactive restore.
func jobsInventoryFixture(t *testing.T, version int) (*restoreFixture, string) {
	t.Helper()
	return jobsInventoryFixtureWithEncoding(t, version, "")
}

func jobsInventoryFixtureWithEncoding(t *testing.T, version int, encoding string) (*restoreFixture, string) {
	t.Helper()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "source")
	if encoding != "" {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(ctx, "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding")
		closeErr := db.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		if err := os.Chmod(filepath.Join(dir, "firecontroller.sqlite"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := jobs.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	handler := server.New(store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 991, FullName: "synthetic/restore"}, nil
	}))
	jobs.Register(handler, store)
	f := &restoreFixture{dir: dir, store: store, handler: handler, token: strings.TrimSpace(string(raw))}
	project := f.request(t, "POST", "/api/v1/projects", map[string]any{"name": "Jobs inventory proof", "repository": "synthetic/restore"})
	f.project = project["id"].(string)
	base := "/api/v1/projects/" + f.project
	f.worker = f.request(t, "POST", base+"/workers", map[string]any{"name": "Assigning worker"})["id"].(string)
	peer := f.request(t, "POST", base+"/workers", map[string]any{"name": "Assigned worker"})["id"].(string)
	blocker := f.request(t, "POST", base+"/jobs", map[string]any{"title": "Blocker proof", "brief": "An existing dependency", "status": "active"})["id"].(string)
	created := f.request(t, "POST", base+"/jobs", map[string]any{"title": "Current job", "brief": "Synthetic backup proof", "status": "active", "worker_id": peer})["id"].(string)
	edit := map[string]any{"expected_revision": 1}
	if version >= 8 {
		edit["progress"] = map[string]any{"summary": "Preserved exact progress", "next": "Retain owner revision", "evidence": []string{"proof-local"}}
	}
	if version >= 9 {
		edit["blocked_by"] = []string{blocker}
	}
	if len(edit) > 1 {
		f.request(t, "PATCH", base+"/jobs/"+created, edit)
	}
	rev := 1
	if len(edit) > 1 {
		rev = 2
	}
	f.request(t, "PUT", base+"/jobs/"+created+"/summary", map[string]any{"expected_job_revision": rev, "expected_revision": 0, "title": "Retained summary", "body": "Exact private summary text 🍃"})
	if version < 10 {
		if err := restoreFixtureJobsVersion(ctx, store, version); err != nil {
			t.Fatal(err)
		}
	}
	return f, created
}

// restoreFixtureJobsVersion reconstructs actual additive predecessors for
// disposable snapshots. Never remove these domains from an installed store.
func restoreFixtureJobsVersion(ctx context.Context, store *core.Store, version int) error {
	if version < 1 || version > 9 {
		return fmt.Errorf("fixture does not support Jobs v%d", version)
	}
	return store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		statements := []string{
			"DROP TRIGGER job_assignment_provenance_event",
			"DROP TABLE job_assignment_provenance",
			"DROP TABLE job_assignment_cutover",
			"DELETE FROM metadata WHERE key IN ('schema:job_assignment_provenance','schema:job_progress_retention')",
			"DROP INDEX job_progress_history_retention",
			"DROP INDEX jobs_project_worker_status_order",
		}
		if version < 9 {
			statements = append(statements, "DROP TABLE job_blockers")
		}
		if version < 8 {
			statements = append(statements, "UPDATE job_history SET state_json=json_remove(state_json,'$.progress')", "DROP TABLE job_progress_history", "DROP TABLE job_progress")
		}
		if version < 7 {
			statements = append(statements, "DROP TABLE job_summary_history", "DROP TABLE job_summaries")
		}
		if version < 6 {
			statements = append(statements, "DROP TABLE note_revisions", "DROP TABLE notes")
		}
		if version < 5 {
			statements = append(statements, "DROP TABLE worker_pause_history", "DROP TABLE worker_pause_state")
		}
		if version < 4 {
			statements = append(statements, "DROP TABLE worker_primary_job_history", "DROP TABLE worker_primary_jobs")
		}
		if version < 3 {
			statements = append(statements, "DROP TABLE job_checklist_history", "DROP TABLE job_checklists", "DROP TABLE job_updates")
		}
		if version < 2 {
			statements = append(statements, "DROP TABLE job_checkpoints")
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE metadata SET value=? WHERE key='schema:jobs'", fmt.Sprint(version))
		return err
	})
}

func TestJobsInventoryV6ThroughV10CreateInspectInactiveRestore(t *testing.T) {
	for _, version := range []int{6, 7, 8, 9, 10} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f, _ := jobsInventoryFixture(t, version)
			statements := []string{"SELECT * FROM jobs", "SELECT * FROM job_history"}
			if version >= 7 {
				statements = append(statements, "SELECT * FROM job_summaries", "SELECT * FROM job_summary_history")
			}
			if version >= 8 {
				statements = append(statements, "SELECT * FROM job_progress", "SELECT * FROM job_progress_history")
			}
			if version >= 9 {
				statements = append(statements, "SELECT * FROM job_blockers")
			}
			if version >= 10 {
				statements = append(statements, "SELECT * FROM job_assignment_cutover", "SELECT * FROM job_assignment_provenance")
			}
			want := make([][][]any, 0, len(statements))
			for _, statement := range statements {
				rows := restoreRows(t, f.store.DB(), statement)
				if len(rows) == 0 {
					t.Fatal("writer failed to materialize evidence", statement)
				}
				want = append(want, rows)
			}
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal("Create", err)
			}
			original := restoreTree(t, bundle.Path)
			if _, err = Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal("Inspect", err)
			}
			dest := filepath.Join(t.TempDir(), "inactive")
			result, err := Restore(t.Context(), bundle.Path, dest)
			if err != nil || result.State != "inactive" {
				t.Fatal("Restore", result, err)
			}
			db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var actual int
			if err = db.QueryRow("SELECT value FROM metadata WHERE key='schema:jobs'").Scan(&actual); err != nil || actual != version {
				t.Fatal("restore rewrote schema version", actual, err)
			}
			for i, statement := range statements {
				if got := restoreRows(t, db, statement); !reflect.DeepEqual(got, want[i]) {
					t.Fatalf("%s changed: %v versus %v", statement, got, want[i])
				}
			}
			if !reflect.DeepEqual(original, restoreTree(t, bundle.Path)) {
				t.Fatal("backup operations modified source bundle")
			}
		})
	}
}

func TestJobsInventoryDoesNotAdmitMissingOwnedIndexOrFutureStamp(t *testing.T) {
	f, _ := jobsInventoryFixture(t, 10)
	bundle := restoreBundle(t, f)
	for _, statement := range []string{
		"DROP INDEX job_progress_history_retention",
		"DROP INDEX jobs_project_worker_status_order",
		"UPDATE metadata SET value='11' WHERE key='schema:jobs'",
	} {
		t.Run(statement, func(t *testing.T) {
			selected := restoreModifiedBundle(t, bundle, statement)
			_, err := Inspect(t.Context(), selected)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestFullyInitializedCurrentInventoryRoundTrips(t *testing.T) {
	f, _ := jobsInventoryFixture(t, 10)
	ctx := t.Context()
	for _, ensure := range []func(context.Context, *core.Store) error{
		projectmap.EnsureSchema, presentation.EnsureSchema, inbox.EnsureSchema,
		reviews.EnsureSchema, reviews.EnsureActiveQueueProjectionSchema,
		publicsite.EnsureSchema, reviewexec.EnsureSchema, reviewexec.EnsureEvidenceSchema,
		reviewexec.EnsureAdjudicationSchema, reviewexec.EnsurePolicySchema,
		reviewexec.EnsureSourceRefreshSchema, reviewexec.EnsureCheckpointSchema,
		reviewexec.EnsureFrontSchema, reviewexec.EnsureRoundSchema, reviewexec.EnsureSelectionSchema,
		reviews.EnsureNotificationSchema, adoptionholds.EnsureSchema,
		EnsureManagedSchema,
	} {
		if err := ensure(ctx, f.store); err != nil {
			t.Fatal(err)
		}
	}
	count := func(db *sql.DB) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	want := count(f.store.DB())
	if want <= 128 {
		t.Fatalf("current fixture did not exceed the old table cap: %d", want)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if result, err := Restore(ctx, bundle.Path, dest); err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := count(db); got != want {
		t.Fatalf("table inventory changed: got %d, want %d", got, want)
	}
}

func TestJobsInventoryUTF16PreservesValidProgressAndSummary(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f, job := jobsInventoryFixtureWithEncoding(t, 10, encoding)
			ctx := t.Context()
			path := "/api/v1/projects/" + f.project + "/jobs/" + job
			progress := strings.Repeat("p", 8192)
			title := strings.Repeat("t", 240)
			body := strings.Repeat("b", 2000)
			f.request(t, "PATCH", path, map[string]any{"expected_revision": 2, "progress": map[string]any{"summary": progress}})
			f.request(t, "PUT", path+"/summary", map[string]any{"expected_job_revision": 3, "expected_revision": 1, "title": title, "body": body})
			current := f.request(t, "GET", path, nil)
			if current["progress"].(map[string]any)["summary"] != progress {
				t.Fatal("current API did not return the exact summary")
			}
			for _, query := range []string{"?collection=jobs", "?collection=jobs&view=cards"} {
				delivery := f.request(t, "GET", "/api/v1/projects/"+f.project+"/delivery"+query, nil)
				var found bool
				for _, raw := range delivery["jobs"].(map[string]any)["items"].([]any) {
					item := raw.(map[string]any)
					if item["id"] != job {
						continue
					}
					found = true
					projected := item["progress"].(map[string]any)
					summary, ok := projected["summary"].(string)
					// Both wire views project the same 240-byte ASCII preview.
					if !ok || len(summary) != 240 || !strings.HasPrefix(progress, summary) || projected["summary_truncated"] != true {
						t.Fatal("delivery did not return a bounded preview of the exact progress")
					}
				}
				if !found {
					t.Fatalf("delivery %s lost the job", query)
				}
			}
			page := f.request(t, "GET", path+"/progress/history?limit=1", nil)
			items := page["items"].([]any)
			if len(items) != 1 || items[0].(map[string]any)["progress"].(map[string]any)["summary"] != progress {
				t.Fatal("history API did not return the exact summary")
			}
			var bytes int
			if err := f.store.DB().QueryRowContext(ctx, "SELECT octet_length(summary) FROM job_progress WHERE job_id=?", job).Scan(&bytes); err != nil || bytes != 2*len(progress) {
				t.Fatalf("not a UTF-16 storage boundary: %d, %v", bytes, err)
			}
			bundle := restoreBundle(t, f)
			if _, err := Inspect(ctx, bundle.Path); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "inactive")
			if result, err := Restore(ctx, bundle.Path, dest); err != nil || result.State != "inactive" {
				t.Fatal(result, err)
			}
			db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, table := range []string{"job_progress", "job_progress_history", "job_history", "job_summaries", "job_summary_history"} {
				q := "SELECT * FROM " + table + " ORDER BY rowid"
				if want, got := restoreRows(t, f.store.DB(), q), restoreRows(t, db, q); len(want) == 0 || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s did not round trip exactly", table)
				}
			}
		})
	}
}

func TestJobsInventoryUTF16PreservesWideProjectHistory(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f, _ := jobsInventoryFixtureWithEncoding(t, 10, encoding)
			ctx := t.Context()
			const name = "Wide Project History"
			projectID := strings.Repeat("p", 530_000)
			tx, err := f.store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)", projectID, name, 17770, "synthetic/wide-history"); err != nil {
				t.Fatal(err)
			}
			handle, err := core.AssignProjectHandle(ctx, tx, projectID, name, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// Use a scoped bearer and the resolved handle, as a normal caller does.
			f.worker = ""
			jobsPath := "/api/v1/projects/" + handle + "/jobs"
			workersPath := "/api/v1/projects/" + handle + "/workers"
			peer := f.request(t, "POST", workersPath, map[string]any{"name": "Retained owner"})["id"].(string)
			f.request(t, "POST", workersPath, map[string]any{"name": "Next worker"})
			f.request(t, "POST", jobsPath, map[string]any{"title": "Other open job"})
			created := f.request(t, "POST", jobsPath, map[string]any{"title": "Wide history", "worker_id": peer})
			delivery := "/api/v1/projects/" + handle + "/delivery"
			for _, singular := range []string{"job", "worker"} {
				collection := singular + "s"
				firstPath := delivery + "?collection=" + collection + "&" + singular + "_limit=1"
				first := f.request(t, "GET", firstPath, nil)[collection].(map[string]any)
				token := first["cursor"].(string)
				next := f.request(t, "GET", firstPath+"&"+singular+"_cursor="+url.QueryEscape(token), nil)[collection].(map[string]any)
				if len(token) > 4096 || len(next["items"].([]any)) != 1 ||
					first["items"].([]any)[0].(map[string]any)["id"] == next["items"].([]any)[0].(map[string]any)["id"] {
					t.Fatal("delivery cursor did not bound and resume after the wide project")
				}
			}
			jobID := created["id"].(string)
			path := jobsPath + "/" + jobID
			f.request(t, "PATCH", path, map[string]any{"expected_revision": 1, "progress": map[string]any{"summary": "Native progress"}})
			var storedBytes int
			if err := f.store.DB().QueryRowContext(ctx, "SELECT octet_length(state_json) FROM job_history WHERE project_id=? AND job_id=? AND revision=2", projectID, jobID).Scan(&storedBytes); err != nil || storedBytes <= 1<<20 || storedBytes/2 >= 1<<20 {
				t.Fatalf("fixture did not cross only the encoded UTF-16 limit: %d, %v", storedBytes, err)
			}
			exact := f.request(t, "GET", path+"/history/2", nil)["state"].(map[string]any)
			if exact["project_id"] != projectID || exact["progress"].(map[string]any)["summary"] != "Native progress" {
				t.Fatal("exact read did not preserve the retained project ID and progress")
			}
			items := f.request(t, "GET", path+"/history", nil)["items"].([]any)
			if len(items) != 2 || !reflect.DeepEqual(items[1].(map[string]any)["state"], exact) {
				t.Fatal("paged history did not preserve both retained job states")
			}
			bundle := restoreBundle(t, f)
			if _, err := Inspect(ctx, bundle.Path); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "inactive")
			if result, err := Restore(ctx, bundle.Path, dest); err != nil || result.State != "inactive" {
				t.Fatal(result, err)
			}
			db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, table := range []string{"projects", "job_history"} {
				q := "SELECT * FROM " + table + " ORDER BY rowid"
				if want, got := restoreRows(t, f.store.DB(), q), restoreRows(t, db, q); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s did not round trip exactly", table)
				}
			}
		})
	}
}

func TestJobsInventoryPreservesOpaqueSummaryWorker(t *testing.T) {
	f, job := jobsInventoryFixture(t, 10)
	const workerID = "legacy%dispatcher"
	if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", f.project, workerID, "Retained Dispatcher"); err != nil {
		t.Fatal(err)
	}
	f.worker = workerID
	path := "/api/v1/projects/" + f.project + "/jobs/" + job + "/summary"
	f.request(t, "PUT", path, map[string]any{"expected_job_revision": 2, "expected_revision": 1, "title": "Opaque attribution", "body": "Keep the authenticated worker identity."})
	if row := f.request(t, "GET", path+"/history/2", nil); row["worker_id"] != workerID {
		t.Fatal("exact history discarded worker attribution", row)
	}
	page := f.request(t, "GET", path+"/history?limit=1", nil)
	if row := page["items"].([]any)[0].(map[string]any); row["worker_id"] != workerID {
		t.Fatal("paged history discarded worker attribution", row)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if result, err := Restore(t.Context(), bundle.Path, dest); err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const query = "SELECT worker_id FROM job_summary_history WHERE job_id=? AND revision=2"
	var got string
	if err := db.QueryRowContext(t.Context(), query, job).Scan(&got); err != nil || got != workerID {
		t.Fatal("restore changed worker attribution", got, err)
	}
}
