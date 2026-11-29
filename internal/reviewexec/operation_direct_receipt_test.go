package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestDirectOperationAdmissionUsesAtomicEnqueueReceipt(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := schedulingFixture(t)
			scope := selectionScope(t, f, attemptProject, f.writer, "write")
			request := Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: channel, HeadSHA: strings.Repeat("a", 40)}
			reply, err := f.e.Enqueue(t.Context(), scope, core.NewID("request"), request)
			if err != nil {
				t.Fatal(err)
			}
			var receipt Receipt
			if err := json.Unmarshal(reply, &receipt); err != nil {
				t.Fatal(err)
			}
			if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				o, err := readOperationIdentity(ctx, tx, attemptProject, receipt.ID)
				if err != nil {
					return err
				}
				if err := f.e.requireAutomaticOperation(ctx, tx, o); err != nil {
					return err
				}
				config, _, err := readConfiguration(ctx, tx, attemptProject)
				if err != nil {
					return err
				}
				prefix, err := f.e.automaticHostedQueuedPrefixChannel(ctx, tx, attemptProject, config, channel)
				if err != nil || prefix != 0 {
					t.Fatalf("direct fence = %v, %v", prefix, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
