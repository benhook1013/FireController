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

// These fixtures bypass public queue capacity or uniqueness solely to test
// later scheduler boundaries. Give them the direct receipt real Enqueue rows carry.
func seedDirectOperationReceipt(t *testing.T, f *attemptFixture, project, id string) {
	t.Helper()
	var o Operation
	if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		o, err = readOperationIdentity(ctx, tx, project, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fp, err := core.MutationRequestFingerprint(Request{
		ExpectedConfigurationRevision: o.ConfigurationRevision, PullNumber: o.PullNumber,
		Channel: o.Channel, HeadSHA: o.HeadSHA,
	}, o.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	admissionSQL(t, f, `INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json)
	 VALUES(?,?,?,'reviews.request','requests',?,?,?)`, f.store.InstanceID(), o.ActorID, project, core.NewID("fixture-key"), fp, encoded(Receipt{ID: id, State: "queued", Revision: 1}))
}

func TestDirectOperationEnqueueRollsBackOnReceiptStorageFailure(t *testing.T) {
	f := schedulingFixture(t)
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	request := Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "hosted", HeadSHA: strings.Repeat("a", 40)}
	const key = "direct-receipt-storage-failure"
	counts := func() [3]int {
		return [3]int{
			attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE project_id=? AND pull_number=2 AND channel='hosted'`, attemptProject),
			attemptCount(t, f.store, `SELECT count(*) FROM events WHERE project_id=? AND event_type='review.requested'`, attemptProject),
			attemptCount(t, f.store, `SELECT count(*) FROM receipts WHERE project_id=? AND operation='reviews.request' AND key=?`, attemptProject, key),
		}
	}
	before := counts()
	admissionSQL(t, f, `CREATE TRIGGER synthetic_receipt_storage_failure BEFORE INSERT ON receipts
 WHEN NEW.key='direct-receipt-storage-failure' AND NEW.operation='reviews.request'
 AND EXISTS(SELECT 1 FROM review_operations WHERE project_id=NEW.project_id AND pull_number=2 AND channel='hosted' AND state='queued')
 BEGIN SELECT RAISE(ABORT,'synthetic receipt write failure'); END`)
	if _, err := f.e.Enqueue(t.Context(), scope, key, request); err == nil {
		t.Fatal("request committed despite its receipt write failing")
	}
	if got := counts(); got != before {
		t.Fatal("partial enqueue", got, before)
	}
	admissionSQL(t, f, `DROP TRIGGER synthetic_receipt_storage_failure`)
	reply, err := f.e.Enqueue(t.Context(), scope, key, request)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := f.e.Enqueue(t.Context(), scope, key, request)
	if err != nil || string(reply) != string(replay) {
		t.Fatal("receipt retry differed", err)
	}
	after := counts()
	for i, n := range before {
		if after[i] != n+1 {
			t.Fatal("retry did not commit one atomic receipt", before, after)
		}
	}
}
