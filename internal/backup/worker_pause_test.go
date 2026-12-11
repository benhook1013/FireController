package backup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWorkerPauseBackupRoundTripPreservesCoordination(t *testing.T) {
	f := newRestoreFixture(t)
	base := "/api/v1/projects/" + f.project + "/workers/" + f.worker
	job := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	f.request(t, "PUT", base+"/primary-job", map[string]any{"expected_revision": 0, "job_id": job})
	for revision, state := range []struct {
		paused bool
		reason string
	}{{true, "Private pause <literal> 雪\n\t"}, {true, "Corrected reason"}, {false, ""}, {true, "Retained pause"}} {
		f.request(t, "PUT", base+"/pause", map[string]any{"expected_revision": revision, "paused": state.paused, "reason": state.reason})
	}
	tables := []string{"worker_pause_state", "worker_pause_history", "worker_primary_jobs", "worker_primary_job_history", "jobs", "job_history", "job_checkpoints", "job_updates", "job_checklists", "job_checklist_history", "inbox_messages", "inbox_recipient_state", "review_policy_config", "review_execution_config", "review_operations", "review_attempt_versions", "review_attempt_memberships", "review_current_attempts", "receipts", "events"}
	original := map[string][][]any{}
	for _, table := range tables {
		original[table] = restoreRows(t, f.store.DB(), `SELECT * FROM `+table+` ORDER BY rowid`)
	}
	bundle, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("jobs5 inspect", err)
	}
	destination := filepath.Join(t.TempDir(), "restored")
	result, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil {
		t.Fatal("jobs5 restore", err)
	}
	if result.State != "inactive" || result.InstanceID == f.store.InstanceID() {
		t.Fatal(result)
	}
	for _, table := range tables {
		if !reflect.DeepEqual(original[table], generationRead(t, destination, `SELECT * FROM `+table+` ORDER BY rowid`)) {
			t.Fatal("restore rewrote pause or unrelated coordination", table)
		}
		if !reflect.DeepEqual(original[table], restoreRows(t, f.store.DB(), `SELECT * FROM `+table+` ORDER BY rowid`)) {
			t.Fatal("backup mutated source", table)
		}
	}
	if got := generationRead(t, destination, `SELECT count(*) FROM credentials WHERE revoked=0`)[0][0].(int64); got != 0 {
		t.Fatal("restored credentials revived", got)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("immutable bundle mutated")
	}
}

func TestWorkerPauseBackupRejectsNoncanonicalStateAndHistory(t *testing.T) {
	f := newRestoreFixture(t)
	f.request(t, "PUT", "/api/v1/projects/"+f.project+"/workers/"+f.worker+"/pause", map[string]any{"expected_revision": 0, "paused": true, "reason": "Retained private reason"})
	// Every malformed schema is isolated from the same validated bundle.
	bundle := restoreBundle(t, f)
	canonical := restoreTree(t, bundle.Path)
	current := `project_id TEXT NOT NULL,worker_id TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),paused INTEGER NOT NULL CHECK(paused IN(0,1)),reason TEXT NOT NULL CHECK(paused=1 OR reason=''),PRIMARY KEY(project_id,worker_id)`
	history := `project_id TEXT NOT NULL,worker_id TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),paused INTEGER NOT NULL CHECK(paused IN(0,1)),reason TEXT NOT NULL CHECK(paused=1 OR reason=''),actor_id TEXT NOT NULL,actor_worker_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,worker_id,revision)`
	fk := `,FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)`
	for _, table := range []string{"worker_pause_state", "worker_pause_history"} {
		columns, key := current, `PRIMARY KEY(project_id,worker_id)`
		if table == "worker_pause_history" {
			columns, key = history, `PRIMARY KEY(project_id,worker_id,revision)`
		}
		for _, test := range []struct{ name, columns, foreign string }{
			{"missing-key", strings.Replace(columns, ","+key, "", 1), fk},
			{"wrong-boolean-type", strings.Replace(columns, "paused INTEGER", "paused REAL", 1), fk},
			{"wrong-foreign-action", columns, fk + " ON DELETE CASCADE"},
		} {
			t.Run(table+"/"+test.name, func(t *testing.T) {
				var query string
				switch test.name {
				case "extra-column":
					query = `ALTER TABLE ` + table + ` ADD COLUMN extra TEXT`
				case "missing-table":
					query = `DROP TABLE ` + table
				default:
					query = `CREATE TABLE altered_pause (` + test.columns + test.foreign + `);INSERT INTO altered_pause SELECT ` + strings.Join(strings.Fields(tables[table].columns), ",") + ` FROM ` + table + `;DROP TABLE ` + table + `;ALTER TABLE altered_pause RENAME TO ` + table
				}
				path := restoreModifiedBundle(t, bundle, query)
				immutable := restoreTree(t, path)
				_, err := Inspect(t.Context(), path)
				backupCode(t, err, "backup_invalid")
				destination := filepath.Join(t.TempDir(), "refused")
				_, err = Restore(t.Context(), path, destination)
				backupCode(t, err, "backup_invalid")
				if _, err = os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("invalid schema created restore destination", err)
				}
				if !reflect.DeepEqual(immutable, restoreTree(t, path)) {
					t.Fatal("refused schema modified bundle")
				}
			})
		}
	}
	if !reflect.DeepEqual(canonical, restoreTree(t, bundle.Path)) {
		t.Fatal("corruption cases modified canonical bundle")
	}
}
