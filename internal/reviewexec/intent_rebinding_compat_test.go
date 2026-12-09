package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"
)

func freshIntentSource(o Operation) SourceObservation {
	a := attemptAnchor(o.ProjectID, o.PullNumber)
	return SourceObservation{RepositoryID: a.RepositoryID, RepositoryName: a.Repository, PullNumber: o.PullNumber, HeadSHA: strings.Repeat("c", 40), BaseSHA: a.BaseSHA, BaseRef: a.BaseRef, ParentPullNumber: a.ParentPullNumber, ParentSHA: a.BaseSHA, ObservedAt: stamp()}
}
func TestQueuedIntentRebindKeepsHistoryAndOnlyOneSuccessor(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "late-intent", "cli", 2, 1)
	o := cliWaitRead(t, f, receipt.ID)
	source := freshIntentSource(o)
	var wg sync.WaitGroup
	success := make(chan Operation, 2)
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, err := f.e.rebindQueuedIntent(t.Context(), o, source)
			if err == nil {
				success <- next
			} else {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(success)
	close(errs)
	if len(success) != 1 || len(errs) != 1 {
		t.Fatal("replacement must have one winner", len(success), len(errs))
	}
	attemptCode(t, <-errs, "review_conflict")
	next := <-success
	old := cliWaitRead(t, f, o.ID)
	if old.State != "cancelled" || old.HeadSHA != o.HeadSHA || next.State != "queued" || next.HeadSHA != source.HeadSHA || next.ID == o.ID {
		t.Fatal(old, next)
	}
	lineage, err := readIntentLineage(t.Context(), f.store.DB(), attemptProject, next.ID)
	if err != nil || lineage.RootOperationID != o.ID || lineage.IntentCreatedAt != o.CreatedAt || lineage.Depth != 1 {
		t.Fatal(lineage, err)
	}
	if err = ValidateIntentRebindingSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}
