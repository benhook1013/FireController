package reviewexec

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestExternalHostedNoCreditSettlementHTTP(t *testing.T) {
	t.Run("active review takes priority", func(t *testing.T) { checkExternalHostedNoCreditSettlementHTTP(t, true) })
	t.Run("pending observer settles existing queued work", func(t *testing.T) { checkExternalHostedNoCreditSettlementHTTP(t, false) })
}

func checkExternalHostedNoCreditSettlementHTTP(t *testing.T, active bool) {
	t.Helper()
	f := attemptProjectionFixture(t, true)
	// Operate on a synthetic observer result for an old reviewed head,
	// without trusting or changing the ordinary visible PR head.
	previous := int64(1)
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "settlement-config", Configuration{ExpectedRevision: &previous, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{2, 4}, Channels: []string{"cli", "hosted"}}); err != nil {
		t.Fatal(err)
	}
	clock := &lifecycleTestClock{now: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	options, _ := lifecycleOptions([]LifecycleSyncOptions{{Now: clock.Now}})
	// Tick only the first enrolled pull; a second pull remains in the
	// workspace and in the subsequent complete replacement.
	s := newLifecycleSchedule(options)
	var target, independent Receipt
	if active {
		f.start(t, attemptProject, f.enqueue(t, attemptProject, "settlement-native", "hosted", 2, 2))
	} else {
		roundGrant(t, f, 2, "hosted", 0, 0, 4, "settlement-hosted-grant")
		// The queued intents exist before observing external evidence, so
		// this case verifies settlement can hold existing same-pull work.
		target = f.enqueue(t, attemptProject, "settlement-hold-target", "hosted", 2, 2)
		independent = f.enqueue(t, attemptProject, "settlement-leave-peer", "hosted", 4, 2)
	}
	older := strings.Repeat("d", 40)
	snapshot := externalSnapshot(2, older)
	root := &snapshot.Reviews[0]
	root.Body = strings.Replace(root.Body, "posted: 0", "posted: 1", 1)
	snapshot.ReviewComments = append(snapshot.ReviewComments, reviewprovider.ReviewComment{
		ID: 1001, ReviewID: root.ID, Author: root.Author, HeadSHA: older, OriginalHeadSHA: older, Path: "synthetic.go",
		CreatedAt: root.SubmittedAt, UpdatedAt: root.SubmittedAt,
		Body: "_⚠️ Potential issue_ | _🟠 Major_\n\n**Independent finding.**\n\nSource explanation.\n\n<!-- cr-comment:v1:0123456789abcdef01234567 -->",
	})
	lifecycleTick(t, f, s, externalReader(snapshot))
	var history reviews.RunsResponse
	projectionRead(t, f, "/pulls/2/runs", &history)
	if len(history.Items) != 2 || history.Items[0].HeadSHA != older || history.Items[1].HeadSHA != older {
		t.Fatalf("wanted two retained old-head observer runs: %+v", history.Items)
	}

	const p = "/api/v1/projects/" + attemptProject + "/reviews"
	path := p + "/external-hosted/2/settlement"
	selected := make([]ExternalHostedSelectedRun, 0, len(history.Items))
	for _, run := range history.Items {
		decisions := []ExternalHostedDecision{}
		var detail reviews.RunDetailResponse
		projectionRead(t, f, "/runs/"+run.ID, &detail)
		for _, item := range detail.Findings {
			decisions = append(decisions, ExternalHostedDecision{
				FindingID: item.SourceFindingID, Disposition: "accepted",
				Reason: "Synthetic finding verified", FixSHA: strings.Repeat("e", 40), ProofNote: "Exact synthetic commit and regression",
			})
		}
		selected = append(selected, ExternalHostedSelectedRun{RunID: run.ID, Findings: decisions})
	}
	if len(selected[0].Findings)+len(selected[1].Findings) != 1 {
		t.Fatal("expected exactly one original observer finding")
	}
	no, yes := false, true
	batch := ExternalHostedSettlement{CountRound: &no, Runs: selected}
	shape := func(t *testing.T) string {
		t.Helper()
		var state string
		if err := f.store.DB().QueryRow(`SELECT (SELECT count(*) FROM receipts)||':'||(SELECT count(*) FROM events)||':'||(SELECT count(*) FROM review_run_versions)||':'||(SELECT revision FROM review_workspace WHERE project_id=?)`, attemptProject).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	refuse := func(req string, token, key string, code int, diagnostic string) {
		t.Helper()
		before := shape(t)
		r := f.request(http.MethodPost, path, token, key, req)
		if r.Code != code || diagnostic != "" && !strings.Contains(r.Body.String(), diagnostic) || shape(t) != before {
			t.Fatalf("refusal had wrong response or effects: %d %s before=%s after=%s", r.Code, r.Body, before, shape(t))
		}
	}
	refuse(encoded(batch), "", "settlement-anonymous", 401, "")
	refuse(encoded(batch), f.reader, "settlement-reader", 403, "")
	refuse(encoded(batch), f.other, "settlement-other", 403, "")
	refuse(encoded(ExternalHostedSettlement{Runs: selected}), f.writer, "settlement-explicit", 400, "validation_failed")
	if active {
		refuse(encoded(ExternalHostedSettlement{CountRound: &yes, Runs: selected}), f.writer, "settlement-credit-while-active", 409, "review_busy")
		refuse(encoded(batch), f.writer, "settlement-active", 409, "review_busy")
		return
	}

	var rev int64
	if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, attemptProject).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	merged := projectionPull(1)
	merged.State = "merged"
	merged.Attempts = []reviews.Attempt{{SourceAttemptID: "retained-imported-attempt", Channel: "cli", HeadSHA: merged.HeadSHA, State: "prepared"}}
	next := projectionPull(4)
	next.Title = "Independent PR replacement"
	observations := reviews.ObservationRequest{ExpectedRevision: &rev, RepositoryID: 801, Source: "authorized-replacement", ObservedAt: stamp(), Queue: []reviews.PullInput{merged, projectionPull(2), next}}
	before := f.request(http.MethodPost, p+"/observations", f.admin, "full-after-settlement", encoded(observations))
	if before.Code != 409 || !strings.Contains(before.Body.String(), "external_hosted_pending") {
		t.Fatalf("replacement guard did not preserve pending observer evidence: %d %s", before.Code, before.Body)
	}

	invalid := ExternalHostedSettlement{CountRound: &no, Runs: append([]ExternalHostedSelectedRun(nil), selected...)}
	invalid.Runs[1].RunID = "review_run_" + strings.Repeat("0", 32)
	refuse(encoded(invalid), f.writer, "settlement-rollback", 404, "")
	watcher := &operationWaiter{principal: "test-waiter", changed: make(chan struct{}, 1)}
	f.e.operationMu.Lock()
	if f.e.operationWaiters == nil {
		f.e.operationWaiters = make(map[string]map[*operationWaiter]struct{})
	}
	f.e.operationWaiters[target.ID] = map[*operationWaiter]struct{}{watcher: {}}
	f.e.operationMu.Unlock()
	if _, err := f.store.DB().Exec(`CREATE TRIGGER refuse_fixture_settlement_event BEFORE INSERT ON events WHEN NEW.event_type='reviews.external_hosted_settled' BEGIN SELECT RAISE(ABORT, 'fixture transactional fault'); END`); err != nil {
		t.Fatal(err)
	}
	refuse(encoded(batch), f.writer, "settlement-both", 500, "")
	var targetState string
	if err := f.store.DB().QueryRow(`SELECT state FROM review_operations WHERE id=?`, target.ID).Scan(&targetState); err != nil || targetState != "queued" || len(watcher.changed) != 0 {
		t.Fatalf("rolled-back hold changed operation or woke observer: %s %v", targetState, err)
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER refuse_fixture_settlement_event`); err != nil {
		t.Fatal(err)
	}
	beforeCredit := roundRead(t, f, 2, "hosted")
	if !beforeCredit.Configured || beforeCredit.Maximum != 4 {
		t.Fatalf("test requires a configured Hosted round allowance: %+v", beforeCredit)
	}
	completionCount := func() int64 {
		t.Helper()
		var count int64
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_round_completions WHERE project_id=? AND pull_number=? AND channel=?`, attemptProject, 2, "hosted").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	beforeCompletions := completionCount()
	checkCredit := func(stage string) {
		t.Helper()
		if after := roundRead(t, f, 2, "hosted"); after != beforeCredit {
			t.Fatalf("%s changed the durable Hosted round allowance: before=%+v after=%+v", stage, beforeCredit, after)
		}
		if after := completionCount(); after != beforeCompletions {
			t.Fatalf("%s changed the durable Hosted round completion count: before=%d after=%d", stage, beforeCompletions, after)
		}
	}
	r := f.request(http.MethodPost, path, f.writer, "settlement-both", encoded(batch))
	if r.Code != 200 {
		t.Fatalf("settle exact external results: %d %s", r.Code, r.Body)
	}
	var receipt struct {
		State        string `json:"state"`
		Runs         int    `json:"runs"`
		RoundCounted *bool  `json:"round_counted"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &receipt); err != nil || receipt.State != "external_hosted_settled" || receipt.Runs != 2 || receipt.RoundCounted == nil || *receipt.RoundCounted {
		t.Fatalf("expected exact non-credit receipt: %s %v", r.Body, err)
	}
	select {
	case <-watcher.changed:
	default:
		t.Fatal("the now-committed hold did not wake its observer")
	}
	checkCredit("settlement")
	post := shape(t)
	replay := f.request(http.MethodPost, path, f.writer, "settlement-both", encoded(batch))
	if replay.Code != 200 || !bytes.Equal(r.Body.Bytes(), replay.Body.Bytes()) || shape(t) != post || len(watcher.changed) != 0 {
		t.Fatalf("idempotent replay changed effects: %d %s", replay.Code, replay.Body)
	}
	checkCredit("idempotent replay")
	var finalized reviews.RunsResponse
	projectionRead(t, f, "/pulls/2/runs", &finalized)
	var settled, accepted, verifiedDecisions int64
	for _, run := range finalized.Items {
		if run.Source == "github-hosted-observer" {
			settled++
			accepted += run.Accepted
			var detail reviews.RunDetailResponse
			projectionRead(t, f, "/runs/"+run.ID, &detail)
			for _, selection := range selected {
				if selection.RunID != run.ID {
					continue
				}
				if len(detail.Findings) != len(selection.Findings) {
					t.Fatalf("settled run has wrong finding count: %+v", detail.Findings)
				}
				for i, decision := range selection.Findings {
					item := detail.Findings[i]
					if item.SourceFindingID != decision.FindingID || item.Disposition != decision.Disposition ||
						item.DecisionReason != decision.Reason || item.FixSHA != decision.FixSHA || item.ProofNote != decision.ProofNote {
						t.Fatalf("settled finding lost original identity or submitted decision: %+v", item)
					}
					verifiedDecisions++
				}
			}
			if !run.Finalized || run.HeadSHA != older || run.Accepted != run.Fixed {
				t.Fatalf("observer identity or settlement lost: %+v", run)
			}
		}
	}
	if settled != 2 || accepted != 1 || verifiedDecisions != accepted {
		t.Fatalf("wrong current settled original runs: %d; accepted %d; verified %d", settled, accepted, verifiedDecisions)
	}
	for _, want := range []struct{ id, state string }{{target.ID, "held"}, {independent.ID, "queued"}} {
		var state string
		if err := f.store.DB().QueryRow(`SELECT state FROM review_operations WHERE id=?`, want.id).Scan(&state); err != nil || state != want.state {
			t.Fatalf("held a wrong operation: %s %v", state, err)
		}
	}
	if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, attemptProject).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	after := f.request(http.MethodPost, p+"/observations", f.admin, "full-after-settlement", encoded(observations))
	if after.Code != 201 {
		t.Fatalf("full replacement remains blocked after legitimate settlement: %d %s", after.Code, after.Body)
	}
	var peer reviews.PullResponse
	projectionRead(t, f, "/pulls/4", &peer)
	if peer.Pull.Title != next.Title {
		t.Fatalf("independent PR update not published: %+v", peer.Pull)
	}
	for _, run := range history.Items {
		var original reviews.RunDetailResponse
		projectionRead(t, f, "/runs/"+run.ID+"?snapshot="+history.SnapshotID, &original)
		if original.Run.ID != run.ID || original.Run.Finalized || original.Run.HeadSHA != older {
			t.Fatalf("pinned original external capture was overwritten or erased: %+v", original.Run)
		}
	}
}
