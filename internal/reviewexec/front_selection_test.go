package reviewexec

import (
	"context"
	"database/sql"
	"testing"
)

// A ready front is not a promise of automatic selection. The read separates
// lanes planning will pick from ones it already consumed or never runs.
func TestFrontsReadySelectionDistinguishesAutomaticRetainedAndManual(t *testing.T) {
	f := frontFixture(t)
	reader := &refreshTestReader{}
	frontClose(t, f, 2, "cli", "front-selection-close-cli-two")
	expected := int64(99)
	r, _ := selectionEnqueue(t, f, "front-selection-cli", "cli", &expected)
	selectionNext(t, f, reader)
	cli := frontChannel(t, frontRead(t, f), "cli")
	if cli.State != "ready" || cli.PullNumber != 4 || cli.Selection != "manual" {
		t.Fatal("automatic-off lane should be ready to request", cli)
	}
	if hosted := frontChannel(t, frontRead(t, f), "hosted"); hosted.State == "ready" && hosted.Selection != "manual" {
		t.Fatal("hosted lane should follow its own automatic setting", hosted)
	}
	schedulingCLIEnable(t, f, 0, true)
	if cli = frontChannel(t, frontRead(t, f), "cli"); cli.State != "ready" || cli.Selection != "automatic" {
		t.Fatal("enabled automatic lane should be up next", cli)
	}
	// An earlier automatic selection on this exact PR state consumes the intent.
	var basis string
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		if basis, err = automaticPullBasisChannel(ctx, tx, attemptProject, 4, "cli"); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO review_automatic_selections(selection_id,project_id,scheduling_revision,basis_sha256,pull_number,pull_basis_sha256,actor_id,worker_id,credential_id) VALUES(?,?,1,?,4,?,'actor','selection-worker','credential')`, r.ID, attemptProject, basis, basis)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cli = frontChannel(t, frontRead(t, f), "cli"); cli.State != "ready" || cli.Selection != "retained" {
		t.Fatal("consumed automatic intent should not read as up next", cli)
	}
}
