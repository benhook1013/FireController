package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPrimaryFocusBackupRoundTripAndStrictSchema(t *testing.T) {
	f := newRestoreFixture(t)
	job := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	path := "/api/v1/projects/" + f.project + "/workers/" + f.worker + "/primary-job"
	for revision, selected := range []string{job, "", job} {
		f.request(t, "PUT", path, map[string]any{"expected_revision": revision, "job_id": selected})
	}
	tables := []string{"worker_primary_jobs", "worker_primary_job_history", "jobs", "job_history", "job_checkpoints", "job_updates", "job_checklists", "job_checklist_history", "receipts", "events"}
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
		t.Fatal("jobs4 inspect", err)
	}
	destination := filepath.Join(t.TempDir(), "restored")
	summary, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil {
		t.Fatal("jobs4 restore", err)
	}
	if summary.InstanceID == f.store.InstanceID() || summary.State != "inactive" {
		t.Fatal(summary)
	}
	for _, table := range tables {
		if !reflect.DeepEqual(original[table], generationRead(t, destination, `SELECT * FROM `+table+` ORDER BY rowid`)) {
			t.Fatal("restore changed focus/standing ledger", table)
		}
		if !reflect.DeepEqual(original[table], restoreRows(t, f.store.DB(), `SELECT * FROM `+table+` ORDER BY rowid`)) {
			t.Fatal("source modified", table)
		}
	}
	if got := generationRead(t, destination, `SELECT count(*) FROM credentials WHERE revoked=0`)[0][0].(int64); got != 0 {
		t.Fatal("restored credentials revived", got)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("Inspect/Restore changed immutable bundle")
	}
	for _, change := range []string{
		`ALTER TABLE worker_primary_jobs ADD COLUMN unexpected TEXT`,
		`DROP TABLE worker_primary_job_history`,
		`CREATE TABLE altered_primary(project_id TEXT NOT NULL,worker_id TEXT NOT NULL,revision INTEGER NOT NULL,job_id TEXT,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id) ON DELETE CASCADE,FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id));INSERT INTO altered_primary SELECT * FROM worker_primary_jobs;DROP TABLE worker_primary_jobs;ALTER TABLE altered_primary RENAME TO worker_primary_jobs`,
	} {
		t.Run(fmt.Sprintf("schema-%d", len(change)), func(t *testing.T) {
			fresh, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, fresh.Path, change)
			before := restoreTree(t, fresh.Path)
			_, err = Inspect(t.Context(), fresh.Path)
			backupCode(t, err, "backup_invalid")
			_, err = Restore(t.Context(), fresh.Path, filepath.Join(t.TempDir(), "refused"))
			backupCode(t, err, "backup_invalid")
			if !reflect.DeepEqual(before, restoreTree(t, fresh.Path)) {
				t.Fatal("invalid inventory mutated")
			}
		})
	}
}

func TestPrimaryFocusBackupRejectsNoncanonicalColumnKeys(t *testing.T) {
	f := newRestoreFixture(t)
	job := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	path := "/api/v1/projects/" + f.project + "/workers/" + f.worker + "/primary-job"
	f.request(t, "PUT", path, map[string]any{"expected_revision": 0, "job_id": job})
	f.request(t, "PUT", path, map[string]any{"expected_revision": 1, "job_id": ""})
	current := `project_id TEXT NOT NULL,worker_id TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),job_id TEXT,PRIMARY KEY(project_id,worker_id)`
	history := `project_id TEXT NOT NULL,worker_id TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),job_id TEXT,actor_id TEXT NOT NULL,actor_worker_id TEXT NOT NULL,reason TEXT NOT NULL CHECK(reason IN ('selected','cleared','job_reassigned')),created_at TEXT NOT NULL,PRIMARY KEY(project_id,worker_id,revision)`
	foreignKeys := `,FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id),FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id)`
	for _, table := range []string{"worker_primary_jobs", "worker_primary_job_history"} {
		columns, key := current, `PRIMARY KEY(project_id,worker_id)`
		if table == "worker_primary_job_history" {
			columns, key = history, `PRIMARY KEY(project_id,worker_id,revision)`
		}
		for _, test := range []struct{ name, columns string }{
			{"missing-primary-key", strings.Replace(columns, ","+key, "", 1)},
			{"wrong-revision-type", strings.Replace(columns, "revision INTEGER", "revision REAL", 1)},
		} {
			t.Run(table+"/"+test.name, func(t *testing.T) {
				bundle, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
				if err != nil {
					t.Fatal(err)
				}
				mutateBundleSQL(t, bundle.Path, `CREATE TABLE altered_focus (`+test.columns+foreignKeys+`);INSERT INTO altered_focus SELECT * FROM `+table+`;DROP TABLE `+table+`;ALTER TABLE altered_focus RENAME TO `+table)
				immutable := restoreTree(t, bundle.Path)
				_, err = Inspect(t.Context(), bundle.Path)
				backupCode(t, err, "backup_invalid")
				destination := filepath.Join(t.TempDir(), "must-not-exist")
				_, err = Restore(t.Context(), bundle.Path, destination)
				backupCode(t, err, "backup_invalid")
				if _, err = os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("invalid schema created restore destination", err)
				}
				if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
					t.Fatal("invalid inventory inspection or restore changed bundle")
				}
			})
		}
	}
}
