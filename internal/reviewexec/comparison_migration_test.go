package reviewexec

import (
	"reflect"
	"testing"
)

func assertCurrentFinalizationIsNoop(t *testing.T, f *attemptFixture, a Attempt, evidenceID, key string, revision int64) {
	t.Helper()
	state := adjudicationRead(t, f, evidenceID)
	if state.Revision != revision || !state.Finalized || state.FrozenCounts == nil {
		t.Fatalf("no-op confirmation requires the current finalized source: %+v", state)
	}
	before := attemptState(t, f, a)
	changes := attemptCount(t, f.store, `SELECT count(*) FROM review_adjudication_changes WHERE evidence_id=?`, evidenceID)
	events := attemptCount(t, f.store, `SELECT count(*) FROM events`)
	publications := attemptCount(t, f.store, `SELECT count(*) FROM review_checkpoint_publications WHERE evidence_id=?`, evidenceID)
	receipts := attemptCount(t, f.store, `SELECT count(*) FROM receipts`)
	var publication string
	if err := f.store.DB().QueryRow(`SELECT coalesce(group_concat(id||state||revision||created_at||body_json,''),'') FROM review_checkpoint_publications WHERE evidence_id=?`, evidenceID).Scan(&publication); err != nil {
		t.Fatal(err)
	}
	checkUnchanged := func(wantReceipts int) {
		t.Helper()
		var currentPublication string
		if err := f.store.DB().QueryRow(`SELECT coalesce(group_concat(id||state||revision||created_at||body_json,''),'') FROM review_checkpoint_publications WHERE evidence_id=?`, evidenceID).Scan(&currentPublication); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(adjudicationRead(t, f, evidenceID), state) || attemptState(t, f, a) != before || attemptCount(t, f.store, `SELECT count(*) FROM review_adjudication_changes WHERE evidence_id=?`, evidenceID) != changes || attemptCount(t, f.store, `SELECT count(*) FROM events`) != events || attemptCount(t, f.store, `SELECT count(*) FROM review_checkpoint_publications WHERE evidence_id=?`, evidenceID) != publications || currentPublication != publication || attemptCount(t, f.store, `SELECT count(*) FROM receipts`) != wantReceipts {
			t.Fatal("finalization confirmation changed domain state, events, or checkpoint delivery")
		}
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	request := FinalizeReviewRequest{ExpectedRevision: adjudicationRevision(revision)}
	body, err := f.e.FinalizeReviewEvidence(t.Context(), scope, key, evidenceID, request)
	first := adjudicationReceipt(t, body, err, evidenceID, "finalized", revision)
	checkUnchanged(receipts + 1)
	replay, err := f.e.FinalizeReviewEvidence(t.Context(), scope, key, evidenceID, request)
	if err != nil || string(replay) != string(first) {
		t.Fatal("finalization confirmation did not retain its keyed receipt", err)
	}
	checkUnchanged(receipts + 1)
	_, err = f.e.FinalizeReviewEvidence(t.Context(), scope, key+"-stale", evidenceID, FinalizeReviewRequest{ExpectedRevision: adjudicationRevision(revision - 1)})
	attemptCode(t, err, "review_conflict")
	checkUnchanged(receipts + 1)
}
