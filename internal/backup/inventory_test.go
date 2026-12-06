package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/presentationmodel"
	"github.com/benhook1013/FireController/internal/projectmap"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewruntime"
	"github.com/benhook1013/FireController/internal/reviews"
)

func resealBundle(t *testing.T, path string, edit func(*Manifest)) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(path, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if json.Unmarshal(body, &m) != nil {
		t.Fatal("manifest")
	}
	if edit != nil {
		edit(&m)
	}
	actual, err := hashPrivate(t.Context(), filepath.Join(path, "firecontroller.sqlite"), maxDatabaseBytes)
	if err != nil {
		t.Fatal(err)
	}
	m.Database = actual
	body, err = canonicalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if os.WriteFile(filepath.Join(path, "manifest.json"), body, 0600) != nil || os.WriteFile(filepath.Join(path, "manifest.sha256"), []byte(hex.EncodeToString(sum[:])+"\n"), 0600) != nil {
		t.Fatal("reseal fixture")
	}
}
func mutateBundleSQL(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(path, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(query, args...); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	resealBundle(t, path, nil)
}
func TestInventorySnapshotSchemaCompatibilityWithoutMigration(t *testing.T) {
	// A legitimate core-only installation has no optional domain tables.
	dir := filepath.Join(t.TempDir(), "plain")
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	created, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if created.ArtifactCount != 0 {
		t.Fatal(created)
	}
	if _, err = Inspect(t.Context(), created.Path); err != nil {
		t.Fatal("plain coordination rejected", err)
	}
	// Reconstruct known jobs v1 in this disposable fixture, then prove inspection
	// accepts its truthful old metadata without adding the v2 checkpoint table.
	if err = jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if _, err = store.DB().Exec(`DROP TABLE note_revisions; DROP TABLE notes; DROP TABLE worker_pause_history; DROP TABLE worker_pause_state; DROP TABLE worker_primary_job_history; DROP TABLE worker_primary_jobs; DROP TABLE job_updates; DROP TABLE job_checklists; DROP TABLE job_checklist_history; DROP TABLE job_checkpoints; UPDATE metadata SET value='1' WHERE key='schema:jobs'`); err != nil {
		t.Fatal(err)
	}
	created, err = Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	before := restoreTree(t, created.Path)
	if _, err = Inspect(t.Context(), created.Path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, created.Path)) {
		t.Fatal("old schema migrated during inspection")
	}
	for _, change := range []string{`PRAGMA user_version=99`, `UPDATE metadata SET value='99' WHERE key='schema:jobs'`, `INSERT INTO metadata(key,value) VALUES('schema:unknown_domain','1')`, `UPDATE metadata SET value='2' WHERE key='schema:jobs'`, `DELETE FROM metadata WHERE key='schema:jobs'`, `INSERT INTO metadata(key,value) VALUES('restore:state','inactive')`} {
		t.Run(change, func(t *testing.T) {
			fresh, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, fresh.Path, change)
			_, err = Inspect(t.Context(), fresh.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}
func TestInventoryManifestHashPathPrivacyAndCompletenessFailures(t *testing.T) {
	for _, kind := range []string{"checksum", "path", "hash", "null_artifacts", "extra_file", "missing_marker", "symlink", "public_mode", "missing_database"} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreFixture(t)
			s := restoreBundle(t, f)
			switch kind {
			case "checksum":
				os.WriteFile(filepath.Join(s.Path, "manifest.sha256"), []byte(strings.Repeat("0", 64)+"\n"), 0600)
			case "path":
				resealBundle(t, s.Path, func(m *Manifest) { m.Artifacts[0].Path = "../outside" })
			case "hash":
				resealBundle(t, s.Path, func(m *Manifest) { m.Artifacts[0].SHA256 = strings.Repeat("0", 64) })
			case "null_artifacts":
				resealBundle(t, s.Path, func(m *Manifest) { m.Artifacts = nil })
			case "extra_file":
				os.WriteFile(filepath.Join(s.Path, "private-token"), []byte("must not be in bundle"), 0600)
			case "missing_marker":
				os.Remove(filepath.Join(s.Path, "manifest.sha256"))
			case "symlink":
				os.Remove(filepath.Join(s.Path, "manifest.json"))
				os.Symlink(filepath.Join(f.dir, "bootstrap-admin.token"), filepath.Join(s.Path, "manifest.json"))
			case "public_mode":
				os.Chmod(filepath.Join(s.Path, "firecontroller.sqlite"), 0644)
			case "missing_database":
				os.Remove(filepath.Join(s.Path, "firecontroller.sqlite"))
			}
			_, err := Inspect(t.Context(), s.Path)
			backupCode(t, err, "backup_invalid")
			if strings.Contains(err.Error(), s.Path) || strings.Contains(err.Error(), f.token) {
				t.Fatal("diagnostic leaked source")
			}
		})
	}
}
func TestInventoryReferencesCannotBeResealedAroundMissingOrChangedRawBytes(t *testing.T) {
	for _, kind := range []string{"missing_cli", "changed_cli", "changed_ref_bytes", "changed_ref_hash", "hosted_index_disagrees", "foreign_key", "custom_trigger", "altered_canonical_trigger"} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreFixture(t)
			cli, hosted := bundleNativeReferences(t, f)
			_ = hosted
			s := restoreBundle(t, f)
			switch kind {
			case "missing_cli":
				os.Remove(filepath.Join(s.Path, filepath.FromSlash(cli)))
				resealBundle(t, s.Path, func(m *Manifest) {
					var keep []Artifact
					for _, a := range m.Artifacts {
						if a.Path != cli {
							keep = append(keep, a)
						}
					}
					m.Artifacts = keep
				})
			case "changed_cli":
				p := filepath.Join(s.Path, filepath.FromSlash(cli))
				os.WriteFile(p, []byte("changed raw capture"), 0600)
				resealBundle(t, s.Path, func(m *Manifest) {
					for i, a := range m.Artifacts {
						if a.Path == cli {
							actual, err := hashPrivate(t.Context(), p, maxCLICaptureBytes)
							if err != nil {
								t.Fatal(err)
							}
							actual.Path = cli
							m.Artifacts[i] = actual
						}
					}
				})
			case "changed_ref_bytes":
				mutateBundleSQL(t, s.Path, `UPDATE review_execution_evidence SET body_json=json_set(body_json,'$.capture.capture_bytes',999)`)
			case "changed_ref_hash":
				mutateBundleSQL(t, s.Path, `UPDATE review_execution_evidence SET fingerprint=?`, strings.Repeat("0", 64))
			case "hosted_index_disagrees":
				mutateBundleSQL(t, s.Path, `UPDATE review_hosted_observations SET capture_bytes=capture_bytes+1`)
			case "foreign_key":
				mutateBundleSQL(t, s.Path, `UPDATE jobs SET project_id='nonexistent-project'`)
			case "custom_trigger":
				mutateBundleSQL(t, s.Path, `CREATE TRIGGER corrupt_restore AFTER UPDATE ON credentials BEGIN UPDATE jobs SET brief='corrupted'; END`)
			case "altered_canonical_trigger":
				mutateBundleSQL(t, s.Path, `CREATE TRIGGER review_runs_snapshot_revision_insert INSTEAD OF INSERT ON review_runs BEGIN SELECT 1; END`)
			}
			_, err := Inspect(t.Context(), s.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}
func TestInventoryExcludesUnrecognizedNonregularEntries(t *testing.T) {
	f := newRestoreFixture(t)
	outside := filepath.Join(t.TempDir(), "unrelated-private-file")
	if err := os.WriteFile(outside, []byte("unrelated bytes must stay outside the backup"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"review-captures", "hosted-review-captures"} {
		dir := filepath.Join(f.dir, name)
		cache := filepath.Join(dir, "cache")
		if err := os.Mkdir(cache, 0700); err != nil {
			t.Fatal(err)
		}
		// A capture-shaped name below an unrelated directory is not a final
		// managed artifact; inventory must not recursively traverse this cache.
		if err := os.WriteFile(filepath.Join(cache, core.NewID("review_attempt")+".json"), []byte("nested private cache"), 0600); err != nil {
			t.Fatal(err)
		}
		for link, target := range map[string]string{
			"unrelated-link": outside,
			"dangling-link":  filepath.Join(dir, "absent"),
			core.NewID("review_attempt") + ".json.tmp": outside,
		} {
			if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
		}
	}
	beforeFiles := map[string]map[string]string{}
	for _, name := range []string{"review-captures", "hosted-review-captures"} {
		beforeFiles[name] = restoreTree(t, filepath.Join(f.dir, name))
	}
	beforeRows := backupRows(t, f.store.DB())
	created, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("unrelated nonregular entries prevented backup", err)
	}
	if created.ArtifactCount != 2 { // Genuine CLI and hosted forensic files from the fixture.
		t.Fatal("unrelated entries changed the final artifact inventory", created.ArtifactCount)
	}
	if _, err = Inspect(t.Context(), created.Path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err = Restore(t.Context(), created.Path, target); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{created.Path, target} {
		for _, name := range []string{"review-captures", "hosted-review-captures"} {
			entries, err := os.ReadDir(filepath.Join(root, name))
			if err != nil || len(entries) != 1 || !entries[0].Type().IsRegular() {
				t.Fatal("excluded source entries appeared in bundle or restore", err)
			}
		}
	}
	for name, files := range beforeFiles {
		if !reflect.DeepEqual(files, restoreTree(t, filepath.Join(f.dir, name))) {
			t.Fatal("backup or restore changed source capture files")
		}
		for _, link := range []string{"unrelated-link", "dangling-link"} {
			if _, err := os.Readlink(filepath.Join(f.dir, name, link)); err != nil {
				t.Fatal("excluded symlink changed", err)
			}
		}
	}
	if !reflect.DeepEqual(beforeRows, backupRows(t, f.store.DB())) {
		t.Fatal("backup or restore changed source rows")
	}
	if body, err := os.ReadFile(outside); err != nil || string(body) != "unrelated bytes must stay outside the backup" {
		t.Fatal("unrelated symlink target changed", err)
	}
}

func TestInventorySourceSymlinkNonregularLimitsAndHostedFilenameHash(t *testing.T) {
	for _, kind := range []string{"symlink", "fifo_like_directory", "hosted_symlink", "hosted_directory", "oversize_cli", "hosted_wrong_hash", "directory_symlink", "custom_trigger"} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreFixture(t)
			dir := filepath.Join(f.dir, "review-captures")
			name := core.NewID("review_attempt") + ".json"
			if kind == "hosted_symlink" || kind == "hosted_directory" {
				dir = filepath.Join(f.dir, "hosted-review-captures")
				name = core.NewID("review_attempt") + "-hosted-" + strings.Repeat("0", 64) + ".json"
			}
			switch kind {
			case "symlink", "hosted_symlink":
				if err := os.Symlink(filepath.Join(f.dir, "bootstrap-admin.token"), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			case "fifo_like_directory", "hosted_directory":
				if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
					t.Fatal(err)
				}
			case "oversize_cli":
				file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if file.Truncate(maxCLICaptureBytes+1) != nil {
					t.Fatal("truncate")
				}
				file.Close()
			case "hosted_wrong_hash":
				os.WriteFile(filepath.Join(f.dir, "hosted-review-captures", core.NewID("review_attempt")+"-hosted-"+strings.Repeat("0", 64)+".json"), []byte("raw forensic bytes"), 0600)
			case "directory_symlink":
				os.Rename(dir, dir+"-owned-original")
				os.Symlink(dir+"-owned-original", dir)
			case "custom_trigger":
				if _, err := f.store.DB().Exec(`CREATE TRIGGER unsupported_source_trigger AFTER UPDATE ON credentials BEGIN SELECT 1; END`); err != nil {
					t.Fatal(err)
				}
			}
			root := filepath.Join(t.TempDir(), "bundles")
			_, err := Create(t.Context(), f.store, f.dir, root)
			backupCode(t, err, "backup_invalid")
			entries, readErr := os.ReadDir(root)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatal("failed bundle published")
			}
		})
	}
}
func TestInventoryCopyPrivateNeverReplacesAndCanceledInspectIsReadOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "private")
	if os.Mkdir(root, 0700) != nil {
		t.Fatal("mkdir")
	}
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "existing")
	os.WriteFile(source, []byte("owned source"), 0600)
	os.WriteFile(target, []byte("old destination"), 0600)
	_, err := copyPrivate(t.Context(), source, target, 1024)
	backupCode(t, err, "backup_exists")
	body, _ := os.ReadFile(target)
	if string(body) != "old destination" {
		t.Fatal("destination replaced")
	}
	f := newRestoreFixture(t)
	s := restoreBundle(t, f)
	before := restoreTree(t, s.Path)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Inspect(ctx, s.Path)
	backupCode(t, err, "backup_unavailable")
	if !reflect.DeepEqual(before, restoreTree(t, s.Path)) {
		t.Fatal("canceled inspect changed bundle")
	}
}

