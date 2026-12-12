package reviewexec

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func selectionFixture(t *testing.T) *attemptFixture {
	return selectionFixtureWithQueue(t, []int64{2, 4})
}
func selectionFixtureWithQueue(t *testing.T, queue []int64) *attemptFixture {
	t.Helper()
	f := newAttemptFixture(t)
	zero := int64(0)
	seedLegacyExecutionConfiguration(t, f, attemptProject, "config-exec-project-one-0", Configuration{ExpectedRevision: &zero, CapabilityID: "test-capability", Mode: "independent", Queue: queue, Channels: []string{"cli", "hosted"}})
	for _, p := range []string{attemptProject, otherAttemptProject} {
		if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,'selection-worker','Selector')`, p); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
func selectionScope(t *testing.T, f *attemptFixture, project, token, permission string) core.Scope {
	t.Helper()
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-FC-Worker", "selection-worker")
	scope, err := f.store.Scope(r, permission)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}
func selectionEnqueue(t *testing.T, f *attemptFixture, key, channel string, expected *int64) (Receipt, []byte) {
	t.Helper()
	raw, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), key, RunRequest{Channel: channel, ExpectedPullNumber: expected})
	if err != nil {
		t.Fatal(err)
	}
	var r Receipt
	if json.Unmarshal(raw, &r) != nil {
		t.Fatal("bad receipt")
	}
	return r, raw
}
func selectionRead(t *testing.T, f *attemptFixture, id string) Run {
	t.Helper()
	r, err := f.e.ReadRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func selectionNext(t *testing.T, f *attemptFixture, reader TargetReader) {
	t.Helper()
	worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": reader})
	if err != nil || !worked {
		t.Fatal(worked, err)
	}
}
func selectionCounts(t *testing.T, f *attemptFixture) string {
	t.Helper()
	var values []int
	for _, table := range []string{"review_selections", "review_operations", "review_execution_attempts", "events", "receipts"} {
		var n int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		values = append(values, n)
	}
	return fmt.Sprint(values)
}
func TestRunSelectionOneChildReplayRestartAndOriginalBinding(t *testing.T) {
	f := selectionFixture(t)
	reader := &refreshTestReader{}
	r, original := selectionEnqueue(t, f, "one-call", "cli", nil)
	if reader.calls.Load() != 0 || r.State != "queued" || r.Revision != 1 {
		t.Fatal("enqueue performed source work")
	}
	before := selectionCounts(t, f)
	selectionNext(t, f, reader)
	got := selectionRead(t, f, r.ID)
	if got.State != "selected" || got.OperationID == "" || got.Revision != 3 || got.WorkerID != "selection-worker" || reader.calls.Load() != 2 {
		t.Fatal("selection did not create exactly one bounded child", got, reader.calls.Load())
	}
	op, err := f.e.ReadOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), got.OperationID)
	if err != nil || op.PullNumber != 2 || op.HeadSHA != strings.Repeat("a", 40) || op.WorkerID != got.WorkerID || op.ActorID != got.ActorID || op.Channel != "cli" {
		t.Fatal("child identity changed", op, err)
	}
	counts := selectionCounts(t, f)
	if counts == before {
		t.Fatal("no durable child")
	}
	worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": reader})
	if err != nil || worked || selectionCounts(t, f) != counts || reader.calls.Load() != 2 {
		t.Fatal("completion autonomously repeated selection", err)
	}
	f.configure(t, attemptProject, "test-capability", 1, false)
	var database string
	rows, err := f.store.DB().Query(`PRAGMA database_list`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var seq int
		var name string
		if err = rows.Scan(&seq, &name, &database); err != nil {
			t.Fatal(err)
		}
		if name == "main" {
			break
		}
	}
	rows.Close()
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(t.Context(), filepath.Dir(database))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	f.store = reopened
	f.e, err = New(reopened, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "one-call", RunRequest{Channel: "cli"})
	if err != nil || !bytes.Equal(raw, original) {
		t.Fatal("original key rebound after later config/restart", err)
	}
	if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
		t.Fatal(err)
	}
	again := selectionRead(t, f, r.ID)
	if !reflect.DeepEqual(got, again) {
		t.Fatal("restart changed selected child")
	}
	_, err = f.e.EnqueueRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "one-call", RunRequest{Channel: "hosted"})
	attemptCode(t, err, "idempotency_conflict")
}
func TestRunSelectionAuthorityCASAndPendingChannels(t *testing.T) {
	f := selectionFixture(t)
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	before := selectionCounts(t, f)
	_, err := f.e.EnqueueRun(t.Context(), f.scope(t, attemptProject, f.writer, false), "missing-worker", RunRequest{Channel: "cli"})
	attemptCode(t, err, "validation_failed")
	stale := int64(2)
	_, err = f.e.EnqueueRun(t.Context(), scope, "stale", RunRequest{Channel: "cli", ExpectedConfigurationRevision: &stale})
	attemptCode(t, err, "review_configuration_revision_conflict")
	_, err = f.e.EnqueueRun(t.Context(), selectionScope(t, f, attemptProject, f.reader, "read"), "read-only", RunRequest{Channel: "cli"})
	attemptCode(t, err, "forbidden")
	if selectionCounts(t, f) != before {
		t.Fatal("rejected call changed state")
	}
	first, _ := selectionEnqueue(t, f, "cli", "cli", nil)
	_, err = f.e.EnqueueRun(t.Context(), scope, "cli-other", RunRequest{Channel: "cli"})
	attemptCode(t, err, "review_busy")
	selectionEnqueue(t, f, "hosted", "hosted", nil)
	_, err = f.e.ReadRun(t.Context(), selectionScope(t, f, otherAttemptProject, f.other, "read"), first.ID)
	attemptCode(t, err, "not_found")
	if _, err = f.store.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`); err != nil {
		t.Fatal(err)
	}
	_, err = f.e.EnqueueRun(t.Context(), scope, "cli", RunRequest{Channel: "cli"})
	attemptCode(t, err, "unauthorized")
	reader := &refreshTestReader{}
	selectionNext(t, f, reader)
	var state, reason string
	if err = f.store.DB().QueryRow(`SELECT state,reason FROM review_selections WHERE id=?`, first.ID).Scan(&state, &reason); err != nil || state != "held" || reason != "authorization_changed" || reader.calls.Load() != 0 {
		t.Fatal(state, reason, reader.calls.Load(), err)
	}
}
func TestRunSelectionFrontPrefixAndExpectedAssertion(t *testing.T) {
	for _, mode := range []string{"first", "merged-prefix", "closed-prefix", "stopped-prefix", "expected-mismatch", "all-merged"} {
		t.Run(mode, func(t *testing.T) {
			f := selectionFixture(t)
			if mode == "stopped-prefix" {
				zero := int64(0)
				_, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "close-front", 2, "cli", RoundControlRequest{ExpectedRevision: &zero, Action: "close"})
				if err != nil {
					t.Fatal(err)
				}
			}
			var calls []int64
			var callsMu sync.Mutex
			reader := &refreshTestReader{pull: func(ctx context.Context, _ string, n int64) (reviewprovider.Pull, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 15*time.Second {
					t.Error("source lacks overall bounded context")
				}
				callsMu.Lock()
				calls = append(calls, n)
				callsMu.Unlock()
				p := reviewprovider.Pull{Number: n, RepositoryID: 801, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}
				if n == 2 && mode == "merged-prefix" || mode == "all-merged" {
					p.State = "closed"
					p.Merged = true
				}
				if n == 2 && (mode == "closed-prefix" || mode == "stopped-prefix") {
					p.State = "closed"
				}
				return p, nil
			}}
			var expected *int64
			if mode == "expected-mismatch" {
				n := int64(4)
				expected = &n
			}
			r, _ := selectionEnqueue(t, f, "one", "cli", expected)
			selectionNext(t, f, reader)
			got := selectionRead(t, f, r.ID)
			want := int64(2)
			wantCalls := map[int64]int{2: 1}
			if mode == "merged-prefix" || mode == "stopped-prefix" || mode == "closed-prefix" {
				want = 4
				wantCalls = map[int64]int{2: 1, 4: 1}
			}
			switch mode {
			case "expected-mismatch":
				if got.State != "held" || got.Reason != "expected_pr_mismatch" {
					t.Fatal(got)
				}
			case "all-merged":
				wantCalls = map[int64]int{2: 1, 4: 1}
				if got.State != "empty" || got.Reason != "queue_complete" {
					t.Fatal(got)
				}
			default:
				op, err := f.e.ReadOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), got.OperationID)
				if err != nil || got.State != "selected" || op.PullNumber != want {
					t.Fatal(got, op, err)
				}
			}
			gotCalls := map[int64]int{}
			for _, number := range calls {
				gotCalls[number]++
			}
			wantTotal := int64(1)
			for _, count := range wantCalls {
				wantTotal += int64(count)
			}
			if !reflect.DeepEqual(gotCalls, wantCalls) || reader.calls.Load() != wantTotal {
				t.Fatal("selection read suffix or repeated identities", calls, reader.calls.Load())
			}
		})
	}
}
func TestRunSelectionPendingNativeEvidenceAndLiveActionHold(t *testing.T) {
	for _, mode := range []string{"queued-native", "pending-capture", "dirty-proof"} {
		t.Run(mode, func(t *testing.T) {
			queue := []int64{2, 4}
			if mode == "pending-capture" {
				// Exercise this target's pending capture, not unrelated independent
				// queue work that is now correctly allowed to progress.
				queue = []int64{2}
			}
			f := selectionFixtureWithQueue(t, queue)
			if mode == "queued-native" {
				f.enqueue(t, attemptProject, "native", "cli", 2, 1)
			} else {
				// Keep one undecided finding so the settled capture remains pending;
				// a complete zero-finding capture now finalizes on settlement.
				a, _ := roundCapture(t, f, 1, true)
				zero := int64(0)
				_, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "stop", 2, "cli", RoundControlRequest{ExpectedRevision: &zero, Action: "close"})
				if err != nil {
					t.Fatal(err)
				}
				if mode == "dirty-proof" {
					if _, err = f.store.DB().Exec(`UPDATE review_operations SET head_sha=? WHERE id=?`, strings.Repeat("f", 40), a.OperationID); err != nil {
						t.Fatal(err)
					}
				}
			}
			r, _ := selectionEnqueue(t, f, "one", "cli", nil)
			reader := &refreshTestReader{}
			selectionNext(t, f, reader)
			got := selectionRead(t, f, r.ID)
			reason := "review_inflight"
			if mode == "pending-capture" {
				reason = "review_evidence_pending"
			}
			if mode == "dirty-proof" {
				reason = "review_evidence_unavailable"
			}
			if got.State != "held" || got.Reason != reason {
				t.Fatal(got)
			}
			if mode == "queued-native" && reader.calls.Load() != 0 {
				t.Fatal("known native inflight performed source reads")
			}
		})
	}
}
func TestRunSelectionRechecksAfterSourceAndRollsBackLinkedChild(t *testing.T) {
	for _, mode := range []string{"configuration", "revoked", "deleted-worker", "round-close", "event-failure"} {
		t.Run(mode, func(t *testing.T) {
			f := selectionFixture(t)
			r, _ := selectionEnqueue(t, f, "one", "cli", nil)
			var mutationOnce sync.Once
			reader := &refreshTestReader{}
			reader.pull = func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
				if n == 2 {
					mutationOnce.Do(func() {
						switch mode {
						case "configuration":
							f.configure(t, attemptProject, "test-capability", 1, false)
						case "revoked":
							if _, err := f.store.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`); err != nil {
								t.Fatal(err)
							}
						case "deleted-worker":
							if _, err := f.store.DB().Exec(`DELETE FROM workers WHERE project_id=? AND id='selection-worker'`, attemptProject); err != nil {
								t.Fatal(err)
							}
						case "round-close":
							zero := int64(0)
							if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "closed-during-read", 2, "cli", RoundControlRequest{ExpectedRevision: &zero, Action: "close"}); err != nil {
								t.Fatal(err)
							}
						case "event-failure":
							if _, err := f.store.DB().Exec(`CREATE TRIGGER selection_fault BEFORE INSERT ON events WHEN NEW.event_type='review.selection_updated' AND json_extract(NEW.payload_json,'$.state')='selected' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); err != nil {
								t.Fatal(err)
							}
						}
					})
				}
				return reviewprovider.Pull{Number: n, RepositoryID: 801, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
			}
			// The source phase can still finish local classification; a changed grant
			// may finish the whole queue only if the remaining prefix is also complete.
			if mode == "round-close" {
				reader.pull = func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
					zero := int64(0)
					if n == 2 {
						mutationOnce.Do(func() {
							if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "closed-during-read", 2, "cli", RoundControlRequest{ExpectedRevision: &zero, Action: "close"}); err != nil {
								t.Fatal(err)
							}
						})
					}
					return reviewprovider.Pull{Number: n, RepositoryID: 801, State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}, nil
				}
			}
			worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": reader})
			if !worked {
				t.Fatal("no selection work")
			}
			var native int
			if e := f.store.DB().QueryRow(`SELECT count(*) FROM review_operations`).Scan(&native); e != nil {
				t.Fatal(e)
			}
			if mode == "event-failure" {
				if err == nil || native != 0 {
					t.Fatal("failed link/event committed orphan child", native, err)
				}
				got := selectionRead(t, f, r.ID)
				if got.State != "selecting" {
					t.Fatal(got)
				}
				if _, err = f.store.DB().Exec(`DROP TRIGGER selection_fault`); err != nil {
					t.Fatal(err)
				}
				if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
					t.Fatal(err)
				}
				selectionNext(t, f, &refreshTestReader{})
				if selectionRead(t, f, r.ID).State != "selected" {
					t.Fatal("recovery failed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got Run
			if err = f.store.DB().QueryRow(`SELECT state,reason FROM review_selections WHERE id=?`, r.ID).Scan(&got.State, &got.Reason); err != nil {
				t.Fatal(err)
			}
			if mode == "round-close" {
				if got.State != "selected" || native != 1 {
					t.Fatal(got, native)
				}
				return
			}
			if got.State != "held" || native != 0 {
				t.Fatal(got, native)
			}
		})
	}
}
func TestRunSelectionWorkerWaitCancelAndRecovery(t *testing.T) {
	f := selectionFixture(t)
	r, _ := selectionEnqueue(t, f, "one", "cli", nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	reader := &refreshTestReader{repository: func(ctx context.Context, id int64) (reviewprovider.Repository, error) {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			return reviewprovider.Repository{}, ctx.Err()
		case <-release:
		}
		return reviewprovider.Repository{ID: id, FullName: "owner/repo", DefaultBranch: "main"}, nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	done, err := f.e.StartReviewRuns(ctx, map[string]TargetReader{"test-capability": reader})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("worker never entered")
	}
	// Provider wait owns no SQLite transaction or write admission.
	if err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO workers VALUES(?,'during-wait','During wait')`, attemptProject)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitCtx, detach := context.WithCancel(t.Context())
	waitDone := make(chan error, 1)
	go func() {
		_, _, err := f.e.WaitRun(waitCtx, selectionScope(t, f, attemptProject, f.writer, "read"), r.ID, 30)
		waitDone <- err
	}()
	detach()
	attemptCode(t, <-waitDone, "overloaded")
	close(release)
	got, terminal, err := f.e.WaitRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), r.ID, 2)
	if err != nil || !terminal || got.State != "selected" {
		t.Fatal(got, terminal, err)
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	before := selectionCounts(t, f)
	if err = f.e.RecoverReviewRuns(t.Context()); err != nil || selectionCounts(t, f) != before {
		t.Fatal("recovery duplicated selected work", err)
	}
}

func TestRunSelectionRequiresConfiguredPolicyBeforeAcceptance(t *testing.T) {
	f := newAttemptFixtureWithPolicy(t, false)
	f.configure(t, attemptProject, "test-capability", 0, false)
	if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,'selection-worker','Selector')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	before := selectionCounts(t, f)
	_, err := f.e.EnqueueRun(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "unconfigured-policy", RunRequest{Channel: "cli"})
	attemptCode(t, err, "reviews_policy_unconfigured")
	if selectionCounts(t, f) != before {
		t.Fatal("unconfigured policy reached schema/FK write")
	}
}
func TestRunSelectionRecoveryOfInterruptedReadAndWaitReauthorization(t *testing.T) {
	f := selectionFixture(t)
	r, _ := selectionEnqueue(t, f, "one", "cli", nil)
	// A genuine claim followed by caller cancellation leaves only a read-only
	// selecting row; startup may safely repeat it because no child was inserted.
	ctx, cancel := context.WithCancel(t.Context())
	reader := &refreshTestReader{repository: func(ctx context.Context, id int64) (reviewprovider.Repository, error) {
		cancel()
		return reviewprovider.Repository{}, ctx.Err()
	}}
	if _, err := f.e.runNext(ctx, map[string]TargetReader{"test-capability": reader}); err != nil {
		t.Fatal(err)
	}
	if selectionRead(t, f, r.ID).State != "selecting" {
		t.Fatal("interrupted source unexpectedly selected a target")
	}
	if err := f.e.RecoverReviewRuns(t.Context()); err != nil {
		t.Fatal(err)
	}
	if selectionRead(t, f, r.ID).State != "queued" {
		t.Fatal("read-only recovery did not preserve original identity")
	}
	scope := selectionScope(t, f, attemptProject, f.writer, "read")
	result := make(chan error, 1)
	go func() { _, _, err := f.e.WaitRun(t.Context(), scope, r.ID, 2); result <- err }()
	// Wait until subscribed so this exercises fresh authorization on notification.
	deadline := time.Now().Add(time.Second)
	for {
		f.e.operationMu.Lock()
		registered := len(f.e.operationWaiters[r.ID]) > 0
		f.e.operationMu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wait never subscribed")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := f.store.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`); err != nil {
		t.Fatal(err)
	}
	f.e.notifyOperation(r.ID)
	attemptCode(t, <-result, "unauthorized")
}

