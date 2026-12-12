package reviews

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

func noticeFixture(t *testing.T, state string) *apiFixture {
	t.Helper()
	f := newAPIFixture(t)
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	for _, worker := range []string{"participant", "muted", "retired", "uninvolved"} {
		if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, worker, worker); err != nil {
			t.Fatal(err)
		}
	}
	p := nativePull(1)
	p.State = state
	f.observe(t, reviewRequest(0, []PullInput{p}), "initial-notice-state")
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		for _, worker := range []string{"participant", "muted", "retired"} {
			if err := AutoFollow(ctx, tx, core.Scope{ProjectID: f.project, WorkerID: worker}, 1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_pr_followers SET mode='muted' WHERE worker_id='muted'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO worker_retirements VALUES(?,'retired','2026-11-01T00:00:00Z','test')`, f.project); err != nil {
		t.Fatal(err)
	}
	return f
}
func noticeCount(t *testing.T, f *apiFixture) int {
	t.Helper()
	var n int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFollowerNoticesReachOnlyTheOwnerWithImmutableReplay(t *testing.T) {
	f := noticeFixture(t, "open")
	// Many participants, plus muted, retired and merely acting workers. The
	// same worker identity in another project stays isolated.
	for index := range 70 {
		worker := fmt.Sprintf("paged-%02d", index)
		if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, worker, worker); err != nil {
			t.Fatal(err)
		}
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return AutoFollow(ctx, tx, core.Scope{ProjectID: f.project, WorkerID: worker}, 1)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.DB().Exec(`INSERT INTO projects VALUES('other-notice-project','Other',702,'owner/other'); INSERT INTO workers VALUES('other-notice-project','participant','Other participant'); INSERT INTO review_pr_followers VALUES('other-notice-project',1,'participant','follow',1,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	publish := func(body string) error {
		return f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return PublishFollowerNotice(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "original-actor", WorkerID: "uninvolved"}, 1, "immutable-ready-evidence", body)
		})
	}
	// Only the latest participant owns the notice: one event, one message.
	if err := publish("Review results ready. Immutable evidence."); err != nil || noticeCount(t, f) != 1 {
		t.Fatal("owner delivery wrong", noticeCount(t, f), err)
	}
	var owner string
	if err := f.store.DB().QueryRow(`SELECT recipient_worker_id FROM inbox_messages`).Scan(&owner); err != nil || owner != "paged-69" {
		t.Fatal("notice did not reach the latest participant", owner, err)
	}
	before := historyMigrationDatabaseDigest(t, f)
	if err := publish("Review results ready. Immutable evidence."); err != nil || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("exact notice replay changed state", err)
	}
	if err := publish("Changed content for the same evidence."); err == nil || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("changed-body deduplication conflict caused partial delivery", err)
	}
	var excluded int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE project_id<>? OR recipient_worker_id IN ('muted','retired','uninvolved')`, f.project).Scan(&excluded); err != nil || excluded != 0 {
		t.Fatal("notification crossed recipient or project boundary", excluded, err)
	}
}
func noticeState(t *testing.T, f *apiFixture, state string) {
	t.Helper()
	p := sourcePull(1, "Selected PR title")
	p.State = state
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), p, "", "unknown"); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalNoticesVerifiedTransitionReplayReopenAndRecipients(t *testing.T) {
	f := noticeFixture(t, "open")
	pins := sourcePins(t, f, 1)
	p := sourcePull(1, "Selected PR title")
	p.State = "merged"
	if _, err := publishStatus(t, f, pins, p, "", "unknown"); err != nil {
		t.Fatal(err)
	}
	if noticeCount(t, f) != 1 {
		t.Fatal("missing or overbroad notification")
	}
	var recipient, body, actor string
	if err := f.store.DB().QueryRow(`SELECT recipient_worker_id,body FROM inbox_messages`).Scan(&recipient, &body); err != nil {
		t.Fatal(err)
	}
	if recipient != "participant" || !strings.Contains(body, "PR #1 was merged: Selected PR title") || !strings.Contains(body, "https://github.com/owner/reviews/pull/1") {
		t.Fatal(recipient, body)
	}
	if err := f.store.DB().QueryRow(`SELECT actor_id FROM events WHERE event_type='message.sent'`).Scan(&actor); err != nil || actor != "service-lifecycle-sync" {
		t.Fatal(actor, err)
	}
	if _, err := publishStatus(t, f, pins, p, "", "unknown"); err != nil {
		t.Fatal(err)
	} // stale pin
	noticeState(t, f, "merged") // unchanged
	p.Title = "Updated closed title"
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), p, "", "unknown"); err != nil {
		t.Fatal(err)
	}
	if noticeCount(t, f) != 1 {
		t.Fatal("same terminal state notified again")
	}
	noticeState(t, f, "open")
	var inactive bool
	if err := f.store.DB().QueryRow(`SELECT inactive FROM inbox_attention WHERE kind=?`, inbox.AttentionTerminal).Scan(&inactive); err != nil || !inactive {
		t.Fatal("reopening did not supersede old terminal notice", inactive, err)
	}
	noticeState(t, f, "closed")
	if noticeCount(t, f) != 2 {
		t.Fatal("reopened PR did not produce its new closure")
	}
	var unseen, unack int
	if err := f.store.DB().QueryRow(`SELECT sum(seen),sum(acknowledged) FROM inbox_recipient_state`).Scan(&unseen, &unack); err != nil || unseen != 0 || unack != 0 {
		t.Fatal("producer changed handling state", unseen, unack, err)
	}
}

func TestTerminalNoticeMergeWakesOnlyDirectStackWorkers(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		ambiguous           bool
		want                []string
	}{
		{name: "merged", before: "open", after: "merged", want: []string{"child-one", "participant", "queue-owner"}},
		{name: "closed first then merged", before: "closed", after: "merged", want: []string{"child-one", "participant", "queue-owner"}},
		{name: "ordinary close", before: "open", after: "closed", want: []string{"queue-owner"}},
		{name: "ambiguous parent still wakes its own worker", before: "open", after: "merged", ambiguous: true, want: []string{"participant", "queue-owner"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := noticeFixture(t, tc.before)
			for _, worker := range []string{"queue-owner", "child-one", "grandchild", "retargeted", "unrelated"} {
				if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, worker, worker); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.store.DB().Exec(`INSERT INTO project_roles VALUES(?,'review-queue-owner','queue-owner',1,'test','2026-01-01T00:00:00Z')`, f.project); err != nil {
				t.Fatal(err)
			}
			branchPull := func(number int64, head, base string) PullInput {
				p := nativePull(number)
				p.State, p.BaseRef = "open", base
				p.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: head, DeliveryRef: "main"}
				return p
			}
			parent := branchPull(1, "parent", "main")
			parent.State = tc.before
			retargeted := branchPull(9, "retargeted", "parent")
			pulls := []PullInput{
				parent,
				branchPull(2, "child-one", "parent"),
				branchPull(3, "child-two", "parent"),
				branchPull(4, "child-three", "parent"),
				branchPull(5, "grandchild", "child-one"),
				branchPull(6, "unrelated", "main"),
				branchPull(7, "muted-child", "parent"),
				branchPull(8, "retired-child", "parent"),
				retargeted,
			}
			if tc.ambiguous {
				pulls = append(pulls, branchPull(10, "parent", "main"))
			}
			f.observe(t, reviewRequest(1, pulls), "stack-for-merge-notice")
			// Branch identities are provider-only facts and intentionally not on
			// the import JSON wire. Materialize them through lifecycle publication.
			var numbers []int64
			var observed []SourceStatus
			for _, pull := range pulls {
				numbers = append(numbers, pull.Number)
				observed = append(observed, SourceStatus{Pull: sourcePullForMergeNotice(pull)})
			}
			stackPins := sourcePins(t, f, numbers...)
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, stackPins, observed)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for _, follow := range []struct {
				pull         int64
				worker, mode string
			}{
				{2, "child-one", "auto"}, {3, "child-one", "follow"}, {4, "participant", "follow"},
				{5, "grandchild", "follow"}, {6, "unrelated", "follow"}, {7, "muted", "muted"},
				{8, "retired", "follow"}, {9, "retargeted", "follow"},
			} {
				if _, err := f.store.DB().Exec(`INSERT INTO review_pr_followers VALUES(?,?,?, ?,1,'2026-01-01T00:00:00Z')`, f.project, follow.pull, follow.worker, follow.mode); err != nil {
					t.Fatal(err)
				}
			}
			pins := sourcePins(t, f, 1, 9)
			parent.State, retargeted.BaseRef = tc.after, "main"
			publish := func() error {
				return f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins,
						[]SourceStatus{{Pull: sourcePullForMergeNotice(parent)}, {Pull: sourcePullForMergeNotice(retargeted)}})
					return err
				})
			}
			if err := publish(); err != nil {
				t.Fatal(err)
			}
			if err := publish(); err != nil {
				t.Fatal("exact replay", err)
			}
			rows, err := f.store.DB().Query(`SELECT m.recipient_worker_id,m.body,a.pull_number,a.kind FROM inbox_messages m JOIN inbox_attention a ON a.project_id=m.project_id AND a.message_id=m.id ORDER BY m.recipient_worker_id`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var worker, body string
				var number int64
				var kind string
				if err := rows.Scan(&worker, &body, &number, &kind); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(body, "PR #1 was "+tc.after) || number != 1 || kind != inbox.AttentionTerminal {
					t.Fatalf("not a terminal notice about the original PR: %q %d %s", body, number, kind)
				}
				got = append(got, worker)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) || noticeCount(t, f) != len(tc.want) {
				t.Fatalf("recipients = %v, want %v", got, tc.want)
			}
		})
	}
}

func sourcePullForMergeNotice(p PullInput) PullInput {
	p.CIState, p.Mergeability = "", ""
	return p
}

func TestTerminalNoticesBaselineAndUnverifiedMetadataStayQuiet(t *testing.T) {
	for _, state := range []string{"unknown", "closed", "merged"} {
		t.Run(state, func(t *testing.T) {
			f := noticeFixture(t, state)
			if noticeCount(t, f) != 0 {
				t.Fatal("initial history spam")
			}
			noticeState(t, f, "closed")
			if noticeCount(t, f) != 0 {
				t.Fatal("non-open baseline sent notification")
			}
		})
	}
	f := noticeFixture(t, "open")
	p := sourcePull(1, "ordinary metadata")
	p.State = "closed"
	if _, err := sourcePublish(f, sourcePins(t, f, 1), p); err != nil {
		t.Fatal(err)
	}
	if noticeCount(t, f) != 0 {
		t.Fatal("ordinary metadata/import supplied notification authority")
	}
}

func TestTerminalNoticesConcurrentObservationPublishesOnce(t *testing.T) {
	f := noticeFixture(t, "open")
	pins := sourcePins(t, f, 1)
	p := sourcePull(1, "concurrent close")
	p.State = "closed"
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := publishStatus(t, f, pins, p, "", "unknown"); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if noticeCount(t, f) != 1 {
		t.Fatal("concurrent observation duplicated notice")
	}
}

func TestTerminalNoticesAtomicFailureAndRetry(t *testing.T) {
	for _, event := range []string{"message.sent", "review.observed"} {
		t.Run(event, func(t *testing.T) {
			f := noticeFixture(t, "open")
			if _, err := f.store.DB().Exec(fmt.Sprintf(`CREATE TRIGGER reject_notice BEFORE INSERT ON events WHEN NEW.event_type='%s' BEGIN SELECT RAISE(ABORT,'synthetic notice failure'); END`, event)); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			p := sourcePull(1, "atomic close")
			p.State = "closed"
			pins := sourcePins(t, f, 1)
			if _, err := publishStatus(t, f, pins, p, "", "unknown"); err == nil {
				t.Fatal("synthetic failure accepted")
			}
			if historyMigrationDatabaseDigest(t, f) != before || noticeCount(t, f) != 0 {
				t.Fatal("notification failure leaked state/message/dedupe")
			}
			if _, err := f.store.DB().Exec(`DROP TRIGGER reject_notice`); err != nil {
				t.Fatal(err)
			}
			if _, err := publishStatus(t, f, pins, p, "", "unknown"); err != nil {
				t.Fatal(err)
			}
			if noticeCount(t, f) != 1 {
				t.Fatal("retry failed")
			}
		})
	}
}

func TestNotificationPreferencesAutoFollowPreservesMuteAndBackupValidation(t *testing.T) {
	f := noticeFixture(t, "open")
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return AutoFollow(ctx, tx, core.Scope{ProjectID: f.project, WorkerID: "muted"}, 1)
	}); err != nil {
		t.Fatal(err)
	}
	v, err := ReadFollowing(t.Context(), f.store.DB(), f.project, "muted", 1)
	if err != nil || v.Mode != "muted" || v.Revision != 1 {
		t.Fatal(v, err)
	}
	if err := ValidateNotificationPreferences(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_pr_followers SET updated_at='not a timestamp' WHERE worker_id='participant'`); err != nil {
		t.Fatal(err)
	}
	before := historyMigrationDatabaseDigest(t, f)
	if err := ValidateNotificationPreferences(t.Context(), f.store.DB()); err == nil || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("backup validation accepted/repaired invalid preferences")
	}
}