func TestInventoryRejectsRehashedForeignKeyCascadeBeforeRestore(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	// Keep every visible jobs column and ordinary FK, but add a composite update
	// cascade to a metadata value rotated by Restore. Integrity/FK data checks
	// alone pass because this fixture starts in a referentially valid state.
	mutateBundleSQL(t, bundle.Path, `
 PRAGMA foreign_keys=OFF;
 CREATE UNIQUE INDEX malicious_metadata_pair ON metadata(key,value);
 CREATE TABLE altered_jobs (
 project_id TEXT NOT NULL,id TEXT NOT NULL,title TEXT NOT NULL,brief TEXT NOT NULL,worker_id TEXT,
 status TEXT NOT NULL CHECK(status IN ('active','parked','blocked','completed')),
 revision INTEGER NOT NULL CHECK(revision>=1),created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(title,brief) REFERENCES metadata(key,value) ON UPDATE CASCADE);
 INSERT INTO altered_jobs SELECT project_id,id,'signing_key',(SELECT value FROM metadata WHERE key='signing_key'),worker_id,status,revision,created_at,updated_at FROM jobs;
 DROP TABLE jobs;
 ALTER TABLE altered_jobs RENAME TO jobs;`)
	before := restoreTree(t, bundle.Path)
	_, inspectErr := Inspect(t.Context(), bundle.Path)
	if inspectErr == nil {
		t.Error("rehashed noncanonical FK cascade was accepted by inspection")
	} else {
		backupCode(t, inspectErr, "backup_invalid")
	}
	destination := filepath.Join(t.TempDir(), "restore-must-not-start")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err == nil {
		db, openErr := openSnapshot(t.Context(), filepath.Join(restored.Destination, "firecontroller.sqlite"))
		if openErr != nil {
			t.Fatal(openErr)
		}
		var brief, key string
		readErr := db.QueryRow(`SELECT brief,(SELECT value FROM metadata WHERE key='signing_key') FROM jobs LIMIT 1`).Scan(&brief, &key)
		db.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if brief == key {
			t.Error("unsupported FK reached restore identity rotation and cascaded into retained job brief")
		}
		t.Fatal("Restore accepted a noncanonical FK definition")
	}
	backupCode(t, err, "backup_invalid")
	if _, err = os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("invalid schema reached destination writes")
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("rejection changed retained bundle data")
	}
}

