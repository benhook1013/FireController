package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/projectmap"
)

func mapRestoreFixture(t *testing.T) (*restoreFixture, string, string) {
	t.Helper()
	f := newRestoreFixture(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	projectmap.Register(f.handler.(*http.ServeMux), f.store)
	path := "/api/v1/projects/" + f.project
	entry := projectmap.Editable{Kind: "workstream", Title: "Original editorial title", State: "Ready when needed", Description: "Private map description", Where: "A retained position", Next: "Next milestone", Phases: []projectmap.Phase{{ID: "foundation", Name: "Original phase", State: "Waiting"}}, Links: []projectmap.Link{{Label: "Source", URL: "https://example.invalid/source"}}}
	created := f.request(t, "POST", path+"/map/entries", entry)
	id := created["id"].(string)
	var job string
	if err := f.store.DB().QueryRow(`SELECT id FROM jobs WHERE project_id=? LIMIT 1`, f.project).Scan(&job); err != nil {
		t.Fatal(err)
	}
	f.request(t, "PUT", path+"/jobs/"+job+"/workstream", map[string]any{"expected_revision": 0, "workstream_id": id})
	entry.Title = "Renamed editorial title"
	entry.Description = "Changed description must not rewrite original history"
	entry.Phases[0].Name = "Renamed phase"
	entry.Phases[0].Archived = true
	entry.Archived = true
	f.request(t, "PUT", path+"/map/entries/"+id, map[string]any{"expected_revision": 1, "entry": entry})
	return f, id, job
}

func TestProjectMapBundleRetainsEditorialHistoryAndJobAssociation(t *testing.T) {
	f, id, job := mapRestoreFixture(t)
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("map inspection mutated the bundle")
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var first, last projectmap.Entry
	for rev, dest := range map[int]*projectmap.Entry{1: &first, 2: &last} {
		var raw string
		if err = db.QueryRow(`SELECT state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`, f.project, id, rev).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal([]byte(raw), dest); err != nil {
			t.Fatal(err)
		}
	}
	if first.Title != "Original editorial title" || first.Description != "Private map description" || first.Phases[0].Name != "Original phase" || first.Archived || last.Title != "Renamed editorial title" || !last.Archived || !last.Phases[0].Archived {
		t.Fatal("restore lost complete editorial snapshots")
	}
	var retainedID, title string
	var revision int
	if err = db.QueryRow(`SELECT workstream_id,workstream_title,revision FROM job_workstreams WHERE project_id=? AND job_id=?`, f.project, job).Scan(&retainedID, &title, &revision); err != nil {
		t.Fatal(err)
	}
	if retainedID != id || title != "Original editorial title" || revision != 1 {
		t.Fatal("rename/archive rewrote retained association meaning")
	}
}

func TestProjectMapBundleRetainsOrdinarySourceProofIndex(t *testing.T) {
	f, _, _ := mapRestoreFixture(t)
	const lookup = `CREATE INDEX backup_source_proof_lookup ON project_map_import_source_proofs(revision)`
	if _, err := f.store.DB().ExecContext(t.Context(), lookup); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("startup refused ordinary lookup index:", err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var definition string
	if err = db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema
 WHERE type='index' AND name='backup_source_proof_lookup' AND tbl_name='project_map_import_source_proofs'`).Scan(&definition); err != nil || definition != lookup {
		t.Fatalf("restored ordinary index definition = %q: %v", definition, err)
	}
}

func TestProjectMapBundleRetainsOrdinaryImportLookupIndexes(t *testing.T) {
	f, _, _ := mapRestoreFixture(t)
	tables := []string{
		"project_map_import_identities", "project_map_import_approvals",
		"project_map_import_membership", "project_map_import_approval_history",
		"project_map_import_first_captures", "project_map_import_initial_captures",
	}
	for _, table := range tables {
		if _, err := f.store.DB().ExecContext(t.Context(), "CREATE INDEX "+table+"_lookup ON "+table+"(item_key)"); err != nil {
			t.Fatal(err)
		}
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("startup refused ordinary lookup indexes:", err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range tables {
		var definition string
		name := table + "_lookup"
		if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='index' AND name=? AND tbl_name=?`, name, table).Scan(&definition); err != nil ||
			definition != "CREATE INDEX "+name+" ON "+table+"(item_key)" {
			t.Fatalf("restored ordinary index %s definition = %q: %v", name, definition, err)
		}
	}
}