func TestRunSelectionIdleReadDoesNotWaitForWriterAdmission(t *testing.T) {
	f := selectionFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.store.BackgroundWrite(t.Context(), func(context.Context, *sql.Tx) error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	worked, err := f.e.runNext(ctx, map[string]TargetReader{"test-capability": &refreshTestReader{}})
	close(release)
	writerErr := <-done
	if err != nil || worked || ctx.Err() != nil || writerErr != nil {
		t.Fatal("idle selector needed occupied writer admission", worked, err, ctx.Err(), writerErr)
	}
}

func TestRunSelectionNativeCoverageAndAdditionalGrantRemainChannelLocal(t *testing.T) {
	for _, granted := range []bool{false, true} {
		t.Run(fmt.Sprint(granted), func(t *testing.T) {
			f := selectionFixture(t)
			a, evidence := roundCapture(t, f, 7, false)
			roundFinalize(t, f, a, evidence, 7, false)
			if granted {
				roundGrant(t, f, 2, "cli", 0, 0, 8, "new-additional")
			}
			cli, _ := selectionEnqueue(t, f, "cli-once", "cli", nil)
			selectionNext(t, f, &refreshTestReader{})
			selected := selectionRead(t, f, cli.ID)
			op, err := f.e.ReadOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), selected.OperationID)
			want := int64(4)
			if granted {
				want = 2
			}
			if err != nil || op.PullNumber != want {
				t.Fatal("native coverage or explicit additional grant selected wrong front", op, err)
			}
			hosted, _ := selectionEnqueue(t, f, "hosted-once", "hosted", nil)
			selectionNext(t, f, &refreshTestReader{})
			other := selectionRead(t, f, hosted.ID)
			op, err = f.e.ReadOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), other.OperationID)
			if err != nil || op.PullNumber != 2 || op.Channel != "hosted" {
				t.Fatal("CLI progression held or advanced Hosted", op, err)
			}
		})
	}
}