func TestInventoryRejectsChangedMissingDuplicateForeignKeysAndGeneratedColumns(t *testing.T) {
	for _, change := range []string{"update_action", "delete_action", "missing", "duplicate", "generated"} {
		t.Run(change, func(t *testing.T) {
			f := newRestoreFixture(t)
			bundle := restoreBundle(t, f)
			create := `CREATE TABLE altered_jobs (
 project_id TEXT NOT NULL,id TEXT NOT NULL,title TEXT NOT NULL,brief TEXT NOT NULL,worker_id TEXT,
 status TEXT NOT NULL CHECK(status IN ('active','parked','blocked','completed')),
 revision INTEGER NOT NULL CHECK(revision>=1),created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id));`
			switch change {
			case "update_action":
				create = strings.Replace(create, "REFERENCES projects(id) ON DELETE CASCADE", "REFERENCES projects(id) ON UPDATE CASCADE ON DELETE CASCADE", 1)
			case "delete_action":
				create = strings.Replace(create, "ON DELETE CASCADE", "ON DELETE SET NULL", 1)
			case "missing":
				create = strings.Replace(create, "FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE,", "", 1)
			case "duplicate":
				create = strings.Replace(create, "PRIMARY KEY(project_id,id),", "PRIMARY KEY(project_id,id), FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE,", 1)
			case "generated":
				create = strings.Replace(create, "PRIMARY KEY(project_id,id),", "ignored_generated TEXT GENERATED ALWAYS AS (brief) VIRTUAL, PRIMARY KEY(project_id,id),", 1)
			}
			mutateBundleSQL(t, bundle.Path, `PRAGMA foreign_keys=OFF;`+create+`INSERT INTO altered_jobs(project_id,id,title,brief,worker_id,status,revision,created_at,updated_at) SELECT project_id,id,title,brief,worker_id,status,revision,created_at,updated_at FROM jobs; DROP TABLE jobs; ALTER TABLE altered_jobs RENAME TO jobs;`)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestInventoryCanonicalForeignKeysRemainSupportedAcrossOlderSchemas(t *testing.T) {
	cases := []struct {
		domain  string
		version int
	}{
		{"jobs", 1}, {"jobs", 2}, {"jobs", 3}, {"jobs", 4}, {"jobs", 5},
		{"reviews", 1}, {"reviews", 2},
		{"review_execution", 1}, {"review_execution", 2}, {"review_execution", 3}, {"review_execution", 4}, {"review_execution", 5},
		{"review_execution", 6}, {"review_execution", 7}, {"review_execution", 8}, {"review_execution", 9},
		{"review_evidence", 1}, {"review_evidence", 2}, {"review_adjudication", 1},
		{"review_source_refresh", 1}, {"review_source_refresh", 2},
	}
	for _, test := range cases {
		t.Run(test.domain+"/"+string(rune('0'+test.version)), func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source")
			store, err := core.Open(t.Context(), source)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			for index, ensure := range []func(context.Context, *core.Store) error{jobs.EnsureSchema, inbox.EnsureSchema, reviews.EnsureSchema, reviewexec.EnsureSchema} {
				if test.domain == "reviews" && index == 2 {
					err = installLegacyReviewInventorySchema(t.Context(), store, test.version)
				} else {
					err = ensure(t.Context(), store)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			var statements []string
			switch test.domain {
			case "jobs":
				statements = []string{`DROP TABLE note_revisions`, `DROP TABLE notes`}
				if test.version < 5 {
					statements = append(statements, `DROP TABLE worker_pause_history`, `DROP TABLE worker_pause_state`)
				}
				if test.version < 4 {
					statements = append(statements, `DROP TABLE worker_primary_job_history`, `DROP TABLE worker_primary_jobs`)
				}
				if test.version < 3 {
					statements = append(statements, `DROP TABLE job_updates`, `DROP TABLE job_checklists`, `DROP TABLE job_checklist_history`)
				}
				if test.version < 2 {
					statements = append(statements, `DROP TABLE job_checkpoints`)
				}
			case "reviews":
				// The independent original physical schema is already installed.

			case "review_execution":

				conn, err := store.DB().Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				legacy := []string{`PRAGMA foreign_keys=OFF`}
				if test.version < 9 {
					legacy = append(legacy,
						`DROP TABLE review_operation_waits`,
						`DROP INDEX review_operations_draft_probe`,
						`DROP INDEX review_transitions_exhaustion_time`,
						`DROP INDEX review_transitions_exhaustion_attempt`,
						`UPDATE metadata SET value='2' WHERE key='schema:review_execution_indexes'`,
						`CREATE TABLE review_execution_attempts_next(id TEXT PRIMARY KEY,operation_id TEXT NOT NULL UNIQUE REFERENCES review_operations(id),project_id TEXT NOT NULL REFERENCES projects(id),provider TEXT NOT NULL,account TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,anchor_json TEXT NOT NULL,intent TEXT NOT NULL,external_id TEXT NOT NULL)`,
						`INSERT INTO review_execution_attempts_next SELECT id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id FROM review_execution_attempts`,
						`DROP TABLE review_execution_attempts`,
						`ALTER TABLE review_execution_attempts_next RENAME TO review_execution_attempts`,
					)
				}
				legacy = append(legacy,
					`CREATE TABLE review_execution_reservations_next(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),PRIMARY KEY(provider,repository_id,pull_number,action_class),UNIQUE(provider,account,action_class))`,
					`INSERT INTO review_execution_reservations_next SELECT provider,repository_id,pull_number,action_class,account,attempt_id FROM review_execution_reservations`,
					`DROP TABLE review_execution_reservations`,
					`ALTER TABLE review_execution_reservations_next RENAME TO review_execution_reservations`,
				)
				if test.version < 7 {
					legacy = append(legacy, `ALTER TABLE review_operations DROP COLUMN allow_out_of_order`)
				}
				if test.version < 8 {
					legacy = append(legacy, `ALTER TABLE review_operations DROP COLUMN override_file_limit`)
				}
				legacy = append(legacy, `PRAGMA foreign_keys=ON`)
				for _, statement := range legacy {
					if _, err := conn.ExecContext(t.Context(), statement); err != nil {
						t.Fatal(statement, err)
					}
				}
				conn.Close()
				// DROP TABLE removed its derived-proof triggers. Preserve the
				// independently current comparison domain on this predecessor.
				for _, statement := range reviewexec.ComparisonSchemaSQL() {
					if strings.HasPrefix(statement, "CREATE TRIGGER ") {
						if _, err := store.DB().Exec(strings.Replace(statement, "CREATE TRIGGER ", "CREATE TRIGGER IF NOT EXISTS ", 1)); err != nil {
							t.Fatal(err)
						}
					}
				}
				statements = nil
				if test.version < 6 {
					statements = append(statements, `DROP TABLE review_hosted_allowance_queries`, `DROP TABLE review_hosted_preflight`)
				}
				if test.version < 4 {
					statements = append(statements, `DROP TABLE review_cli_preflight`)
				}
				if test.version < 3 {
					statements = append(statements, `ALTER TABLE review_operations DROP COLUMN policy_revision`)
				}
				if test.version < 2 {
					statements = append(statements, `ALTER TABLE review_operations DROP COLUMN capability_fingerprint`)
				}
			case "review_evidence":
				statements = []string{`DROP INDEX review_evidence_hosted_publication`, `DROP INDEX review_evidence_hosted_run`, `DROP TABLE review_hosted_observations`}
				if test.version == 1 {
					statements = append(statements, `DROP INDEX review_evidence_operation`)
				}
			case "review_adjudication":
				// This genuine pre-route predecessor had neither derived extension.
				// Refuse fixture construction rather than discard retained authority.
				for _, table := range []string{"review_route_policy_facts", "review_route_policy_invalidations", "review_comparison_proofs"} {
					var count int
					if err := store.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
						t.Fatal("predecessor fixture must not discard derived authority", table, count, err)
					}
				}
				definitions := append(reviewexec.RoutePolicySchemaSQL(), reviewexec.ComparisonSchemaSQL()...)
				for _, definition := range definitions {
					fields := strings.Fields(definition)
					if len(fields) > 2 && fields[1] == "TRIGGER" {
						statements = append(statements, `DROP TRIGGER `+fields[2])
					}
				}
				statements = append(statements, `DROP TABLE review_route_policy_invalidations`, `DROP TABLE review_route_policy_facts`, `DELETE FROM metadata WHERE key='schema:review_route_policy'`, `DROP TABLE review_comparison_proofs`, `DELETE FROM metadata WHERE key='schema:review_comparison'`, `DROP TABLE review_finding_route_revisions`, `DROP TABLE review_finding_routes`)
			case "review_source_refresh":
				rows, e := store.DB().Query(`SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='review_source_refreshes' AND sql IS NOT NULL`)
				if e != nil {
					t.Fatal(e)
				}
				for rows.Next() {
					var name string
					if rows.Scan(&name) != nil {
						t.Fatal("index fixture")
					}
					statements = append(statements, `DROP INDEX "`+name+`"`)
				}
				rows.Close()
				statements = append(statements, `ALTER TABLE review_source_refreshes DROP COLUMN include_readiness`, `ALTER TABLE review_source_refreshes DROP COLUMN review_state_json`)
				if test.version == 1 {
					statements = append(statements, `ALTER TABLE review_source_refreshes DROP COLUMN include_ci`, `ALTER TABLE review_source_refreshes DROP COLUMN ci_observation_json`)
				}
			}
			for _, statement := range statements {
				if _, err = store.DB().Exec(statement); err != nil {
					t.Fatal(statement, err)
				}
			}
			if _, err = store.DB().Exec(`UPDATE metadata SET value=? WHERE key=?`, test.version, "schema:"+test.domain); err != nil {
				t.Fatal(err)
			}
			before := backupRows(t, store.DB())
			created, err := Create(t.Context(), store, source, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal("supported canonical FK schema refused", err)
			}
			if _, err = Inspect(t.Context(), created.Path); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
				t.Fatal("old source migrated by validation")
			}
		})
	}
}

func TestInventoryRejectsCommentOnlyReviewFlagConstraints(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	clause := ", " + reviewOrderDDL + ", " + reviewFileLimitDDL + ",FOREIGN KEY(project_id,configuration_revision)"
	mutateBundleSQL(t, bundle.Path, `PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(replace(sql,'CHECK(allow_out_of_order IN (0,1))',''),'CHECK(override_file_limit IN (0,1))','') || ? WHERE type='table' AND name='review_operations'; PRAGMA writable_schema=OFF;`, " /*"+clause+"*/")
	before := restoreTree(t, bundle.Path)
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
	destination := filepath.Join(t.TempDir(), "must-not-restore")
	_, err = Restore(t.Context(), bundle.Path, destination)
	backupCode(t, err, "backup_invalid")
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("damaged schema reached destination writes")
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection changed bundle")
	}
}

func TestInventoryRejectsLiteralOnlyReviewFlagConstraints(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	clause := ", " + reviewOrderDDL + ", " + reviewFileLimitDDL + ",FOREIGN KEY(project_id,configuration_revision)"
	mutateBundleSQL(t, bundle.Path, `PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=substr(replace(replace(sql,'CHECK(allow_out_of_order IN (0,1))',''),'CHECK(override_file_limit IN (0,1))',''),1,length(replace(replace(sql,'CHECK(allow_out_of_order IN (0,1))',''),'CHECK(override_file_limit IN (0,1))',''))-1) || ? WHERE type='table' AND name='review_operations'; PRAGMA writable_schema=OFF;`, ", CHECK('"+clause+"' <> ''))")
	before := restoreTree(t, bundle.Path)
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
	destination := filepath.Join(t.TempDir(), "must-not-restore")
	_, err = Restore(t.Context(), bundle.Path, destination)
	backupCode(t, err, "backup_invalid")
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("literal-only guards reached restore")
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection changed bundle")
	}
}

func TestReviewOrderStructureSkipsQuotedTokens(t *testing.T) {
	for _, token := range []string{"'" + reviewOrderDDL + "'", "'escaped''" + reviewOrderDDL + "'", "\"" + reviewOrderDDL + "\"", "`" + reviewOrderDDL + "`", "[" + reviewOrderDDL + "]"} {
		got, ok := reviewOrderSQLStructure("before " + token + " after")
		if !ok || strings.Contains(got, reviewOrderDDL) || strings.Join(strings.Fields(got), " ") != "before after" {
			t.Fatal(token, got, ok)
		}
	}
	for _, token := range []string{"'unclosed", "\"unclosed", "`unclosed", "[unclosed"} {
		if _, ok := reviewOrderSQLStructure(token); ok {
			t.Fatal("unclosed accepted", token)
		}
	}
}

func backupCLIExhaustionArtifact(t *testing.T, f *restoreFixture) (string, []byte) {
	t.Helper()
	attempt, operation := core.NewID("review_attempt"), core.NewID("review_operation")
	at := "2026-01-01T00:00:00Z"
	anchor := reviewexec.Anchor{RepositoryID: 991, Repository: "synthetic/restore", PullNumber: 2, BaseRef: "main", CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ParentSHA: strings.Repeat("b", 40), MergeBaseSHA: strings.Repeat("b", 40), PatchSHA256: strings.Repeat("c", 64), ObservedAt: at}
	record := reviewexec.CLIExhaustionRecovery{
		Operation:   reviewexec.Operation{ID: operation, ProjectID: f.project, ActorID: f.principal, WorkerID: f.worker, ConfigurationRevision: 1, PolicyRevision: 1, CapabilityFingerprint: strings.Repeat("f", 64), PullNumber: 2, Channel: "cli", HeadSHA: anchor.CandidateSHA, State: "preparing", Revision: 2, Reason: "preparing", AttemptID: attempt, CreatedAt: at, UpdatedAt: at},
		Attempt:     reviewexec.Attempt{ID: attempt, OperationID: operation, ProjectID: f.project, Provider: "coderabbit", Account: "fixture-account", State: "preparing", Revision: 1},
		Observation: reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: at, Remaining: 0, Limit: 5, FullCapacityInMS: 12000, RollingWindowMS: 3600000, ChangedFiles: 2},
	}
	store, err := reviewruntime.NewCLIExhaustionStore(filepath.Join(f.dir, "cli-exhaustion-captures"), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	path := "cli-exhaustion-captures/" + attempt + ".json"
	body, err := os.ReadFile(filepath.Join(f.dir, path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reviewruntime.DecodeCLIExhaustionArtifact(attempt, body); err != nil {
		t.Fatal("saved artifact decode", err)
	}
	var preflight int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM review_cli_preflight WHERE attempt_id=?", attempt).Scan(&preflight); err != nil || preflight != 0 {
		t.Fatal("artifact fixture already SQL-retained", preflight, err)
	}
	return path, body
}

func TestInventoryCLIExhaustionPreSQLWithoutWorkspaceRoundTrip(t *testing.T) {
	f := newRestoreFixture(t)
	path, body := backupCLIExhaustionArtifact(t, f)
	before := backupRows(t, f.store.DB())
	a, err := hashPrivate(t.Context(), filepath.Join(f.dir, path), maxCLIExhaustionArtifactBytes)
	if err != nil {
		t.Fatal("hash", err)
	}
	a.Path = path
	if err := validateCLIExhaustionArtifact(t.Context(), f.dir, a); err != nil {
		t.Fatal("direct validation", err)
	}
	bundle := restoreBundle(t, f)
	if bundle.ArtifactCount != 3 {
		t.Fatal("unreferenced negative capture omitted", bundle.ArtifactCount)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{bundle.Path, destination} {
		copied, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(copied) != string(body) {
			t.Fatal("negative capture bytes changed", err)
		}
		attempt, _, _ := artifactPath(path)
		if _, err := reviewruntime.DecodeCLIExhaustionArtifact(attempt, copied); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) {
		t.Fatal("backup changed source SQL")
	}
	// A declared artifact must not disappear unnoticed.
	if err := os.Remove(filepath.Join(bundle.Path, path)); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err == nil {
		t.Fatal("missing exhaustion artifact accepted")
	}
}

func TestInventoryCLIExhaustionRejectsInvalidPrivateArtifacts(t *testing.T) {
	for _, kind := range []string{"malformed", "digest", "oversize", "symlink", "directory-symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreFixture(t)
			path, body := backupCLIExhaustionArtifact(t, f)
			full := filepath.Join(f.dir, path)
			switch kind {
			case "malformed":
				if err := os.WriteFile(full, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "digest":
				var envelope map[string]any
				if err := json.Unmarshal(body, &envelope); err != nil {
					t.Fatal(err)
				}
				oldHash, ok := envelope["sha256"].(string)
				if !ok {
					t.Fatal("missing envelope digest")
				}
				changed := strings.Replace(string(body), oldHash, strings.Repeat("0", 64), 1)
				if err := os.WriteFile(full, []byte(changed), 0600); err != nil {
					t.Fatal(err)
				}
			case "oversize":
				if err := os.WriteFile(full, []byte(strings.Repeat("x", int(maxCLIExhaustionArtifactBytes)+1)), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Remove(full); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(f.dir, "bootstrap-admin.token"), full); err != nil {
					t.Fatal(err)
				}
			case "directory-symlink":
				dir := filepath.Dir(full)
				if err := os.Rename(dir, dir+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir+"-original", dir); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestInventoryCLIExhaustionRestoredPreparingAttemptReplaysWithoutDriver(t *testing.T) {
	f := newRestoreFixture(t)
	engine, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "replay-cap", Provider: "coderabbit", Account: "replay-account", Channels: []string{"cli"}, Fingerprint: strings.Repeat("e", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/", nil)
	request.SetPathValue("project_id", f.project)
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("X-FC-Instance", f.store.InstanceID())
	request.Header.Set("X-FC-Worker", f.worker)
	scope, err := f.store.AdminScope(request)
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	if _, err := engine.Configure(t.Context(), scope, "replay-config", reviewexec.Configuration{ExpectedRevision: &revision, CapabilityID: "replay-cap", Mode: "independent", Queue: []int64{2}, Channels: []string{"cli"}}); err != nil {
		t.Fatal("configure", err)
	}
	if _, err := engine.ConfigurePolicy(t.Context(), scope, "replay-policy", reviewexec.PolicyConfiguration{ExpectedRevision: &revision, RequiredChannels: []string{"cli"}, PausedChannels: []string{}}); err != nil {
		t.Fatal("policy", err)
	}
	raw, err := engine.Enqueue(t.Context(), scope, "pre-sql-exhaustion", reviewexec.Request{ExpectedConfigurationRevision: 2, PullNumber: 2, Channel: "cli", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal("enqueue", err)
	}
	var receipt reviewexec.Receipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	attempt, err := engine.StartAttempt(t.Context(), f.project, receipt.ID)
	if err != nil {
		t.Fatal("prepare", err)
	}
	execution, err := engine.ExecutionContext(t.Context(), f.project, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	anchor := reviewexec.Anchor{RepositoryID: 991, Repository: "synthetic/restore", PullNumber: 2, BaseRef: "main", CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ParentSHA: strings.Repeat("b", 40), MergeBaseSHA: strings.Repeat("b", 40), PatchSHA256: strings.Repeat("c", 64), ObservedAt: at}
	record := reviewexec.CLIExhaustionRecovery{Operation: execution.Operation, Attempt: attempt, Observation: reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: at, Remaining: 0, Limit: 5, FullCapacityInMS: 12000, RollingWindowMS: 3600000, ChangedFiles: 2}}
	source, err := reviewruntime.NewCLIExhaustionStore(filepath.Join(f.dir, "cli-exhaustion-captures"), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM review_cli_preflight WHERE attempt_id=?", attempt.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("pre-SQL fixture not pending", count, err)
	}
	bundle := restoreBundle(t, f)
	destination := filepath.Join(t.TempDir(), "restored")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil {
		t.Fatal(err)
	}
	// Activate coordination with an explicit synthetic predecessor fence. This
	// does not supply a provider, executable, credential or workspace manager.
	tokenFile := filepath.Join(t.TempDir(), "activation.token")
	if err := os.WriteFile(tokenFile, []byte("synthetic-replay-activation-token-1234567890"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Activate(t.Context(), destination, ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	store := activationOpen(t, destination)
	if err := store.DB().QueryRow("SELECT count(*) FROM review_cli_preflight WHERE attempt_id=?", attempt.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("restore unexpectedly performed SQL replay", count, err)
	}
	var pendingState string
	if err := store.DB().QueryRow("SELECT state FROM review_execution_attempts WHERE id=?", attempt.ID).Scan(&pendingState); err != nil || pendingState != "preparing" {
		t.Fatal("restore changed original preparing attempt", pendingState, err)
	}
	if err := StartupGuard(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	recovery, err := reviewruntime.NewCLIExhaustionStore(filepath.Join(destination, "cli-exhaustion-captures"), destination)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := reviewexec.New(store, nil, reviewexec.WithCLIExhaustionRecovery(recovery))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done, err := restarted.Start(ctx, nil)
	if err != nil {
		cancel()
		t.Fatal("startup replay", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var state, currentAttempt, baseline, attemptState, body, deadline string
	if err := store.DB().QueryRow("SELECT o.state,o.attempt_id,w.baseline_attempt_id,w.retry_not_before,a.state,p.body_json FROM review_operations o JOIN review_operation_waits w ON w.operation_id=o.id JOIN review_execution_attempts a ON a.id=w.baseline_attempt_id JOIN review_cli_preflight p ON p.attempt_id=a.id WHERE o.id=?", receipt.ID).Scan(&state, &currentAttempt, &baseline, &deadline, &attemptState, &body); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || currentAttempt != "" || baseline != attempt.ID || attemptState != "held" || deadline == "" || !strings.Contains(body, record.Observation.ObservedAt) {
		t.Fatal("restored startup lost original cooldown", state, currentAttempt, baseline, attemptState, deadline)
	}
	for _, query := range []string{"SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?", "SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?", "SELECT count(*) FROM review_round_completions WHERE operation_id=?"} {
		id := attempt.ID
		if strings.Contains(query, "operation_id") {
			id = receipt.ID
		}
		if err := store.DB().QueryRow(query, id).Scan(&count); err != nil || count != 0 {
			t.Fatal("replay created capacity or credit", query, count, err)
		}
	}
	before := backupRows(t, store.DB())
	if err := restarted.ReplayCLIExhaustion(t.Context(), record); err != nil {
		t.Fatal("exact repeated replay", err)
	}
	if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
		t.Fatal("repeated replay changed rows/events")
	}
	path := filepath.Join("cli-exhaustion-captures", attempt.ID+".json")
	original, err := os.ReadFile(filepath.Join(f.dir, path))
	if err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(filepath.Join(destination, path))
	if err != nil || string(original) != string(copied) {
		t.Fatal("replay changed retained artifact", err)
	}
}

func TestWorkerRetirementBackupRefusesObsoleteUniqueV6NameIndex(t *testing.T) {
	_, _, bundle := retirementBackup(t)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	mutateBundleSQL(t, bundle.Path, "CREATE UNIQUE INDEX obsolete_worker_names ON workers(project_id,name)")
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
}

func TestInventoryCurrentInboxMapAndResealedSchema(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	if err := projectmap.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical current Inbox/Map bundle rejected", err)
	}
	for _, mutation := range []struct{ name, ddl string }{
		{"outbox-trigger", `DROP TRIGGER inbox_outbox_receipt_update`},
		{"inbox-recipient-index", `DROP INDEX inbox_recipient_worker_page`},
		{"inbox-filter-index", `DROP INDEX inbox_recipient_worker_pending_page`},
		{"map-membership-shape", `ALTER TABLE project_map_import_membership ADD COLUMN unrelated TEXT`},
		{"map-source-proof-shape", `ALTER TABLE project_map_import_source_proofs ADD COLUMN unrelated TEXT`},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			candidate := restoreBundle(t, f)
			mutateBundleSQL(t, candidate.Path, mutation.ddl)
			if _, err := Inspect(t.Context(), candidate.Path); err == nil {
				t.Fatal("resealed noncanonical schema accepted")
			}
		})
	}
}

func TestInventoryInbox8PreservesNativeHandlingCutover(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	prefix := "/api/v1/projects/" + f.project + "/messages"
	direct := f.request(t, "POST", prefix, map[string]any{"recipient_worker_id": f.worker, "body": "Direct native acknowledgment"})["id"].(string)
	seen := f.request(t, "POST", prefix, map[string]any{"recipient_worker_id": f.worker, "body": "Seen then acknowledged"})["id"].(string)
	f.request(t, "POST", prefix+"/"+direct+"/ack", struct{}{})
	f.request(t, "POST", prefix+"/"+seen+"/seen", struct{}{})
	f.request(t, "POST", prefix+"/"+seen+"/ack", struct{}{})

	read := func(db *sql.DB) (string, [][][]any) {
		t.Helper()
		var version int
		var rawMarker string
		if err := db.QueryRowContext(ctx, `SELECT (SELECT value FROM metadata WHERE key='schema:inbox'), value FROM metadata WHERE key=?`,
			inbox.NativeWorkerHandlingCutoverKey).Scan(&version, &rawMarker); err != nil || version != inbox.NativeWorkerHandlingSchemaVersion {
			t.Fatal("missing current Inbox schema or cutover", version, err)
		}
		cutover, err := strconv.ParseInt(rawMarker, 10, 64)
		if err != nil || cutover < 0 || rawMarker != strconv.FormatInt(cutover, 10) {
			t.Fatal("ordinary writer retained a noncanonical cutover", err)
		}
		var events [][][]any
		for _, tc := range []struct {
			id   string
			want [][]any
		}{
			{direct, [][]any{{"message.sent", int64(1)}, {"message.acknowledged", int64(2)}}},
			{seen, [][]any{{"message.sent", int64(1)}, {"message.seen", int64(2)}, {"message.acknowledged", int64(3)}}},
		} {
			rows, err := db.QueryContext(ctx, `SELECT event_type,revision,sequence FROM events
 WHERE project_id=? AND resource_id=? AND event_type IN ('message.sent','message.seen','message.acknowledged') ORDER BY sequence`, f.project, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			var got [][]any
			for rows.Next() {
				var kind string
				var revision, sequence int64
				if err := rows.Scan(&kind, &revision, &sequence); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				got = append(got, []any{kind, revision, sequence})
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatal("retained native transition count changed", got)
			}
			for i, row := range got {
				if !reflect.DeepEqual(row[:2], tc.want[i]) || row[2].(int64) <= cutover {
					t.Fatal("ordinary native event was not retained above cutover", got, cutover)
				}
			}
			events = append(events, got)
		}
		return rawMarker, events
	}
	original, events := read(f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("ordinary Inbox8 bundle refused", err)
	}
	target := filepath.Join(t.TempDir(), "inactive")
	result, err := Restore(ctx, bundle.Path, target)
	if err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	db, err := openSnapshot(ctx, filepath.Join(target, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if marker, retained := read(db); marker != original || !reflect.DeepEqual(retained, events) {
		t.Fatal("inactive restore changed the original cutover or scoped event evidence")
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore rewrote the Inbox8 bundle")
	}
}

func TestInventoryCanonicalInboxOneRemainsReadableWithoutOutbox(t *testing.T) {
	ctx := t.Context()
	source := filepath.Join(t.TempDir(), "inbox-one")
	store, err := core.Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureSchema(ctx, "inbox", inbox.SchemaSQL(1)); err != nil {
		t.Fatal(err)
	}
	bundle, err := Create(ctx, store, source, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("canonical Inbox 1 creation", err)
	}
	checkBundleVersion := func() {
		t.Helper()
		db, err := openSnapshot(ctx, filepath.Join(bundle.Path, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var version string
		if err := db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema:inbox'").Scan(&version); err != nil || version != "1" {
			t.Fatalf("backup copy is not Inbox 1: %q, %v", version, err)
		}
	}
	checkBundleVersion()
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical Inbox 1 inspection", err)
	}
	checkBundleVersion()
	var version string
	if err := store.DB().QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema:inbox'").Scan(&version); err != nil || version != "1" {
		t.Fatalf("inspection migrated original Inbox 1: %q, %v", version, err)
	}
}

func TestWorkerRetirementBackupAllowsRetiredNameReuseButRejectsTwoActiveWorkers(t *testing.T) {
	_, retired, bundle := retirementBackup(t)
	mutateBundleSQL(t, bundle.Path, `INSERT INTO workers(project_id,id,name)
		SELECT project_id,'worker-name-reused',name FROM workers WHERE id='`+retired+`'`)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("same name with one retired identity refused", err)
	}
	accepted := filepath.Join(t.TempDir(), "accepted-inactive")
	if _, err := Restore(t.Context(), bundle.Path, accepted); err != nil {
		t.Fatal("retired name reuse did not restore", err)
	}
	mutateBundleSQL(t, bundle.Path, `DELETE FROM worker_retirements WHERE worker_id='`+retired+`'`)
	_, err := Inspect(t.Context(), bundle.Path)
	backupCode(t, err, "backup_invalid")
	refused := filepath.Join(t.TempDir(), "refused-inactive")
	_, err = Restore(t.Context(), bundle.Path, refused)
	backupCode(t, err, "backup_invalid")
}

func TestInventoryRejectsProjectHandleAndConnectorConflicts(t *testing.T) {
	ctx := t.Context()
	// The disabled publication still reserves its slug. Mint it through the
	// normal local fixture path so the stored publication itself is canonical.
	f, _ := publicSiteRestoreFixture(t, false)
	const credential = "inventory-fixture-connector"
	project := func(i int) string { return fmt.Sprintf("inventory-fixture-project-%02d", i) }
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,0,0)`,
			credential, "inventory-fixture-principal", strings.Repeat("6", 64)); err != nil {
			return err
		}
		for i := 0; i <= core.MaxConnectorProjects; i++ {
			id := project(i)
			handle := id // A handle matching its own project ID is legal.
			if i == 1 {
				// Leave this ID available for the cross-project collision case.
				handle = "inventory-fixture-assigned-handle"
			}
			for _, row := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, []any{id, id, 8000 + i, "synthetic/" + id}},
				{`INSERT INTO project_handles(project_id,handle) VALUES(?,?)`, []any{id, handle}},
				{`INSERT INTO workers(project_id,id,name) VALUES(?,'inventory-worker','Inventory worker')`, []any{id}},
				{`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES(?,?,1,0)`, []any{credential, id}},
			} {
				if _, err := tx.ExecContext(ctx, row.sql, row.args...); err != nil {
					t.Errorf("canonical control row for project %d: %v", i, err)
					return err
				}
			}
			if i < core.MaxConnectorProjects {
				if err := core.BindConnectorCredential(ctx, tx, credential, id, "inventory-worker"); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// For the overflow case, reconstruct only the disposable backup table and
	// reinstall every canonical trigger. The final image's physical schema
	// must match the control; its only difference is one extra retained row.
	canonicalConnector := core.ConnectorCredentialSchemaSQL()
	overflow := `ALTER TABLE connector_credentials RENAME TO fixture_connector_bindings;` + canonicalConnector[0] + `;
 INSERT INTO connector_credentials SELECT * FROM fixture_connector_bindings;
 INSERT INTO connector_credentials VALUES(?,?,'inventory-worker');
 DROP TABLE fixture_connector_bindings;` + strings.Join(canonicalConnector[1:], ";")
	mutations := []struct {
		name string
		sql  string
		args []any
	}{
		{"another project ID", `UPDATE project_handles SET handle=? WHERE project_id=?`,
			[]any{project(1), project(0)}},
		{"another project publication slug", `UPDATE project_handles SET handle=? WHERE project_id=?`,
			[]any{"restore-showcase", project(0)}},
		{"admin connector credential", `UPDATE credentials SET is_admin=1 WHERE id=?`,
			[]any{credential}},
		{"connector exceeds project cap", overflow, []any{credential, project(core.MaxConnectorProjects)}},
	}
	dbName := func(path string) string { return filepath.Join(path, "firecontroller.sqlite") }
	const connectorObjects = `SELECT type,name,sql FROM sqlite_schema
 WHERE tbl_name='connector_credentials' AND sql IS NOT NULL ORDER BY type,name`
	control := restoreBundle(t, f)
	controlDB, err := openSnapshot(ctx, dbName(control.Path))
	if err != nil {
		t.Fatal(err)
	}
	wantSchema := restoreRows(t, controlDB, connectorObjects)
	var count int
	if err := controlDB.QueryRowContext(ctx, `SELECT count(*) FROM connector_credentials WHERE credential_id=?`, credential).Scan(&count); err != nil || count != core.MaxConnectorProjects {
		controlDB.Close()
		t.Fatalf("positive control must contain exactly the supported binding cap, got %d: %v", count, err)
	}
	if err := controlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(ctx, control.Path); err != nil {
		t.Fatal("accepted core/publication image rejected at the binding cap", err)
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, tc.sql, tc.args...)
			db, err := openSnapshot(t.Context(), dbName(bundle.Path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := restoreRows(t, db, connectorObjects); !reflect.DeepEqual(got, wantSchema) {
				t.Fatal("fixture changed the connector schema or its triggers")
			}
			wantBindings, wantAdmin := core.MaxConnectorProjects, 0
			switch tc.name {
			case "admin connector credential":
				wantAdmin = 1
			case "connector exceeds project cap":
				wantBindings++
			}
			var bindings, admin int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*),max(c.is_admin) FROM connector_credentials b
 JOIN credentials c ON c.id=b.credential_id WHERE b.credential_id=?`, credential).Scan(&bindings, &admin); err != nil ||
				bindings != wantBindings || admin != wantAdmin {
				t.Fatal("fixture did not isolate the expected connector facts", bindings, admin, err)
			}
			foreign, err := db.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
			if err != nil {
				t.Fatal(err)
			}
			hasForeignError := foreign.Next()
			foreignErr := foreign.Err()
			if err := foreign.Close(); err != nil || foreignErr != nil || hasForeignError {
				t.Fatal("fixture must preserve foreign keys", err, foreignErr)
			}
			_, err = validateSchema(t.Context(), db, false)
			backupCode(t, err, "backup_invalid")
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestInventoryAndStartupAcceptAnOwnersHandleAsItsPublicationSlug(t *testing.T) {
	ctx := t.Context()
	f, _ := publicSiteRestoreFixture(t, false)
	handle, err := f.store.ProjectHandle(ctx, f.project)
	if err != nil {
		t.Fatal(err)
	}
	publicSiteApply(t, f, publicsite.Manifest{
		Slug: handle, Presentation: presentationmodel.Config{Name: "Synthetic same-owner address"},
		Description: "Valid publication retaining its project's own handle.",
	}, 1, false)
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("inventory refused a canonical same-owner publication address", err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(ctx, f.dir)
	if err != nil {
		t.Fatal("startup refused the same canonical address", err)
	}
	defer reopened.Close()
	if id, err := reopened.ResolveProjectID(ctx, handle); err != nil || id != f.project {
		t.Fatal("same-owner handle no longer resolves to the retained project", err)
	}
}

func TestInventoryStartupTableChecksAgreeForProjectAdministration(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Produce each bundle from an ordinary installation before applying
	// one isolated variation to its disposable retained database.
	for _, tc := range []struct {
		name, change string
		args         []any
		valid        bool
	}{
		{name: "canonical", valid: true},
		{name: "unstamped opaque text ID", change: `DROP TABLE project_handles;
			DELETE FROM metadata WHERE key='schema:project_handles';
			INSERT INTO projects VALUES(?,'Legacy',1,'owner/legacy')`, args: []any{"retained/project name"}, valid: true},
		{name: "unstamped non-text ID", change: `DROP TABLE project_handles;
			DELETE FROM metadata WHERE key='schema:project_handles';
			INSERT INTO projects VALUES(?,'Legacy',1,'owner/legacy')`, args: []any{[]byte("retained/project name")}},
		{name: "handle table SQL with trailing space", change: `PRAGMA writable_schema=ON;
			UPDATE sqlite_schema SET sql=sql || ' ' WHERE name='project_handles';
			PRAGMA writable_schema=OFF`},
		{name: "extra handle index", change: `CREATE INDEX unexpected_handle_index ON project_handles(handle)`},
		{name: "extra retirement index", change: `CREATE INDEX unexpected_retirement_index ON worker_retirements(project_id)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, err := Create(ctx, store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.change != "" {
				mutateBundleSQL(t, bundle.Path, tc.change, tc.args...)
			}
			_, err = Inspect(ctx, bundle.Path)
			dest := filepath.Join(t.TempDir(), "inactive")
			if tc.valid {
				if err != nil {
					t.Fatal("supported backup refused", err)
				}
				if _, err := Restore(ctx, bundle.Path, dest); err != nil {
					t.Fatal("supported backup did not restore", err)
				}
				return
			}
			backupCode(t, err, "backup_invalid")
			_, err = Restore(ctx, bundle.Path, dest)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestProjectMapBackupApprovalRevisionIndexCompatibility(t *testing.T) {
	t.Run("pre-index v9", func(t *testing.T) {
		f, _, _ := mapRestoreFixture(t)
		bundle := restoreBundle(t, f)
		mutateBundleSQL(t, bundle.Path, `DROP INDEX project_map_approval_source_revision`)
		before := restoreTree(t, bundle.Path)
		if _, err := Inspect(t.Context(), bundle.Path); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
			t.Fatal("inspection rewrote the predecessor snapshot")
		}
		if _, err := Restore(t.Context(), bundle.Path, filepath.Join(t.TempDir(), "restored")); err != nil {
			t.Fatal(err)
		}
	})
	for _, ddl := range []string{
		`CREATE INDEX project_map_approval_source_revision ON project_map_import_approval_history(project_id,source_revision)`,
		`CREATE INDEX project_map_approval_source_revision ON project_map_import_approvals(project_id,source_key,source_revision)`,
	} {
		t.Run(ddl, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, `DROP INDEX project_map_approval_source_revision; `+ddl)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestProjectMapBackupApprovalEntryRevisionIndexCompatibility(t *testing.T) {
	ctx := t.Context()
	ddl := projectmap.ImportApprovalEntryRevisionIndexSchemaSQL()
	const drop = `DROP INDEX project_map_approval_entry_revision; `
	checkCopy := func(t *testing.T, path, wantVersion string, wantIndex bool) {
		t.Helper()
		db, err := openSnapshot(t.Context(), filepath.Join(path, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var version string
		var hasIndex bool
		if err := db.QueryRowContext(t.Context(), `SELECT value,
			EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_map_approval_entry_revision')
			FROM metadata WHERE key='schema:project_map'`).Scan(&version, &hasIndex); err != nil || version != wantVersion || hasIndex != wantIndex {
			t.Fatalf("copy schema=%q has entry-revision index=%v, want %q/%v: %v", version, hasIndex, wantVersion, wantIndex, err)
		}
	}

	for _, scenario := range []struct {
		name, edit, version string
		wantIndex           bool
	}{
		{"current v10", "", "10", true},
		{"pre-index v9", drop + "DROP TABLE project_map_import_first_captures; UPDATE metadata SET value='9' WHERE key='schema:project_map';", "9", false},
		{"v9 equivalent formatting", drop + "DROP TABLE project_map_import_first_captures; UPDATE metadata SET value='9' WHERE key='schema:project_map';" + strings.Replace(ddl, " ON ", "  \t ON   ", 1), "9", true},
		{"canonical v8", drop + `DROP INDEX project_map_latest_approval_source_revision;
			DROP INDEX project_map_approval_source_revision;
			DROP TABLE project_map_import_first_captures;
			DROP TABLE project_map_import_source_proofs;
			UPDATE metadata SET value='8' WHERE key='schema:project_map'`, "8", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			bundle := restoreBundle(t, f)
			if scenario.edit != "" {
				mutateBundleSQL(t, bundle.Path, scenario.edit)
			}
			before := restoreTree(t, bundle.Path)
			if _, err := Inspect(ctx, bundle.Path); err != nil {
				t.Fatal("compatible approval layout refused", err)
			}
			dest := filepath.Join(t.TempDir(), "restored")
			if _, err := Restore(ctx, bundle.Path, dest); err != nil {
				t.Fatal("compatible approval layout did not restore", err)
			}
			checkCopy(t, dest, scenario.version, scenario.wantIndex)
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
				t.Fatal("inspection or restore rewrote the bundle")
			}
			if scenario.version == "8" {
				// An index on an unrelated table still reserves the name, even
				// when its owner would not be inspected as Project Map storage.
				for _, name := range []string{
					"PROJECT_MAP_APPROVAL_ENTRY_REVISION",
					"PROJECT_MAP_LATEST_APPROVAL_SOURCE_REVISION",
					"PROJECT_MAP_APPROVAL_SOURCE_REVISION",
				} {
					mutateBundleSQL(t, bundle.Path, `CREATE INDEX `+name+` ON metadata(key)`)
					_, err := Inspect(ctx, bundle.Path)
					backupCode(t, err, "backup_invalid")
					mutateBundleSQL(t, bundle.Path, `DROP INDEX `+name)
				}
			}
		})
	}

	for _, mutation := range []struct{ name, ddl string }{
		{"column order", strings.Replace(ddl, "entry_revision,source_revision", "source_revision,entry_revision", 1)},
		{"wrong owner", `CREATE INDEX project_map_approval_entry_revision ON metadata(key)`},
		{"partial predicate", ddl + ` WHERE entry_revision > 1`},
		{"collation", strings.Replace(ddl, "item_key,", "item_key COLLATE NOCASE,", 1)},
		{"noncanonical name", strings.Replace(ddl, "project_map_approval_entry_revision", "PROJECT_MAP_APPROVAL_ENTRY_REVISION", 1)},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			f, _, _ := mapRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, drop+mutation.ddl)
			_, err := Inspect(ctx, bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestProjectMapBackupRetainsCanonicalLatestApprovalIndex(t *testing.T) {
	ctx := t.Context()
	f, _, _ := mapRestoreFixture(t)
	noWrites := func(db *sql.DB) {
		t.Helper()
		var version int
		var ddl string
		err := db.QueryRowContext(ctx, `SELECT (SELECT CAST(value AS INTEGER) FROM metadata WHERE key='schema:project_map'),sql
 FROM sqlite_schema WHERE name='project_map_latest_approval_source_revision' AND type='index' AND tbl_name='project_map_import_approvals'`).Scan(&version, &ddl)
		if err != nil || version != 10 || !projectmap.SchemaDefinitionsMatch(ddl, projectmap.ImportLatestApprovalSourceRevisionIndexSchemaSQL()) {
			t.Fatalf("canonical latest-approval index not retained at v10: %d, %v", version, err)
		}
	}
	noWrites(f.store.DB())
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(ctx, bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noWrites(db)
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore rewrote the v10 bundle")
	}
}

func TestProjectMapBackupMatchesStartupDDLCompatibility(t *testing.T) {
	ctx := t.Context()
	f, _, _ := mapRestoreFixture(t)
	proof := strings.Replace(projectmap.ImportSourceProofSchemaSQL(), "project_id TEXT", "project_id   \t TEXT", 1)
	index := strings.Replace(projectmap.ImportApprovalRevisionIndexSchemaSQL(), " ON ", "  \t ON   ", 1)
	rebuildProof := func(ddl string) string {
		return `CREATE TEMP TABLE retained_map_proofs AS SELECT * FROM project_map_import_source_proofs;
			DROP TABLE project_map_import_source_proofs; ` + ddl + `
			INSERT INTO project_map_import_source_proofs SELECT * FROM retained_map_proofs;
			DROP TABLE retained_map_proofs;`
	}
	if _, err := f.store.DB().ExecContext(ctx, rebuildProof(proof)+
		` DROP INDEX project_map_approval_source_revision; `+index); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal("whitespace-only definitions refused at startup", err)
	}
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("backup refused definitions accepted at startup", err)
	}
	if _, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "restored")); err != nil {
		t.Fatal("compatible v9 backup did not restore", err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore rewrote an immutable bundle")
	}

	changed := strings.Replace(proof, "CHECK(revision>=1)", "CHECK(revision>=0)", 1)
	if _, err := f.store.DB().ExecContext(ctx, rebuildProof(changed)); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(ctx, f.store); err == nil {
		t.Fatal("startup accepted a changed source proof constraint")
	}
	mutateBundleSQL(t, bundle.Path, rebuildProof(changed))
	_, err := Inspect(ctx, bundle.Path)
	backupCode(t, err, "backup_invalid")
}

func TestActiveWorkerDisplayBackupValidatesExactProjection(t *testing.T) {
	ctx := t.Context()
	f := newRestoreFixture(t)
	retired := core.NewID("worker")
	if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,?,?)`, f.project, retired, "Retired worker"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,?)`,
		f.project, retired, "2026-11-01T00:00:00Z", f.principal); err != nil {
		t.Fatal(err)
	}
	if err := presentation.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical active worker projection refused", err)
	}
	if after := restoreTree(t, bundle.Path); !reflect.DeepEqual(before, after) {
		t.Fatal("inspection changed the canonical bundle")
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(ctx, bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var total, matching int
	if err := db.QueryRowContext(ctx, `SELECT count(*),sum(project_id=? AND id=? AND name='Fixture worker') FROM active_worker_display`,
		f.project, f.worker).Scan(&total, &matching); err != nil || total != 1 || matching != 1 {
		t.Fatalf("restore changed the active projection: total=%d matching=%d err=%v", total, matching, err)
	}

	for _, tc := range []struct{ name, sql string }{
		{"missing-row", `DELETE FROM active_worker_display`},
		{"stale-display-name", `UPDATE active_worker_display SET name='fixture worker'`},
		{"retired-row", `INSERT INTO active_worker_display SELECT project_id,id,name FROM workers WHERE name='Retired worker'`},
		{"unknown-row", `INSERT INTO active_worker_display SELECT project_id,'nonexistent-worker','Missing' FROM workers LIMIT 1`},
		{"missing-index", `DROP INDEX active_worker_display_order`},
		{"changed-index", `DROP INDEX active_worker_display_order; CREATE INDEX active_worker_display_order ON active_worker_display(project_id,name,id)`},
		{"missing-retire-trigger", `DROP TRIGGER active_worker_display_retire`},
		{"changed-retire-trigger", `DROP TRIGGER active_worker_display_retire; CREATE TRIGGER active_worker_display_retire AFTER INSERT ON worker_retirements BEGIN SELECT 1; END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := restoreBundle(t, f)
			mutateBundleSQL(t, candidate.Path, tc.sql)
			_, err := Inspect(t.Context(), candidate.Path)
			backupCode(t, err, "backup_invalid")
			refused := filepath.Join(t.TempDir(), "must-not-exist")
			_, err = Restore(t.Context(), candidate.Path, refused)
			backupCode(t, err, "backup_invalid")
			if _, err := os.Stat(refused); !os.IsNotExist(err) {
				t.Fatal("a refused restore created the destination", err)
			}
		})
	}
}

func TestActiveWorkerDisplayBackupPreservesPredecessorPresentation(t *testing.T) {
	ctx := t.Context()
	f := newRestoreFixture(t)
	if err := presentation.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	// Reconstruct the exact v2 predecessor in a private working fixture.
	if _, err := f.store.DB().ExecContext(ctx, `DROP TRIGGER active_worker_display_create;
		DROP TRIGGER active_worker_display_rename; DROP TRIGGER active_worker_display_retire;
		DROP TRIGGER active_worker_display_unretire; DROP TABLE active_worker_display;
		UPDATE metadata SET value='2' WHERE key='schema:project_presentation'`); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	before := restoreTree(t, bundle.Path)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical Presentation 2 refused", err)
	}
	if after := restoreTree(t, bundle.Path); !reflect.DeepEqual(before, after) {
		t.Fatal("inspection migrated a Presentation 2 bundle")
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(ctx, bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version string
	var hasProjection bool
	if err := db.QueryRowContext(ctx, `SELECT (SELECT value FROM metadata WHERE key='schema:project_presentation'),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='active_worker_display')`).Scan(&version, &hasProjection); err != nil || version != "2" || hasProjection {
		t.Fatalf("restore rewrote predecessor schema: version=%q hasProjection=%t err=%v", version, hasProjection, err)
	}
}