func TestProjectMapBundleRejectsInconsistentRetainedState(t *testing.T) {
	for _, change := range []string{
		`DELETE FROM project_map_entry_history WHERE revision=1`,
		`UPDATE project_map_entries SET title='Scalar disagrees with full snapshot'`,
		`UPDATE project_map_entry_history SET state_json='{}' WHERE revision=1`,
		`UPDATE job_workstreams SET workstream_title='Current disagrees with captured title'`,
		`DELETE FROM job_workstream_history`,
		`UPDATE job_workstream_history SET job_revision=99999`,
		`UPDATE project_map_entry_history SET revision=4 WHERE revision=1`,
	} {
		t.Run(change, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, change)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestProjectMapBundleRetainsFirstCaptureAcrossVersionedRestore(t *testing.T) {
	for _, predecessor := range []string{"9", "10", "11"} {
		t.Run("v"+predecessor, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			path := "/api/v1/projects/" + f.project + "/map/import"
			doc := projectmap.ImportDocument{Version: 1, Source: projectmap.ImportSource{
				Key: "selected-history", RepositoryID: 991, Kind: "prepared", Snapshot: "initial",
				CollectedAt: "2026-10-17T00:00:00Z", TransformationVersion: 1, Scope: "Selected report",
			}, Entries: []projectmap.ImportItem{{SourceKey: "track-one",
				Entry:      projectmap.Editable{Kind: "workstream", Title: "Original imported track", State: "Waiting"},
				Provenance: projectmap.ImportProvenance{References: []string{"https://example.invalid/source"}, Confidence: "medium"},
			}}}
			apply := func(wantRevision int64) {
				t.Helper()
				p := f.request(t, http.MethodPost, path+"/preview", doc)
				if p["ready"] != true {
					t.Fatal("expected a ready import preview")
				}
				receipt := f.request(t, http.MethodPost, path, map[string]any{"document": p["document"], "preview_sha256": p["preview_sha256"]})
				if receipt["revision"] != float64(wantRevision) || receipt["source_key"] != doc.Source.Key {
					t.Fatalf("apply did not record source revision %d: %+v", wantRevision, receipt)
				}
			}
			apply(1)
			doc.Source.Snapshot = "edited"
			doc.Entries[0].ExpectedRevision = 1
			doc.Entries[0].Entry.Title = "Revised imported track"
			apply(2)
			doc.Source.Snapshot = "explicit recapture"
			doc.Entries[0].ExpectedRevision = 2
			apply(3)
			doc.Entries = append(doc.Entries, projectmap.ImportItem{SourceKey: "initial-only",
				Entry:      projectmap.Editable{Kind: "workstream", Title: "Omitted original", State: "Waiting"},
				Provenance: projectmap.ImportProvenance{References: []string{"https://example.invalid/initial"}, Confidence: "medium"},
			})
			doc.Source.Snapshot = "second item first captured"
			apply(4)
			var omittedID string
			if err := f.store.DB().QueryRow(`SELECT entry_id FROM project_map_import_items WHERE project_id=? AND source_key=? AND item_key='initial-only'`, f.project, doc.Source.Key).Scan(&omittedID); err != nil {
				t.Fatal(err)
			}
			doc.Entries = doc.Entries[:1]
			doc.Source.Snapshot = "second item omitted"
			apply(5)
			// Every predecessor fixture predates the derived live-mapping index,
			// including early v11 backups.
			if _, err := f.store.DB().Exec(`DROP INDEX project_map_import_item_source_revision`); err != nil {
				t.Fatal(err)
			}
			drop := `DROP TABLE project_map_import_latest_occurrences;`
			if predecessor != "11" {
				drop += `DROP INDEX project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures;`
				if predecessor == "9" {
					drop += `DROP TABLE project_map_import_first_captures;`
				}
			}
			if _, err := f.store.DB().Exec(drop+`UPDATE metadata SET value=? WHERE key='schema:project_map'`, predecessor); err != nil {
				t.Fatal(err)
			}
			bundle := restoreBundle(t, f)
			before := restoreTree(t, bundle.Path)
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "restored")
			if _, err := Restore(t.Context(), bundle.Path, target); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
				t.Fatal("inspection or restore rewrote the signed bundle")
			}
			db, err := openSnapshot(t.Context(), filepath.Join(target, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var format string
			if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&format); err != nil {
				t.Fatal(err)
			}
			if format != predecessor {
				t.Fatalf("inactive restore changed predecessor stamp: got %s want %s", format, predecessor)
			}
			var hasLatestOccurrenceCatalog bool
			if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_import_latest_occurrences')`).Scan(&hasLatestOccurrenceCatalog); err != nil || hasLatestOccurrenceCatalog {
				t.Fatalf("offline restore changed the predecessor latest occurrence catalog: present=%t err=%v", hasLatestOccurrenceCatalog, err)
			}
			var hasItemRevisionIndex bool
			const seek = `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_import_item_source_revision')`
			if err := db.QueryRow(seek).Scan(&hasItemRevisionIndex); err != nil || hasItemRevisionIndex {
				t.Fatalf("offline restore added a live mapping index: present=%t err=%v", hasItemRevisionIndex, err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			active, err := core.Open(t.Context(), target)
			if err != nil {
				t.Fatal(err)
			}
			defer active.Close()
			if err := projectmap.EnsureSchema(t.Context(), active); err != nil {
				t.Fatal(err)
			}
			db = active.DB()
			if err := db.QueryRow(seek).Scan(&hasItemRevisionIndex); err != nil || !hasItemRevisionIndex {
				t.Fatalf("first startup didn't install the live mapping index: present=%t err=%v", hasItemRevisionIndex, err)
			}
			if err := projectmap.EnsureSchema(t.Context(), active); err != nil {
				t.Fatal("restart:", err)
			}
			if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&format); err != nil || format != "12" {
				t.Fatalf("active schema=%q err=%v", format, err)
			}
			for key, want := range map[string]int64{"initial-only": 4, doc.Entries[0].SourceKey: 5} {
				var latest int64
				if err := db.QueryRow(`SELECT source_revision FROM project_map_import_latest_occurrences
 WHERE project_id=? AND source_key=? AND item_key=?`, f.project, doc.Source.Key, key).Scan(&latest); err != nil || latest != want {
					t.Fatalf("canonical upgrade lost latest occurrence for %s: got=%d want=%d err=%v", key, latest, want, err)
				}
			}
			// Validation and assertions must see the same snapshot, even
			// when no second reader connection is available.
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := projectmap.ValidateSnapshot(ctx, tx); err != nil {
				t.Fatalf("upgraded canonical inventory did not validate: %v", err)
			}
			var initialID string
			var entryRev, sourceRev int64
			if err := tx.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_initial_captures
				WHERE project_id=? AND source_key=? AND item_key='initial-only'`,
				f.project, doc.Source.Key).Scan(&initialID, &entryRev, &sourceRev); err != nil || initialID != omittedID || entryRev != 1 || sourceRev != 4 {
				t.Fatalf("upgrade lost omitted creation authority: id=%q entry=%d source=%d err=%v", initialID, entryRev, sourceRev, err)
			}
			var first int64
			if err := tx.QueryRowContext(ctx, `SELECT source_revision FROM project_map_import_first_captures
				WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=2`,
				f.project, doc.Source.Key, doc.Entries[0].SourceKey).Scan(&first); err != nil || first != 2 {
				t.Fatalf("restore lost original capture: first=%d err=%v", first, err)
			}
			var recapturedEntryRevision int64
			if err := tx.QueryRowContext(ctx, `SELECT entry_revision FROM project_map_import_approval_history
				WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=3`,
				f.project, doc.Source.Key, doc.Entries[0].SourceKey).Scan(&recapturedEntryRevision); err != nil || recapturedEntryRevision != 2 {
				t.Fatalf("restore lost source revision 3 approval for entry revision 2: entry=%d err=%v", recapturedEntryRevision, err)
			}
		})
	}
}

// Physical v1 DDL frozen from the #135 writer (7a635cda), rather than a
// relabeled v11 table whose constraints differ from the predecessor.
const projectMapV1CompactListFixture = `CREATE TABLE project_map_entries (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('workstream','return_point')),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );
CREATE INDEX project_map_entries_order ON project_map_entries(project_id,archived,id);
CREATE INDEX project_map_entries_kind_order ON project_map_entries(project_id,archived,kind,id);
CREATE TABLE project_map_entry_history (
 project_id TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,entry_id,revision),
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 );
CREATE TABLE job_workstreams (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );
CREATE TABLE job_workstream_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK(job_revision>=1),
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id,revision),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );`

func TestProjectMapBundleCompactListPredecessorNamespace(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"canonical v1", ""},
		{"order on metadata", `DROP INDEX project_map_entries_order; CREATE INDEX PROJECT_MAP_ENTRIES_ORDER ON metadata(key)`},
		{"kind order on metadata", `DROP INDEX project_map_entries_kind_order; CREATE INDEX project_map_entries_kind_order ON metadata(key)`},
		{"kind order occupied by view", `DROP INDEX project_map_entries_kind_order; CREATE VIEW project_map_entries_kind_order AS SELECT key FROM metadata`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreFixture(t)
			if err := f.store.EnsureSchema(t.Context(), "project_map", []string{projectMapV1CompactListFixture}); err != nil {
				t.Fatal(err)
			}
			bundle := restoreBundle(t, f)
			if tc.change != "" {
				mutateBundleSQL(t, bundle.Path, tc.change)
			}
			assertMapBundleInventory(t, bundle.Path, tc.change == "")
		})
	}
}

func TestProjectMapBundleImportSourceAndHistoryUniqueness(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		valid        bool
	}{
		{"canonical v12 and nonunique lookup", `CREATE INDEX backup_source_lookup ON project_map_import_sources(source_key)`, true},
		{"global source key unique", `CREATE UNIQUE INDEX backup_global_source_key ON project_map_import_sources(source_key)`, false},
		{"partial write constraint", `CREATE UNIQUE INDEX backup_partial_source_key ON project_map_import_sources(source_key) WHERE revision>1`, false},
		{"item nonunique lookup", `CREATE INDEX backup_item_lookup ON project_map_import_items(project_id,entry_id)`, true},
		{"history nonunique lookup", `CREATE INDEX backup_history_lookup ON project_map_import_history(project_id,source_key)`, true},
		{"history uniqueness blocks another revision", `CREATE UNIQUE INDEX backup_one_history_row ON project_map_import_history(project_id,source_key)`, false},
		{"history equivalent formatting", "", true},
		{"history check blocks another revision", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			path := "/api/v1/projects/" + f.project + "/map/import"
			doc := projectmap.ImportDocument{Version: 1, Source: projectmap.ImportSource{Key: "retained-source", RepositoryID: 991, Kind: "prepared", Snapshot: "initial", CollectedAt: "2026-10-17T00:00:00Z", TransformationVersion: 1, Scope: "Selected report"}, Entries: []projectmap.ImportItem{{SourceKey: "one", Entry: projectmap.Editable{Kind: "workstream", Title: "Imported", State: "Waiting"}, Provenance: projectmap.ImportProvenance{References: []string{"https://example.invalid/source"}, Confidence: "medium"}}}}
			preview := f.request(t, http.MethodPost, path+"/preview", doc)
			if preview["ready"] != true {
				t.Fatal("expected a ready import preview", preview)
			}
			receipt := f.request(t, http.MethodPost, path, map[string]any{"document": preview["document"], "preview_sha256": preview["preview_sha256"]})
			if receipt["source_key"] != doc.Source.Key {
				t.Fatal("missing import receipt", receipt)
			}
			var revisions int
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM project_map_import_history WHERE project_id=? AND source_key=?`, f.project, doc.Source.Key).Scan(&revisions); err != nil || revisions != 1 {
				t.Fatalf("want exactly one accepted source revision before adding the constraint: count=%d err=%v", revisions, err)
			}
			bundle := restoreBundle(t, f)
			change := tc.change
			if change == "" {
				var ddl string
				if err := f.store.DB().QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE type='table' AND name='project_map_import_history'`).Scan(&ddl); err != nil {
					t.Fatal(err)
				}
				formatted := strings.Replace(ddl, "CHECK(revision>=1)", "CHECK( revision >= 1 )", 1)
				if !tc.valid {
					formatted = strings.Replace(ddl, "CHECK(revision>=1)", "CHECK(revision=1)", 1)
				}
				if formatted == ddl {
					t.Fatal("fixture did not change the revision DDL")
				}
				change = `PRAGMA foreign_keys=OFF;
					CREATE TEMP TABLE retained_history AS SELECT * FROM project_map_import_history;
					DROP TABLE project_map_import_history;` + formatted +
					`; INSERT INTO project_map_import_history SELECT * FROM retained_history; DROP TABLE retained_history;`
			}
			mutateBundleSQL(t, bundle.Path, change)
			assertMapBundleInventory(t, bundle.Path, tc.valid)
		})
	}
}

func assertMapBundleInventory(t *testing.T, bundle string, valid bool) {
	t.Helper()
	before := restoreTree(t, bundle)
	_, inspectErr := Inspect(t.Context(), bundle)
	dst := filepath.Join(t.TempDir(), "inactive")
	_, restoreErr := Restore(t.Context(), bundle, dst)
	if valid {
		if inspectErr != nil || restoreErr != nil {
			t.Fatal("valid layout refused", inspectErr, restoreErr)
		}
	} else {
		backupCode(t, inspectErr, "backup_invalid")
		backupCode(t, restoreErr, "backup_invalid")
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatal("refused layout left a destination", err)
		}
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle)) {
		t.Fatal("inventory mutated the source bundle")
	}
}

func TestProjectMapBackupRequiresVersionedLatestOccurrenceCatalog(t *testing.T) {
	ctx := t.Context()
	f, _, _ := mapRestoreFixture(t)
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatalf("current v12 catalog was refused: %v", err)
	}

	mutateBundleSQL(t, bundle.Path, `DROP INDEX project_map_import_latest_occurrence_source_revision`)
	_, err := Inspect(ctx, bundle.Path)
	backupCode(t, err, "backup_invalid")

	mutateBundleSQL(t, bundle.Path, `DROP TABLE project_map_import_latest_occurrences;
 UPDATE metadata SET value='11' WHERE key='schema:project_map'`)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatalf("authentic v11 without the v12 catalog was refused: %v", err)
	}

	mutateBundleSQL(t, bundle.Path, `CREATE INDEX PROJECT_MAP_IMPORT_LATEST_OCCURRENCE_SOURCE_REVISION ON metadata(key)`)
	_, err = Inspect(ctx, bundle.Path)
	backupCode(t, err, "backup_invalid")
}

func TestProjectMapBundleMembershipSourceRevisionIndexCompatibility(t *testing.T) {
	const name = "project_map_import_membership_source_revision"
	const drop = "DROP INDEX " + name + "; "
	const v11 = "DROP TABLE project_map_import_latest_occurrences; UPDATE metadata SET value='11' WHERE key='schema:project_map'; "
	const v10 = "DROP TABLE project_map_import_latest_occurrences; DROP INDEX project_map_import_item_source_revision; DROP TABLE project_map_import_initial_captures; UPDATE metadata SET value='10' WHERE key='schema:project_map'; "
	for _, tc := range []struct {
		name, change string
		valid        bool
	}{
		{"installed v12", "", true},
		{"v11 before the derived lookup", drop + v11, true},
		{"v11 with the derived lookup", v11, true},
		{"v10 without the derived lookup", drop + v10, true},
		{"v10 cannot retain the v11 lookup", v10, false},
		{"wrong owner", drop + "CREATE INDEX " + name + " ON metadata(key)", false},
		{"wrong case", drop + "CREATE INDEX PROJECT_MAP_IMPORT_MEMBERSHIP_SOURCE_REVISION ON project_map_import_membership(project_id,source_key,source_revision)", false},
		{"wrong key layout", drop + "CREATE INDEX " + name + " ON project_map_import_membership(project_id,source_revision)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			bundle := restoreBundle(t, f)
			if tc.change != "" {
				mutateBundleSQL(t, bundle.Path, tc.change)
			}
			assertMapBundleInventory(t, bundle.Path, tc.valid)
		})
	}
}
