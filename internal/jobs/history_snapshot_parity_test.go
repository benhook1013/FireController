package jobs_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestValidateHistorySnapshotChecksExactRetainedProgressPair(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	check := func(wantValid bool) {
		t.Helper()
		tx, err := a.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		err = jobs.ValidateHistorySnapshot(t.Context(), tx)
		if wantValid && err != nil {
			t.Fatalf("valid retained snapshot: %v", err)
		}
		if !wantValid {
			var problem *core.Error
			if !errors.As(err, &problem) || problem.Code != "storage_unavailable" || problem.Message != "Stored job history is unavailable." {
				t.Fatalf("wanted sanitized parity error, got %v", err)
			}
		}
	}
	exec := func(q string) {
		t.Helper()
		if _, err := a.store.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	progressOK(t, a.call("PATCH", base, token, "archive-first", map[string]any{"expected_revision": 1, "progress": map[string]any{"summary": "First update"}}), 200)
	progressOK(t, a.call("PATCH", base, token, "archive-metadata", map[string]any{"expected_revision": 2, "title": "Revised title"}), 200)
	progressOK(t, a.call("PATCH", base, token, "archive-second", map[string]any{"expected_revision": 3, "progress": map[string]any{"summary": "Second update"}}), 200)
	progressOK(t, a.call("PATCH", base, token, "archive-metadata-again", map[string]any{"expected_revision": 4, "title": "Last title"}), 200)
	check(true)
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.created_at','2024-01-01T00:00:00Z') WHERE revision=2`)
	check(false)
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.created_at',(SELECT created_at FROM jobs)) WHERE revision=2`)
	check(true)
	// The latest metadata edit has no matching archive revision but was
	// written after known native progress. It may not omit that field.
	var latestState string
	if err := a.store.DB().QueryRow(`SELECT state_json FROM job_history WHERE revision=5`).Scan(&latestState); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE job_history SET state_json=json_remove(state_json,'$.progress') WHERE revision=5`)
	check(false)
	if _, err := a.store.DB().Exec(`UPDATE job_history SET state_json=? WHERE revision=5`, latestState); err != nil {
		t.Fatal(err)
	}
	check(true)
	exec(`UPDATE job_progress_history SET actor_id='different-actor' WHERE job_revision=2`)
	check(false)
	exec(`UPDATE job_progress_history SET actor_id=(SELECT actor_id FROM job_history WHERE revision=2) WHERE job_revision=2`)
	check(true)
	exec(`UPDATE job_progress_history SET summary='Stale update' WHERE job_revision=2`)
	check(false)
	exec(`DELETE FROM job_history WHERE revision=2`)
	check(true) // the exact proof is now absent; do not substitute revision 3
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.progress.summary','No longer provable') WHERE revision=4`)
	check(false)
	exec(`DELETE FROM job_progress_history WHERE job_revision=4`)
	check(true) // the older snapshot no longer has its exact archived progress
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.progress.summary','No longer provable') WHERE revision=3`)
	check(true) // the metadata-only revision has no independently anchored progress row
}

func TestValidateHistorySnapshotRetainsPreparedMultiProgress(t *testing.T) {
	a := setupAPI(t)
	project := a.createProject("prepared-progress", "example/prepared-progress")
	tx, err := a.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	item := preparedJobSnapshot()
	for i := range item.Checkpoints {
		item.Checkpoints[i].CreatedAt = item.UpdatedAt
		item.Checkpoints[i].ActorID = "imported-history"
	}
	if err := jobs.InsertPreparedJob(t.Context(), tx, project, "prepared-progress-job", item, []string{"archived-one", "archived-two"}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ValidateHistorySnapshot(t.Context(), tx); err != nil {
		t.Fatalf("prepared import legitimately has several progress rows at revision 1: %v", err)
	}
}

func TestValidateHistorySnapshotPreservesMigratedMultiProgress(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	progressOK(t, a.call("PATCH", base, token, "legacy-metadata", map[string]any{"expected_revision": 1, "title": "Legacy edit"}), 200)
	// Reproduce the v7 layout and journal shape. Two legacy checkpoints
	// at the same job revision can even share its actor and timestamp.
	if _, err := a.store.DB().Exec(`
		UPDATE job_history SET state_json=json_remove(state_json,'$.progress');
		DROP TABLE job_progress;
		DROP TABLE job_progress_history;
		DROP TABLE job_blockers;
		DROP INDEX jobs_project_worker_status_order;
		DELETE FROM metadata WHERE key='schema:job_progress_retention';
		UPDATE metadata SET value='7' WHERE key='schema:jobs';
		INSERT INTO job_checkpoints
			(id,project_id,job_id,job_revision,actor_id,worker_id,done,next,blocker,evidence_json,created_at)
			SELECT ids.id,h.project_id,h.job_id,h.revision,h.actor_id,'',ids.id,'Next step','','[]',h.created_at
				FROM job_history h CROSS JOIN (SELECT 'legacy-one' AS id UNION ALL SELECT 'legacy-two') ids
				WHERE h.revision=2;
	`); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ValidateHistorySnapshot(t.Context(), a.store.DB()); err != nil {
		t.Fatalf("v7 snapshot without independent archive: %v", err)
	}
	if err := jobs.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	var overlaps int
	if err := a.store.DB().QueryRow(`SELECT count(*) FROM job_progress_history p
		JOIN job_history h ON h.project_id=p.project_id AND h.job_id=p.job_id AND h.revision=p.job_revision
			AND h.actor_id=p.actor_id AND h.created_at=p.created_at`).Scan(&overlaps); err != nil || overlaps != 2 {
		t.Fatalf("migration did not create both scalar-key overlaps: %d, %v", overlaps, err)
	}
	progressOK(t, a.call("PATCH", base, token, "post-migration-edit", map[string]any{"expected_revision": 2, "title": "Native edit"}), 200)
	if err := jobs.ValidateHistorySnapshot(t.Context(), a.store.DB()); err != nil {
		t.Fatalf("migrated archives are not paired to legacy history: %v", err)
	}
}
