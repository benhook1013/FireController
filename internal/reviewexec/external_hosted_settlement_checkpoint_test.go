package reviewexec

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/reviews"
)

func TestExternalSettlementRoundCreditRetainsCanonicalEvidence(t *testing.T) {
	f, schedule, _ := lifecycleFixture(t)
	roundGrant(t, f, 2, "hosted", 0, 2, 3, "manual-results-grant")
	head := strings.Repeat("a", 40)
	lifecycleTick(t, f, schedule, externalReader(externalSnapshot(3, head)))
	var history reviews.RunsResponse
	projectionRead(t, f, "/pulls/2/runs", &history)
	if len(history.Items) != 3 || roundRead(t, f, 2, "hosted").Used != 0 {
		t.Fatal("observation must retain three results without credit", history.Items)
	}
	count := true
	batch := ExternalHostedSettlement{CountRound: &count}
	for _, run := range history.Items {
		batch.Runs = append(batch.Runs, ExternalHostedSelectedRun{RunID: run.ID, Findings: []ExternalHostedDecision{}})
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	got, err := f.e.SettleExternalHosted(t.Context(), scope, "settle-all", 2, batch)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := f.e.SettleExternalHosted(t.Context(), scope, "settle-all", 2, batch)
	if err != nil || !bytes.Equal(got, replay) {
		t.Fatalf("exact replay did not return original receipt: %v", err)
	}
	if _, err := f.e.SettleExternalHosted(t.Context(), scope, "new-key", 2, batch); err == nil {
		t.Fatal("same external results counted twice")
	}
	if current := roundRead(t, f, 2, "hosted"); current.Used != 1 || current.Dry != 1 {
		t.Fatal("three settled results must earn one round", current)
	}
	ctx := t.Context()
	if err := ValidateRoundSnapshot(ctx, f.store.DB()); err != nil {
		t.Fatal(err)
	}
	err = f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM review_round_external_members").Scan(&count); err != nil {
			return err
		}
		if count != 3 {
			t.Errorf("expected three members, got %d", count)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIndependentExternalHostedPublicationsEachEarnOneRound(t *testing.T) {
	f, schedule, _ := lifecycleFixture(t)
	roundGrant(t, f, 2, "hosted", 0, 3, 4, "distinct-publications-grant")
	lifecycleTick(t, f, schedule, externalReader(externalSnapshot(3, strings.Repeat("a", 40))))
	var history reviews.RunsResponse
	projectionRead(t, f, "/pulls/2/runs", &history)
	if len(history.Items) != 3 {
		t.Fatal("expected independent observed results")
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	count := true
	for i, key := range []string{"credit-first-publication", "credit-second-publication"} {
		run := history.Items[i]
		batch := ExternalHostedSettlement{CountRound: &count, Runs: []ExternalHostedSelectedRun{
			{RunID: run.ID, Findings: []ExternalHostedDecision{}},
		}}
		if _, err := f.e.SettleExternalHosted(t.Context(), scope, key, 2, batch); err != nil {
			t.Fatalf("could not settle independent publication %d: %v", i, err)
		}
		if got := roundRead(t, f, 2, "hosted").Used; got != int64(i+1) {
			t.Fatalf("rounds = %d after publication %d", got, i)
		}
	}
}