func TestNotificationFollowingIndependentReviewUsesActualWorkerBindings(t *testing.T) {
	f, token, base := subagentFixture(t)
	for _, worker := range []string{"reporter", "finalizer"} {
		if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, worker, worker); err != nil {
			t.Fatal(err)
		}
	}
	call := func(worker, path, key string, input any) SubagentReceipt {
		t.Helper()
		body, _ := json.Marshal(input)
		r := httptest.NewRequest("POST", path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-FC-Worker", worker)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		var value SubagentReceipt
		if w.Code < 200 || w.Code >= 300 || json.Unmarshal(w.Body.Bytes(), &value) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return value
	}
	input := subagentInput()
	input.Findings = []SubagentFindingInput{}
	first := call("reporter", base, "report", input)
	call("finalizer", base+"/"+first.ID+"/updates", "finalize", SubagentUpdateRequest{ExpectedRevision: &first.Revision, Finalize: true})
	for _, worker := range []string{"reporter", "finalizer"} {
		v, err := ReadFollowing(t.Context(), f.store.DB(), f.project, worker, 7)
		if err != nil || v.Mode != "auto" {
			t.Fatal(worker, v, err)
		}
	}
}

func TestTerminalNoticePreservesExplicitSourceObserverProvenance(t *testing.T) {
	f := noticeFixture(t, "open")
	pins := sourcePins(t, f, 1)
	p := sourcePull(1, "Explicit observed close")
	p.State = "closed"
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "explicit-source-requester", WorkerID: "participant"}, 701, pins, []SourceStatus{{Pull: p, Mergeability: "unknown"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var actor, origin string
	var worker sql.NullString
	if err := f.store.DB().QueryRow(`SELECT e.actor_id,m.origin_kind,m.sender_worker_id FROM events e JOIN inbox_messages m ON m.id=e.resource_id AND m.project_id=e.project_id WHERE e.event_type='message.sent'`).Scan(&actor, &origin, &worker); err != nil || actor != "explicit-source-requester" || origin != "controller" || worker.Valid {
		t.Fatal("system origin changed actual observer attribution", actor, origin, worker, err)
	}
}

func TestNotificationPreferenceValidationRejectsCoercedAndOversizedStorage(t *testing.T) {
	for name, damage := range map[string]string{
		"invalid seed marker": `INSERT INTO metadata(key,value) VALUES('review_notifications:manual_seed_v1','0')`,
		"blob seed marker":    `INSERT INTO metadata(key,value) VALUES('review_notifications:manual_seed_v1',CAST('1' AS BLOB))`,
		"blob timestamp":      `UPDATE review_pr_followers SET updated_at=CAST(updated_at AS BLOB) WHERE worker_id='participant'`,
		"blob revision":       `UPDATE review_pr_followers SET revision=CAST('1' AS BLOB) WHERE worker_id='participant'`,
		"oversized timestamp": `UPDATE review_pr_followers SET updated_at=hex(zeroblob(65536)) WHERE worker_id='participant'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := noticeFixture(t, "open")
			if _, err := f.store.DB().Exec(damage); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			if err := ValidateNotificationPreferences(t.Context(), f.store.DB()); err == nil {
				t.Fatal("invalid physical preference accepted")
			}
			if historyMigrationDatabaseDigest(t, f) != before {
				t.Fatal("validation repaired corruption")
			}
		})
	}
}

func TestFollowerNoticeOwnerMovesAndUnownedFallsBackToContact(t *testing.T) {
	f := noticeFixture(t, "open")
	recipients := func() []string {
		t.Helper()
		rows, err := f.store.DB().Query(`SELECT recipient_worker_id FROM inbox_messages ORDER BY sequence`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var w string
			if err := rows.Scan(&w); err != nil {
				t.Fatal(err)
			}
			out = append(out, w)
		}
		return out
	}
	write := func(fn func(context.Context, *sql.Tx) error) {
		t.Helper()
		if err := f.store.BackgroundWrite(t.Context(), fn); err != nil {
			t.Fatal(err)
		}
	}
	scope := core.Scope{ProjectID: f.project, PrincipalID: "service"}
	// Later explicit work by another worker moves ownership to it.
	if _, err := f.store.DB().Exec(`UPDATE review_pr_followers SET updated_at='2026-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	write(func(ctx context.Context, tx *sql.Tx) error {
		return AutoFollow(ctx, tx, core.Scope{ProjectID: f.project, WorkerID: "uninvolved"}, 1)
	})
	write(func(ctx context.Context, tx *sql.Tx) error {
		return PublishFollowerNotice(ctx, tx, scope, 1, "owner-moved", "ready")
	})
	if got := recipients(); len(got) != 1 || got[0] != "uninvolved" {
		t.Fatal("owner did not move to the latest participant", got)
	}
	// PR 2 has no follower: a review notice goes to the default contact, a
	// merge/close notice stays quiet, and a contact that muted the PR is skipped.
	write(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO project_roles VALUES(?,'contact','participant',1,'test','2026-01-01T00:00:00Z')`, f.project)
		return err
	})
	write(func(ctx context.Context, tx *sql.Tx) error {
		return PublishFollowerNotice(ctx, tx, scope, 2, "unowned-stop", "stopped", inbox.Attention{PullNumber: 2, Kind: inbox.AttentionStop, Lane: "hosted", OperationID: "review_operation_00000000000000000000000000000002"})
	})
	write(func(ctx context.Context, tx *sql.Tx) error {
		return PublishFollowerNotice(ctx, tx, scope, 2, "unowned-merged", "merged", inbox.Attention{PullNumber: 2, Kind: inbox.AttentionTerminal})
	})
	if got := recipients(); len(got) != 2 || got[1] != "participant" {
		t.Fatal("unowned notices routed wrongly", got)
	}
	write(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO review_pr_followers VALUES(?,3,'participant','muted',1,'2026-01-01T00:00:00Z')`, f.project)
		return err
	})
	write(func(ctx context.Context, tx *sql.Tx) error {
		return PublishFollowerNotice(ctx, tx, scope, 3, "muted-contact", "ready")
	})
	if got := recipients(); len(got) != 2 {
		t.Fatal("muted contact still notified", got)
	}
}

