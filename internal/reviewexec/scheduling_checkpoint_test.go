package reviewexec

import (
	"context"
	"database/sql"
	"testing"
)

func TestSchedulingCheckpointDurableChildBothLanes(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := selectionFixtureWithQueue(t, []int64{2, 4})
			ctx := t.Context()
			scope := selectionScope(t, f, attemptProject, f.writer, "write")
			zero, yes := int64(0), true
			hosted, cli := channel == "hosted", channel == "cli"
			if _, err := f.e.ConfigurePullScheduling(ctx, scope, "checkpoint-pause", 2, PullSchedulingRequest{ExpectedRevision: &zero, Paused: &yes, Reason: "Finishing fixes"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.ConfigureScheduling(ctx, scope, "checkpoint-enable", SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &hosted, AutomaticCLI: &cli}); err != nil {
				t.Fatal(err)
			}
			reader := &refreshTestReader{}
			providers := map[string]TargetReader{"test-capability": reader}
			generated, err := f.e.coordinateAutomaticHosted(ctx, providers)
			if err != nil || !generated {
				t.Fatalf("automatic generation failed: %v %v", generated, err)
			}
			selectionNext(t, f, reader)
			if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var actualChannel, state, operationID, pullBasis string
				var pull int64
				if err := tx.QueryRowContext(ctx, `SELECT s.channel,s.state,s.operation_id,a.pull_number,a.pull_basis_sha256
                FROM review_selections s JOIN review_automatic_selections a ON s.id=a.selection_id WHERE s.project_id=?`, attemptProject).Scan(&actualChannel, &state, &operationID, &pull, &pullBasis); err != nil {
					return err
				}
				if actualChannel != channel || state != "selected" || operationID == "" || pull != 4 || len(pullBasis) != 64 {
					t.Errorf("unexpected retained child: %s %s %s %d", actualChannel, state, operationID, pull)
				}
				return ValidateSchedulingSnapshot(ctx, tx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