func TestRunSelectionEvidenceProofBetweenChoiceAndSettlement(t *testing.T) {
	testSelectionEvidenceProof(t, false)
}

// testSelectionEvidenceProof covers explicit selections and, with automatic,
// the incident where evidence movement must rearm automatic selection alone.
func testSelectionEvidenceProof(t *testing.T, automatic bool) {
	for _, channel := range []string{"cli", "hosted"} {
		for _, scenario := range []struct {
			name                  string
			proofBeforeSettlement bool
			precedingDraft        bool
		}{
			{name: "unchanged-hold"},
			{name: "proof-before-settlement", proofBeforeSettlement: true},
			{name: "draft-masks-unchanged-hold", precedingDraft: true},
			{name: "draft-masks-proof-before-settlement", proofBeforeSettlement: true, precedingDraft: true},
		} {
			t.Run(channel+"/"+scenario.name, func(t *testing.T) {
				proofBeforeSettlement := scenario.proofBeforeSettlement
				queue, heldReason := []int64{2}, "review_evidence_pending"
				if scenario.precedingDraft {
					queue, heldReason = []int64{1, 2}, "pull_draft"
				}
				var f *attemptFixture
				var a Attempt
				var evidence string
				var finalRevision int64
				if channel == "cli" {
					f, a, evidence, _ = coverageFixture(t, 1, false)
					adjudicationDecide(t, f, evidence, "accept", 0, 0, "accepted")
					coverageFinalize(t, f, a, evidence, 1)
					finalRevision = 2
				} else {
					f, a, evidence, _ = hostedComparisonFixture(t, false)
					adjudicationDecide(t, f, evidence, "accept", 0, 0, "accepted")
					adjudicationDecide(t, f, evidence, "reject-one", 1, 1, "rejected")
					adjudicationDecide(t, f, evidence, "reject-two", 2, 2, "rejected")
					coverageFinalize(t, f, a, evidence, 3)
					finalRevision = 4
				}
				admissionSQL(t, f, `INSERT INTO workers(project_id,id,name) VALUES(?,'selection-worker','Selector')`, attemptProject)
				one := int64(1)
				_, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "only-pending-pull", Configuration{ExpectedRevision: &one, CapabilityID: "test-capability", Mode: "independent", Queue: queue, Channels: []string{"cli", "hosted"}})
				if err != nil {
					t.Fatal(err)
				}
				roundGrant(t, f, 2, channel, 0, 2, 3, "more-review-after-fix")
				start := func(key string) Run {
					receipt, _ := selectionEnqueue(t, f, key, channel, nil)
					return selectionRead(t, f, receipt.ID)
				}
				if automatic {
					admissionSQL(t, f, `UPDATE grants SET can_manage=1 WHERE credential_id='exec-writer-cred'`)
					zero := int64(0)
					enabled := true
					if _, err = f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "automatic-rearm", SchedulingRequest{ExpectedRevision: &zero, AutomaticCLI: &enabled, AutomaticHosted: &enabled}); err != nil {
						t.Fatal(err)
					}
					start = func(key string) Run {
						var worked bool
						var err error
						readers := map[string]TargetReader{"test-capability": &refreshTestReader{}}
						if channel == "cli" {
							worked, err = f.e.generateAutomaticCLI(t.Context(), readers)
						} else {
							worked, err = f.e.generateAutomaticHosted(t.Context(), readers)
						}
						if err != nil || !worked {
							t.Fatal("automatic selection did not start without an unrelated event", key, worked, err)
						}
						return schedulingLatest(t, f)
					}
				}
				r := start("proof-selection")
				var configuration Configuration
				var repo int64
				var pins map[int64]reviews.SourceMetadataPin
				// Claim just as runNext does, then stop at the real choose/write
				// boundary to admit the concurrent finding proof deterministically.
				err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					var reason string
					configuration, repo, reason, err = f.e.runBinding(ctx, tx, r)
					if err != nil {
						return err
					}
					if reason != "" {
						return fmt.Errorf("unexpected fixture binding: %s", reason)
					}
					if f.e.publishAttempt != nil {
						pins, err = reviews.PinSourceMetadata(ctx, tx, r.ProjectID, configuration.Queue)
						if err != nil {
							return err
						}
					}
					return updateRun(ctx, tx, r, "selecting", "", "")
				})
				if err != nil {
					t.Fatal(err)
				}
				r = selectionRead(t, f, r.ID)
				reader := &refreshTestReader{pull: func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
					p := reviewprovider.Pull{RepositoryID: 801, Number: n, State: "open", HeadSHA: strings.Repeat("f", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ChangedFiles: 1}
					if scenario.precedingDraft && n == 1 {
						draft := true
						p.IsDraft = &draft
					}
					return p, nil
				}}
				choice, err := f.e.chooseRun(t.Context(), r, repo, configuration, reader)
				if err != nil || choice.state != "held" || choice.reason != heldReason {
					t.Fatalf("expected genuine pending-evidence choice, got %+v: %v", choice, err)
				}
				choiceReads := reader.calls.Load()
				if proofBeforeSettlement {
					coverageFix(t, f, evidence, "concurrent-fix-proof", finalRevision, 0, "")
				}
				if worked, err := f.e.finishRunChoice(t.Context(), r, repo, pins, choice); err != nil || !worked {
					t.Fatal(worked, err)
				}
				if reader.calls.Load() != choiceReads {
					t.Fatal("local settlement performed provider reads")
				}
				settled := selectionRead(t, f, r.ID)
				wantReason := heldReason
				if proofBeforeSettlement {
					wantReason = "selection_changed"
				}
				if settled.State != "held" || settled.Reason != wantReason || settled.OperationID != "" {
					t.Fatalf("stale local choice settled incorrectly: %+v, want reason %s", settled, wantReason)
				}
				if n := attemptCount(t, f.store, `SELECT count(*) FROM review_operations`); n != 1 {
					t.Fatal("settlement admitted an unverified child", n)
				}
				// An explicit terminal selection never resumes itself, even after
				// restart. A new start must reacquire ordinary provider facts.
				f.e, err = New(f.store, attemptCapabilities)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.e.RecoverReviewRuns(t.Context()); err != nil {
					t.Fatal(err)
				}
				if worked, err := f.e.runNext(t.Context(), map[string]TargetReader{"test-capability": reader}); err != nil || worked {
					t.Fatal("terminal selection resumed", worked, err)
				}
				if !proofBeforeSettlement {
					coverageFix(t, f, evidence, "later-fix-proof", finalRevision, 0, "")
				}
				freshRun := start("fresh-proof-selection")
				if freshRun.ID == r.ID {
					t.Fatal("reused terminal selection")
				}
				selectionNext(t, f, reader)
				fresh := selectionRead(t, f, freshRun.ID)
				if fresh.State != "selected" || fresh.OperationID == "" || reader.calls.Load() != 2*choiceReads {
					t.Fatal("did not dispatch through one fresh source pass", fresh, reader.calls.Load())
				}
				op, err := f.e.ReadOperation(t.Context(), selectionScope(t, f, attemptProject, f.writer, "read"), fresh.OperationID)
				if err != nil || op.PullNumber != 2 || op.HeadSHA != strings.Repeat("f", 40) || op.Channel != channel {
					t.Fatal(op, err)
				}
				if n := attemptCount(t, f.store, `SELECT count(*) FROM review_operations`); n != 2 {
					t.Fatal("duplicate child operation", n)
				}
			})
		}
	}
}

