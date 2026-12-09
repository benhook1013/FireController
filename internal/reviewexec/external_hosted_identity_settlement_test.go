package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestExternalHostedSettlementPreservesDistinctSameHeadNativeCustody(t *testing.T) {
	f, native, in, _, target := reconciliationFixture(t, "submitted")
	ctx := t.Context()
	evidence, err := f.e.RecordReviewEvidence(ctx, target.project, native.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.PublishEvidence(ctx, target.project, evidence.ID, cliPublicationPull(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Advance(ctx, target.project, native.ID, native.Revision, "completed", "capture_retained", ""); err != nil {
		t.Fatal(err)
	}
	beforeNative := adjudicationRead(t, f, evidence.ID)
	var nativeBytes string
	if err := f.store.DB().QueryRowContext(ctx, "SELECT body_json FROM review_execution_evidence WHERE id=?", evidence.ID).Scan(&nativeBytes); err != nil {
		t.Fatal(err)
	}
	// The normal observer archive fixture describes a separately issued complete
	// publication with a different UUID and actual review ID on the same head.
	snapshot := externalSnapshot(1, native.Anchor.CandidateSHA)
	review := &snapshot.Reviews[0]
	finished, err := time.Parse(time.RFC3339Nano, in.FinishedAt)
	if err != nil {
		t.Fatal(err)
	}
	review.SubmittedAt = finished
	snapshot.ObservedAt = finished
	runs, err := reviewprovider.DiscoverExternalHosted(snapshot, externalReader(snapshot).TrustedHostedActor())
	if err != nil || len(runs) != 1 || !runs[0].Inventory.Complete {
		t.Fatalf("ordinary observer fixture could not be read: %+v %v", runs, err)
	}
	err = f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		inputs, held, err := f.e.externalHostedInputs(ctx, tx, target, runs, 1)
		if err != nil || held || len(inputs) != 1 {
			t.Fatalf("independent observer result not selected: %d %t %v", len(inputs), held, err)
		}
		unsupported, err := publishExternalHostedInputsBounded(ctx, tx, target, inputs, 1, verifiedExternalHostedIdentities(runs))
		if unsupported || err != nil {
			t.Fatalf("independent observer archive not written: %t %v", unsupported, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	id := reviews.ExternalHostedRunID(target.project, runs[0].SourceID)
	var captured string
	if err := f.store.DB().QueryRowContext(ctx, "SELECT review_ids_json FROM review_external_hosted_identities WHERE project_id=? AND run_id=?", target.project, id).Scan(&captured); err != nil || captured != "[401]" {
		t.Fatalf("observer original review IDs not preserved: %q %v", captured, err)
	}
	withoutCredit := false
	request := ExternalHostedSettlement{CountRound: &withoutCredit, Runs: []ExternalHostedSelectedRun{{RunID: id, Findings: []ExternalHostedDecision{}}}}
	scope := f.scope(t, target.project, f.writer, false)
	result, err := f.e.SettleExternalHosted(ctx, scope, "separate-native-and-external-custody", target.number, request)
	if err != nil || !strings.Contains(string(result), `"round_counted":false`) {
		t.Fatalf("distinct manual publication should settle independently without credit: %s %v", result, err)
	}
	var afterNative string
	if err := f.store.DB().QueryRowContext(ctx, "SELECT body_json FROM review_execution_evidence WHERE id=?", evidence.ID).Scan(&afterNative); err != nil || nativeBytes != afterNative {
		t.Fatalf("settling separate observer result changed native evidence: %v", err)
	}
	after := adjudicationRead(t, f, evidence.ID)
	if beforeNative.Revision != after.Revision || beforeNative.Finalized != after.Finalized {
		t.Fatal("settling separate observer result changed native adjudication")
	}
}