func TestQueuedIntentRebindPreservesQuotaFloorAndBudget(t *testing.T) {
	f, a, _, now := cliWaitFixture(t)
	if _, err := f.e.ScheduleCLICooldown(t.Context(), attemptProject, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
	old := cliWaitRead(t, f, a.OperationID)
	source := freshIntentSource(old)
	source.ObservedAt = now.UTC().Format(time.RFC3339Nano)
	next, err := f.e.rebindQueuedIntent(t.Context(), old, source)
	if err != nil {
		t.Fatal(err)
	}
	lineage, err := readIntentLineage(t.Context(), f.store.DB(), attemptProject, next.ID)
	if err != nil || lineage.CLIExhaustions != 1 || lineage.NotBefore != old.Wait.RetryNotBefore {
		t.Fatal(lineage, err)
	}
	if ready, err := intentWaitElapsed(t.Context(), f.store.DB(), next, *now); err != nil || ready {
		t.Fatal("lost original floor", ready, err)
	}
	// Repeating the original pin after the first successful rebind must not
	// alter the queued successor or its retained lineage.
	successor := cliWaitRead(t, f, next.ID)
	_, err = f.e.rebindQueuedIntent(t.Context(), old, source)
	attemptCode(t, err, "review_conflict")
	if got := cliWaitRead(t, f, next.ID); encoded(got) != encoded(successor) {
		t.Fatal("stale rebind changed the queued successor", got)
	}
	after, err := readIntentLineage(t.Context(), f.store.DB(), attemptProject, next.ID)
	if err != nil || after == nil || *after != *lineage {
		t.Fatal("stale rebind changed the retained lineage", after, err)
	}
	*now = cliWaitDue(t, old).Add(time.Second)
	if ready, err := intentWaitElapsed(t.Context(), f.store.DB(), next, *now); err != nil || !ready {
		t.Fatal(ready, err)
	}
	source.HeadSHA = strings.Repeat("d", 40)
	source.ObservedAt = now.UTC().Format(time.RFC3339Nano)
	newer, err := f.e.rebindQueuedIntent(t.Context(), next, source)
	if err != nil {
		t.Fatal(err)
	}
	lineage, err = readIntentLineage(t.Context(), f.store.DB(), attemptProject, newer.ID)
	if err != nil || lineage.CLIExhaustions != 1 || lineage.NotBefore != old.Wait.RetryNotBefore || lineage.Depth != 2 || lineage.RootOperationID != old.ID {
		t.Fatal(lineage, err)
	}
	if roundRead(t, f, 2, "cli").Used != 0 {
		t.Fatal("source changes spent a review round")
	}
}
func TestQueuedIntentRebindRefusesClaimedOperation(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "late-claimed", "cli", 2, 1)
	old := cliWaitRead(t, f, receipt.ID)
	a := f.start(t, attemptProject, receipt)
	if _, err := f.e.rebindQueuedIntent(t.Context(), old, freshIntentSource(old)); err == nil {
		t.Fatal("rebound a claimed attempt")
	}
	current := cliWaitRead(t, f, old.ID)
	if a.ID == "" || current.AttemptID != a.ID || current.State != "preparing" {
		t.Fatalf("refused rebind lost its original claim: %+v", current)
	}
	var reserved bool
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=?)`, a.ID).Scan(&reserved); err != nil || !reserved {
		t.Fatalf("refused rebind lost its reservation: reserved=%t err=%v", reserved, err)
	}
}

func TestQueuedIntentRebindRefusesRetainedAttemptWithQueuedProjection(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "late-retained-attempt", "cli", 2, 1)
	a := f.start(t, attemptProject, receipt)
	// Model a restored queued projection without its current attempt link.
	// The real persisted attempt and reservation must still prevent rebinding.
	admissionSQL(t, f, `UPDATE review_operations SET state='queued', attempt_id='' WHERE id=?`, a.OperationID)
	queued := cliWaitRead(t, f, a.OperationID)
	if queued.State != "queued" || queued.AttemptID != "" {
		t.Fatalf("fixture must reach the retained-work check: %+v", queued)
	}
	_, err := f.e.rebindQueuedIntent(t.Context(), queued, freshIntentSource(queued))
	attemptCode(t, err, "review_operation_started")
}

func TestQueuedIntentRebindMissingLineageCannotBecomeExplicit(t *testing.T) {
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "late-lost-lineage", "cli", 2, 1)
	old := cliWaitRead(t, f, r.ID)
	next, err := f.e.rebindQueuedIntent(t.Context(), old, freshIntentSource(old))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.DB().ExecContext(t.Context(), `DELETE FROM review_intent_rebindings WHERE successor_operation_id=?`, next.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = readIntentLineage(t.Context(), f.store.DB(), attemptProject, next.ID); err == nil {
		t.Fatal("lost lineage accepted as explicit")
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = automaticOperationSelection(t.Context(), tx, next); err == nil {
		t.Fatal("lost automatic provenance accepted")
	}
}

func TestQueuedIntentRebindRejectsLoweredNegativeBudget(t *testing.T) {
	for _, mutation := range []string{`cli_exhaustions=0`, `not_before=''`} {
		t.Run(mutation, func(t *testing.T) {
			f, a, _, now := cliWaitFixture(t)
			if _, err := f.e.ScheduleCLICooldown(t.Context(), attemptProject, a.ID, a.Revision); err != nil {
				t.Fatal(err)
			}
			old := cliWaitRead(t, f, a.OperationID)
			source := freshIntentSource(old)
			source.ObservedAt = now.UTC().Format(time.RFC3339Nano)
			next, err := f.e.rebindQueuedIntent(t.Context(), old, source)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.store.DB().ExecContext(t.Context(), `UPDATE review_intent_rebindings SET `+mutation+` WHERE successor_operation_id=?`, next.ID); err != nil {
				t.Fatal(err)
			}
			if _, err = readIntentLineage(t.Context(), f.store.DB(), attemptProject, next.ID); err == nil {
				t.Fatal("negative budget corruption accepted")
			}
		})
	}
}

func TestPreparingIntentReplacementIsAtomicAndDoesNotCharge(t *testing.T) {
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "late-preparing", "cli", 2, 1)
	old := cliWaitRead(t, f, r.ID)
	a := f.start(t, attemptProject, r)
	source := freshIntentSource(old)
	next, err := f.e.replacePreparingIntent(t.Context(), old, a, source)
	if err != nil {
		t.Fatal(err)
	}
	prior := cliWaitRead(t, f, r.ID)
	if prior.State != "cancelled" || prior.Reason != "source_superseded" || next.State != "queued" {
		t.Fatal(prior, next)
	}
	if roundRead(t, f, 2, "cli").Used != 0 {
		t.Fatal("unused preparation charged a round")
	}
	if got, ok := f.e.recordedIntentReplacement(t.Context(), old, a, source); !ok || got.ID != next.ID {
		t.Fatalf("exact replay did not recover original successor: %+v %v", got, ok)
	}
	changed := source
	changed.HeadSHA = strings.Repeat("d", 40)
	if _, ok := f.e.recordedIntentReplacement(t.Context(), old, a, changed); ok {
		t.Fatal("changed observation accepted as replay")
	}
	if lineage := attemptCount(t, f.store, `SELECT count(*) FROM review_intent_rebindings`); lineage != 1 {
		t.Fatal("replay changed lineage count", lineage)
	}
	if err = ValidateIntentRebindingSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	if err = f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error { return ValidateOperationWaitsSnapshot(ctx, tx) }); err != nil {
		t.Fatal("replacement history failed snapshot validation", err)
	}
	var reservations int
	if err = f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatal(reservations, err)
	}
}

func TestIntentRebindingSnapshotRefusesOrphanSupersession(t *testing.T) {
	f := supervisorFixture(t)
	ctx := t.Context()
	r := f.enqueue(t, attemptProject, "orphan-supersession", "cli", 2, 1)
	old := cliWaitRead(t, f, r.ID)
	if err := ValidateIntentRebindingSnapshot(ctx, f.store.DB()); err != nil {
		t.Fatalf("ordinary intent without lineage rejected: %v", err)
	}
	next, err := f.e.rebindQueuedIntent(ctx, old, freshIntentSource(old))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateIntentRebindingSnapshot(ctx, f.store.DB()); err != nil {
		t.Fatalf("valid lineage rejected: %v", err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `DELETE FROM review_intent_rebindings WHERE successor_operation_id=?`, next.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `UPDATE review_operations SET intent_predecessor_id=NULL WHERE id=?`, next.ID); err != nil {
		t.Fatal(err)
	}
	if err := ValidateIntentRebindingSnapshot(ctx, f.store.DB()); !isWaitUnavailable(err) {
		t.Fatalf("orphan predecessor not refused: %v", err)
	}
}