func TestRunSelectionReaderlessRecoveryCannotResetLiveWorker(t *testing.T) {
	f := selectionFixture(t)
	receipt, _ := selectionEnqueue(t, f, "live-readerless-guard", "cli", nil)
	entered := make(chan struct{})
	var once sync.Once
	reader := &refreshTestReader{repository: func(ctx context.Context, id int64) (reviewprovider.Repository, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return reviewprovider.Repository{}, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, err := f.e.StartReviewRuns(ctx, map[string]TargetReader{"test-capability": reader})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("live selection worker did not join")
		}
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("live selection reader did not start")
	}
	before := selectionRead(t, f, receipt.ID)
	counts := selectionCounts(t, f)
	recovery, err := f.e.StartReviewRuns(t.Context(), nil)
	attemptCode(t, err, "review_conflict")
	if recovery != nil || !f.e.runRunning.Load() || !reflect.DeepEqual(before, selectionRead(t, f, receipt.ID)) || selectionCounts(t, f) != counts {
		t.Fatal("reader-less start changed a live selection or its owner")
	}
}

func TestRunSelectionReaderlessRecoveryOwnsLifetimeAndReleasesAfterFailure(t *testing.T) {
	f := selectionFixture(t)
	receipt, _ := selectionEnqueue(t, f, "readerless-recovery-owner", "cli", nil)
	claim, cancelClaim := context.WithCancel(t.Context())
	reader := &refreshTestReader{repository: func(ctx context.Context, id int64) (reviewprovider.Repository, error) {
		cancelClaim()
		return reviewprovider.Repository{}, ctx.Err()
	}}
	if _, err := f.e.runNext(claim, map[string]TargetReader{"test-capability": reader}); err != nil {
		t.Fatal(err)
	}
	cancelClaim()
	if selectionRead(t, f, receipt.ID).State != "selecting" {
		t.Fatal("fixture did not retain an interrupted read")
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_readerless_recovery BEFORE UPDATE ON review_selections BEGIN SELECT RAISE(ABORT,'synthetic recovery failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := selectionRead(t, f, receipt.ID)
	counts := selectionCounts(t, f)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- f.store.BackgroundWrite(t.Context(), func(context.Context, *sql.Tx) error { close(entered); <-release; return nil })
	}()
	<-entered
	t.Cleanup(func() {
		releaseWriter()
		select {
		case <-writerDone:
		case <-time.After(5 * time.Second):
			t.Error("fixture writer did not join")
		}
	})
	recoveryDone := make(chan error, 1)
	go func() {
		defer close(recoveryDone)
		_, err := f.e.StartReviewRuns(t.Context(), nil)
		recoveryDone <- err
	}()
	t.Cleanup(func() {
		releaseWriter()
		select {
		case <-recoveryDone:
		case <-time.After(5 * time.Second):
			t.Error("reader-less recovery did not join")
		}
	})
	// The reader-less starter must own the same lifetime while blocked on local
	// writer admission, so a second starter cannot recover the same live rows.
	waitSupervisor(t, "reader-less recovery did not acquire ownership", func() bool { return f.e.runRunning.Load() })
	other, err := f.e.StartReviewRuns(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
	attemptCode(t, err, "review_conflict")
	if other != nil {
		t.Fatal("second starter acquired recovery ownership")
	}
	releaseWriter()
	if err := <-recoveryDone; err == nil || f.e.runRunning.Load() {
		t.Fatal("failed recovery leaked ownership", err)
	}
	if !reflect.DeepEqual(before, selectionRead(t, f, receipt.ID)) || selectionCounts(t, f) != counts {
		t.Fatal("failed recovery retained partial journal changes")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER reject_readerless_recovery`); err != nil {
		t.Fatal(err)
	}
	done, err := f.e.StartReviewRuns(t.Context(), nil)
	if err != nil || done != nil || f.e.runRunning.Load() || selectionRead(t, f, receipt.ID).State != "queued" {
		t.Fatal("reader-less recovery did not release successful ownership", err)
	}
}

func TestSelectionVerifiedTerminalMetadataNotifiesOnce(t *testing.T) {
	f := attemptProjectionFixture(t, true)
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,'notice-follower','Follower')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.admin, true)
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return reviews.AutoFollow(ctx, tx, core.Scope{ProjectID: attemptProject, WorkerID: "notice-follower"}, 2)
	}); err != nil {
		t.Fatal(err)
	}
	pull := lifecyclePull(2)
	pull.State = "closed"
	plan := SourcePlan{Repository: reviewprovider.Repository{ID: 801}, Pull: pull, ObservedAt: stamp()}
	for range 2 {
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{2})
			if err != nil {
				return err
			}
			return publishSourcePlans(ctx, tx, scope, 801, pins, []SourcePlan{plan})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := lifecycleRead(t, f); got.State != "closed" {
		t.Fatal("source observation did not retain closure", got.State)
	}
	if n := attemptCount(t, f.store, `SELECT count(*) FROM inbox_messages WHERE recipient_worker_id='notice-follower' AND origin_kind='controller'`); n != 1 {
		t.Fatal("terminal selection observation must notify its follower once", n)
	}
}

func TestHostedContinuationManualSelectionSupersessionScope(t *testing.T) {
	for _, target := range []struct {
		name     string
		expected *int64
	}{{"untargeted", nil}, {"explicit", new(int64)}} {
		t.Run(target.name, func(t *testing.T) {
			f := selectionFixture(t)
			const front, other int64 = 2, 4
			if target.expected != nil {
				*target.expected = front
			}
			receipt, _ := selectionEnqueue(t, f, "later-manual-selection", "hosted", target.expected)
			check := func(pull int64, want bool) {
				t.Helper()
				tx, err := f.store.DB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				c := &hostedContinuation{Project: attemptProject}
				got, err := hostedContinuationSuperseded(t.Context(), tx, c, pull)
				if err != nil || got != want {
					t.Fatalf("pull %d: superseded=%t, want %t, err=%v", pull, got, want, err)
				}
			}
			check(other, false)
			check(front, target.expected != nil)

			selectionNext(t, f, &refreshTestReader{})
			run := selectionRead(t, f, receipt.ID)
			if run.State != "selected" || run.OperationID == "" {
				t.Fatal("expected a real selected Hosted operation", run)
			}
			timerControl(t, f, run.OperationID, "cancel", "cancel-selected")
			// After cancellation, the same-pull request remains in the audit
			// log; no queued operation is needed to prove supersession.
			check(front, true)
			check(other, false)
		})
	}
}