// Follows within one millisecond used to tie (julianday keeps milliseconds)
// and the smaller worker ID won; the later follow must own the notice.
func TestReviewOwnerOrdersFollowsWithinOneMillisecond(t *testing.T) {
	f := noticeFixture(t, "open")
	for _, row := range [][2]string{{"aa-earlier", "2026-12-05T13:00:00.123100Z"}, {"zz-later", "2026-12-05T13:00:00.1235Z"}, {"mm-legacy", "not a time"}} {
		if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, row[0], row[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`INSERT INTO review_pr_followers VALUES(?,7,?,'auto',1,?)`, f.project, row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	var owner string
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) (err error) {
		owner, err = ReviewOwner(ctx, tx, f.project, 7)
		return err
	}); err != nil || owner != "zz-later" {
		t.Fatal("the later follow within the same millisecond did not own the PR", owner, err)
	}
}

// Required CI finishing on a head notifies the PR owner once per head result:
// pending and repeated results stay quiet, a rerun's new result and a new
// head's result each notify once.
func TestCINoticesOncePerHeadResult(t *testing.T) {
	f := noticeFixture(t, "open")
	p := sourcePull(1, "CI title")
	headA := p.HeadSHA
	step := func(head, ci string, want int) {
		t.Helper()
		p.HeadSHA = head
		if _, err := publishStatus(t, f, sourcePins(t, f, 1), p, ci, "unknown"); err != nil {
			t.Fatal(err)
		}
		if got := noticeCount(t, f); got != want {
			t.Fatalf("head %s ci %s: %d notices, want %d", head, ci, got, want)
		}
	}
	step(headA, "pending", 0)
	step(headA, "failure", 1)
	step(headA, "failure", 1)
	step(headA, "unknown", 1)
	step(headA, "failure", 1) // same head result after a cleared verdict
	step(headA, "success", 2) // rerun passed
	headB := strings.Repeat("b", len(headA))
	step(headB, "pending", 2)
	step(headB, "success", 3)
	var recipient, body string
	if err := f.store.DB().QueryRow(`SELECT recipient_worker_id,body FROM inbox_messages ORDER BY created_at DESC LIMIT 1`).Scan(&recipient, &body); err != nil {
		t.Fatal(err)
	}
	if recipient != "participant" || !strings.Contains(body, "Required CI passed on PR #1 at head bbbbbbbbbbbb") || !strings.Contains(body, "https://github.com/owner/reviews/pull/1") {
		t.Fatal(recipient, body)
	}
}

