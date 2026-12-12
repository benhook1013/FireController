package backup

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func seedBackupNotes(t *testing.T, f *restoreFixture) string {
	t.Helper()
	base := "/api/v1/projects/" + f.project + "/notes"
	job := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)[0][0].(string)
	id := f.request(t, "POST", base, map[string]any{"worker_id": f.worker, "job_id": job, "phase": "review", "kind": "source", "body": "Private <literal> 雪\n\t source"})["id"].(string)
	f.request(t, "PATCH", base+"/"+id, map[string]any{"expected_revision": 1, "status": "dismissed", "status_reason": "Audited <reason>"})
	f.request(t, "PATCH", base+"/"+id, map[string]any{"expected_revision": 2, "body": strings.Repeat("<", 16<<10)})
	f.request(t, "PATCH", base+"/"+id, map[string]any{"expected_revision": 3, "status": "pending"})
	return id
}

func TestNotesBackupRoundTripPreservesCurrentAndEveryRevision(t *testing.T) {
	f := newRestoreFixture(t)
	seedBackupNotes(t, f)
	tables := []string{"notes", "note_revisions", "jobs", "job_history", "job_checkpoints", "job_updates", "job_checklists", "job_checklist_history", "worker_primary_jobs", "worker_primary_job_history", "worker_pause_state", "worker_pause_history", "inbox_messages", "receipts", "events"}
	original := map[string][][]any{}
	for _, table := range tables {
		original[table] = restoreRows(t, f.store.DB(), `SELECT * FROM `+table)
	}
	bundle, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("jobs6 inspect", err)
	}
	destination := filepath.Join(t.TempDir(), "restored")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil || restored.State != "inactive" || restored.InstanceID == f.store.InstanceID() {
		t.Fatal(restored, err)
	}
	for _, table := range tables {
		if !reflect.DeepEqual(original[table], generationRead(t, destination, `SELECT * FROM `+table)) || !reflect.DeepEqual(original[table], restoreRows(t, f.store.DB(), `SELECT * FROM `+table)) {
			t.Fatal("notes/history/unrelated source changed", table)
		}
	}
	if generationRead(t, destination, `SELECT count(*) FROM credentials WHERE revoked=0`)[0][0].(int64) != 0 || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("restore revived access or edited bundle")
	}
}

func TestNotesBackupAcceptsStructuralTimestampsAfterRollback(t *testing.T) {
	f := newRestoreFixture(t)
	id := seedBackupNotes(t, f)
	earlier := "2000-01-01T00:00:00.100000000Z"
	if _, err := f.store.DB().Exec(`UPDATE notes SET updated_at=? WHERE id=?`, earlier, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE note_revisions SET updated_at=?,recorded_at=? WHERE note_id=? AND revision=4`, earlier, earlier, id); err != nil {
		t.Fatal(err)
	}
	bundle, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("rollback did not invalidate logical history", err)
	}
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "restored")
	if _, err = Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal(err)
	}
	if generationRead(t, destination, `SELECT updated_at FROM notes`)[0][0].(string) != earlier {
		t.Fatal("restore normalized historical time")
	}
}
