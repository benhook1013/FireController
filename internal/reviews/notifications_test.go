package reviews

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/reviewprovider"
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
	// Keep one eligible recipient in place before the first import, including
	// the initially terminal cases, so silence is not a no-recipient shortcut.
	var mode string
	if err := f.store.DB().QueryRow(`SELECT mode FROM review_pr_followers WHERE project_id=? AND pull_number=1 AND worker_id='participant'`, f.project).Scan(&mode); err != nil || mode != "auto" {
		t.Fatal("initial import needs an eligible follower", mode, err)
	}
	p := nativePull(1)
	p.State = state
	f.observe(t, reviewRequest(0, []PullInput{p}), "initial-notice-state")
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

func TestFollowerNoticesShareScopedPagedDeliveryAndImmutableReplay(t *testing.T) {
	f := noticeFixture(t, "open")
	// Exceed one recipient page, without including muted, retired or merely
	// acting workers. The same worker identity in another project stays isolated.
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
	const explicitFollower = "explicit-local-follower"
	if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?); INSERT INTO review_pr_followers VALUES(?,1,?,'follow',1,'2026-01-01T00:00:00Z')`, f.project, explicitFollower, explicitFollower, f.project, explicitFollower); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO projects VALUES('other-notice-project','Other',702,'owner/other'); INSERT INTO workers VALUES('other-notice-project','participant','Other participant'); INSERT INTO review_pr_followers VALUES('other-notice-project',1,'participant','follow',1,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	scope := core.Scope{ProjectID: f.project, PrincipalID: "original-actor", WorkerID: "uninvolved"}
	publishNotice := func(ctx context.Context, tx *sql.Tx, body string) error {
		return PublishFollowerNotice(ctx, tx, scope, 1, "immutable-ready-evidence", body)
	}
	publish := func(body string) error {
		return f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return publishNotice(ctx, tx, body)
		})
	}
	if err := publish("Review results ready. Immutable evidence."); err != nil || noticeCount(t, f) != 72 {
		t.Fatal("paged participant delivery incomplete", noticeCount(t, f), err)
	}
	var explicitNotices int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE project_id=? AND recipient_worker_id=?`, f.project, explicitFollower).Scan(&explicitNotices); err != nil || explicitNotices != 1 {
		t.Fatal("explicit local follower did not receive its notice", explicitNotices, err)
	}
	before := historyMigrationDatabaseDigest(t, f)
	if err := publish("Review results ready. Immutable evidence."); err != nil || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("exact notice replay changed state", err)
	}
	// This follower sorts ahead of every original recipient. A changed-body
	// replay stages its new message before reaching the first existing one.
	const newRecipient = "aaa-new-follower"
	if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, newRecipient, newRecipient); err != nil {
		t.Fatal(err)
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return AutoFollow(ctx, tx, core.Scope{ProjectID: f.project, WorkerID: newRecipient}, 1)
	}); err != nil {
		t.Fatal(err)
	}
	before = historyMigrationDatabaseDigest(t, f)
	const conflictingBody = "Changed content for the same evidence."
	var staged int
	var stagedErr error
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		err := publishNotice(ctx, tx, conflictingBody)
		stagedErr = tx.QueryRowContext(ctx, `SELECT count(*) FROM inbox_messages WHERE project_id=? AND recipient_worker_id=? AND body=?`, f.project, newRecipient, conflictingBody).Scan(&staged)
		return err
	})
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "idempotency_conflict" || stagedErr != nil || staged != 1 {
		t.Fatal("expected one message staged before the changed-body conflict", staged, stagedErr, err)
	}
	if noticeCount(t, f) != 72 || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("changed-body deduplication conflict caused partial delivery")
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
	noticeState(t, f, "merged") // unchanged
	p.Title = "Updated closed title"
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), p, "", "unknown"); err != nil {
		t.Fatal(err)
	}
	if noticeCount(t, f) != 1 {
		t.Fatal("same terminal state notified again")
	}
	noticeState(t, f, "open")
	if _, err := publishStatus(t, f, pins, p, "", "unknown"); err != nil {
		t.Fatal(err)
	}
	var reopened PullResponse
	nativeRead(t, f, "/pulls/1", &reopened)
	if reopened.Pull.State != "open" || noticeCount(t, f) != 1 {
		t.Fatal("stale observation changed the reopened pull or duplicated its notice")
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

func TestTerminalNoticesSeparateClosuresAfterReopening(t *testing.T) {
	f := noticeFixture(t, "open")
	noticeState(t, f, "closed")
	if got := noticeCount(t, f); got != 1 {
		t.Fatalf("first closure: got %d notices, want 1", got)
	}
	noticeState(t, f, "open")
	noticeState(t, f, "closed")
	if got := noticeCount(t, f); got != 2 {
		t.Fatalf("second closure: got %d notices, want 2", got)
	}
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

func TestProviderTerminalNoticeRepairsDisplayCloseAndReplays(t *testing.T) {
	f := noticeFixture(t, "open")
	pull := sourcePull(1, "Display title")
	pull.State = "closed"
	if _, err := sourcePublish(f, sourcePins(t, f, 1), pull); err != nil {
		t.Fatal(err)
	}
	verifiedRepo := reviewprovider.Repository{ID: 701, FullName: "owner/renamed-reviews"}
	publish := func(at string) SourcePublication {
		t.Helper()
		pins := sourcePins(t, f, 1)
		var got SourcePublication
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var err error
			got, err = PublishVerifiedSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins, SourceStatus{Pull: pull, VerifiedRepository: verifiedRepo}, at)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	publish("")
	if got := noticeCount(t, f); got != 0 {
		t.Fatalf("display-only or missing proof delivered %d notices", got)
	}
	if got := publish("2026-12-01T00:12:00Z"); got.ID != "" {
		t.Fatal("notice for already displayed closure added a snapshot", got)
	}
	if got := noticeCount(t, f); got != 1 {
		t.Fatalf("verified close delivered %d notices, want 1", got)
	}
	pull.Title = "Updated after closure"
	verifiedRepo.FullName = "owner/renamed-again"
	publish("2026-12-01T12:12:00+12:00")
	if got := noticeCount(t, f); got != 1 {
		t.Fatalf("equivalent observation delivered %d notices, want 1", got)
	}
	var body string
	if err := f.store.DB().QueryRow(`SELECT body FROM inbox_messages`).Scan(&body); err != nil || body != "PR #1 was closed: Display title\nhttps://github.com/owner/renamed-reviews/pull/1" {
		t.Fatal("replay changed the original notice or clickthrough", body, err)
	}
	pull.State = "open"
	publish("")
	pull.State = "closed"
	publish("2026-12-01T00:13:00Z")
	publish("2026-12-01T00:13:00Z")
	if got := noticeCount(t, f); got != 2 {
		t.Fatalf("verified reclose delivered %d total notices, want 2", got)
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

func TestNotificationPreferenceValidationPreservesCanonicalSeedAndFollowers(t *testing.T) {
	f := noticeFixture(t, "open")
	check := func() {
		t.Helper()
		before := historyMigrationDatabaseDigest(t, f)
		if err := ValidateNotificationPreferences(t.Context(), f.store.DB()); err != nil {
			t.Fatal(err)
		}
		if after := historyMigrationDatabaseDigest(t, f); after != before {
			t.Fatal("validating preferences changed retained state")
		}
	}
	check() // The seed marker is optional.
	if _, err := f.store.DB().Exec(`INSERT INTO metadata(key,value) VALUES('review_notifications:manual_seed_v1', '1')`); err != nil {
		t.Fatal(err)
	}
	check()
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

func TestVerifiedMergeAfterDisplayObservationNotifiesTrackedPull(t *testing.T) {
	for _, tc := range []struct {
		initial, interim string
		want             int
	}{
		{"open", "closed", 1},
		{"closed", "closed", 0},
		{"open", "unknown", 1},
		{"unknown", "unknown", 0},
	} {
		t.Run(tc.initial+"-"+tc.interim, func(t *testing.T) {
			f := noticeFixture(t, tc.initial)
			pull := sourcePull(1, "Tracked PR")
			if tc.initial != tc.interim {
				pull.State = tc.interim
				if _, err := sourcePublish(f, sourcePins(t, f, 1), pull); err != nil {
					t.Fatal(err)
				}
			}
			pull.State = "merged"
			pins := sourcePins(t, f, 1)
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := PublishVerifiedSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins,
					SourceStatus{Pull: pull, VerifiedRepository: reviewprovider.Repository{ID: 701, FullName: "owner/reviews"}}, "2026-12-01T00:14:00Z")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var merged PullResponse
			nativeRead(t, f, "/pulls/1", &merged)
			if got := noticeCount(t, f); merged.Pull.State != "merged" || got != tc.want {
				t.Fatalf("state = %s, merge notices = %d, want merged and %d", merged.Pull.State, got, tc.want)
			}
		})
	}
}
