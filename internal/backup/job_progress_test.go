package backup

import (
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"path/filepath"
	"reflect"
	"testing"
)

func TestJobProgressBackupRoundTripPreservesIndependentHistory(t *testing.T) {
	f := newRestoreFixture(t)
	jobs := restoreRows(t, f.store.DB(), `SELECT id FROM jobs LIMIT 1`)
	jobID := jobs[0][0].(string)
	base := "/api/v1/projects/" + f.project + "/jobs/" + jobID
	seedRetainedJobUpdate(t, f, jobID, "Independent retained progress <literal> 雪")
	f.request(t, "PATCH", base, map[string]any{"expected_revision": 1, "progress": map[string]any{"summary": "Current progress <literal> 雪", "evidence": []string{"ref-first", "ref-second"}}})
	f.request(t, "PUT", base+"/checklist", map[string]any{"expected_job_revision": 2, "expected_revision": 0, "items": []map[string]any{{"id": "stable-one", "text": "Initial plan", "done": false}, {"id": "stable-two", "text": "Next plan", "done": true}}})
	f.request(t, "PUT", base+"/checklist", map[string]any{"expected_job_revision": 2, "expected_revision": 1, "items": []map[string]any{{"id": "stable-two", "text": "Next plan", "done": false}}})
	blocker := f.request(t, "POST", "/api/v1/projects/"+f.project+"/jobs", map[string]any{"title": "Retained prerequisite", "status": "active"})["id"].(string)
	f.request(t, "PATCH", base, map[string]any{"expected_revision": 2, "blocked_by": []string{blocker}})
	if edges := restoreRows(t, f.store.DB(), `SELECT project_id,job_id,blocker_job_id FROM job_blockers`); !reflect.DeepEqual(edges, [][]any{{f.project, jobID, blocker}}) {
		t.Fatal("round trip requires the exact persisted dependency", edges)
	}
	for _, table := range []string{"job_progress", "job_progress_history"} {
		var summary, evidence string
		err := f.store.DB().QueryRow(`SELECT summary,evidence_json FROM `+table+` WHERE project_id=? AND job_id=?`, f.project, jobID).Scan(&summary, &evidence)
		if err != nil || summary != "Current progress <literal> 雪" || evidence != `["ref-first","ref-second"]` {
			t.Fatal("expected retained progress missing", table, err)
		}
	}
	tables := []string{"jobs", "job_blockers", "job_history", "job_progress", "job_progress_history", "job_checkpoints", "job_updates", "job_checklists", "job_checklist_history", "events", "receipts"}
	original := map[string][][]any{}
	for _, name := range tables {
		original[name] = restoreRows(t, f.store.DB(), `SELECT * FROM `+name+` ORDER BY rowid`)
	}
	bundle, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("jobs inspection failed", err)
	}
	destination := filepath.Join(t.TempDir(), "restored")
	if _, err = Restore(t.Context(), bundle.Path, destination); err != nil {
		t.Fatal("jobs restore failed", err)
	}
	for _, name := range tables {
		if !reflect.DeepEqual(original[name], generationRead(t, destination, `SELECT * FROM `+name+` ORDER BY rowid`)) {
			t.Fatal("independent progress or receipt history changed", name)
		}
		if !reflect.DeepEqual(original[name], restoreRows(t, f.store.DB(), `SELECT * FROM `+name+` ORDER BY rowid`)) {
			t.Fatal("backup changed source", name)
		}
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection/restore modified immutable bundle")
	}
}

func seedRetainedJobUpdate(t *testing.T, f *restoreFixture, jobID, body string) {
	t.Helper()
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO job_updates(id,project_id,job_id,job_revision,actor_id,worker_id,body,evidence_json,created_at)
 VALUES(?,?,?,1,?,?,?,'["ref-first","ref-second"]',?)`, core.NewID("job_update"), f.project, jobID, f.principal, f.worker, body, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}