// A passed CI notice carries GitHub's merge state from the same read, and a
// blocked head that GitHub later reports mergeable (say, its last conversation
// resolved after review closed) notifies the owner once for that head.
func TestCINoticeMergeStateAndMergeableOncePerHead(t *testing.T) {
	f := noticeFixture(t, "open")
	p := sourcePull(1, "Merge title")
	last := func() string {
		t.Helper()
		var body string
		if err := f.store.DB().QueryRow(`SELECT body FROM inbox_messages ORDER BY created_at DESC LIMIT 1`).Scan(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	step := func(ci, state string, want int) {
		t.Helper()
		if _, err := publishStatus(t, f, sourcePins(t, f, 1), p, ci, "mergeable", state); err != nil {
			t.Fatal(err)
		}
		if got := noticeCount(t, f); got != want {
			t.Fatalf("ci %s state %s: %d notices, want %d", ci, state, got, want)
		}
	}
	step("pending", "BLOCKED", 0)
	step("success", "BLOCKED", 1)
	if body := last(); !strings.Contains(body, "Required CI passed on PR #1") || !strings.Contains(body, "GitHub still blocks merging") {
		t.Fatal(body)
	}
	step("", "BLOCKED", 1)
	step("", "CLEAN", 2)
	if body := last(); !strings.Contains(body, "GitHub now reports it mergeable") || !strings.Contains(body, "https://github.com/owner/reviews/pull/1") {
		t.Fatal(body)
	}
	step("", "BLOCKED", 2)
	step("", "CLEAN", 2) // same head mergeable again stays quiet
	p.HeadSHA = strings.Repeat("c", len(p.HeadSHA))
	step("success", "CLEAN", 3) // CI notice says mergeable; no second message
	if body := last(); !strings.Contains(body, "GitHub reports it mergeable.") {
		t.Fatal(body)
	}
	// A CI rerun on the same head passes again while GitHub now blocks it: the
	// notice was already sent, and the changed merge sentence is no conflict.
	step("pending", "BLOCKED", 3)
	step("success", "BLOCKED", 3)
	p.HeadSHA = strings.Repeat("d", len(p.HeadSHA))
	step("pending", "CLEAN", 3) // mergeable without passed CI stays quiet
}
