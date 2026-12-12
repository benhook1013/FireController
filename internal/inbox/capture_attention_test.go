package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func publishCaptureAttentionFixture(t *testing.T, f *fixture, recipient, operation, kind string, duplicate bool) string {
	t.Helper()
	key := "review-stopped:" + operation
	if kind == inbox.AttentionCapture {
		key = "review-capture-attention:" + operation + ":hosted_finished_inventory_unproven"
	}
	var id string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		id, err = inbox.PublishControllerAttention(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-test"}, key, recipient, kind,
			inbox.Attention{PullNumber: 2, Lane: "hosted", Kind: kind, OperationID: operation, CaptureDuplicate: duplicate})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func captureAttentionIDs(t *testing.T, f *fixture, pending bool) []string {
	t.Helper()
	path := f.path(f.a, "inbox/"+f.recipient) + "?limit=100"
	if pending {
		path += "&unacknowledged=true"
	}
	w := controllerRead(t, f, path, true)
	var output struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &output) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	ids := make([]string, 0, len(output.Items))
	for _, item := range output.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestCaptureNoticeReplacesOnlyItsExactGenericStop(t *testing.T) {
	for _, test := range []struct {
		name                                string
		otherRecipient, otherOperation      bool
		acknowledged, inactive, pendingStop bool
	}{
		{name: "exact"},
		{name: "acknowledged companion", acknowledged: true},
		{name: "settled companion", inactive: true},
		{name: "different operation", otherOperation: true, pendingStop: true},
		{name: "different recipient", otherRecipient: true, pendingStop: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setup(t)
			operation := core.NewID("review_operation")
			captureRecipient, captureOperation := f.recipient, operation
			if test.otherRecipient {
				captureRecipient = f.sender
			}
			if test.otherOperation {
				captureOperation = core.NewID("review_operation")
			}
			capture := publishCaptureAttentionFixture(t, f, captureRecipient, captureOperation, inbox.AttentionCapture, false)
			if test.acknowledged {
				ack := f.request(http.MethodPost, f.path(f.a, "messages/"+capture+"/ack"), f.clientA, f.recipient, "ack-exact-capture", map[string]any{})
				if ack.Code != http.StatusOK {
					t.Fatal(ack.Code, ack.Body.String())
				}
			}
			if test.inactive {
				if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					return inbox.ResolveOperationAttention(ctx, tx, f.a, operation)
				}); err != nil {
					t.Fatal(err)
				}
			}
			stop := publishCaptureAttentionFixture(t, f, f.recipient, operation, inbox.AttentionStop, true)
			if got := publishCaptureAttentionFixture(t, f, f.recipient, operation, inbox.AttentionStop, true); got != stop {
				t.Fatal("replay changed notice identity")
			}
			// One event, one notice: a recipient who already got the capture
			// notice gets no generic stop at all.
			if (stop != "") != test.pendingStop {
				t.Fatal("generic stop sent wrongly", stop)
			}
			pending := captureAttentionIDs(t, f, true)
			if slices.Contains(pending, capture) != !(test.acknowledged || test.inactive || test.otherRecipient) {
				t.Fatal("capture notice has wrong pending state", pending)
			}
			history := captureAttentionIDs(t, f, false)
			if slices.Contains(history, capture) == test.otherRecipient {
				t.Fatal("history changed", history)
			}
			if stop == "" {
				return
			}
			if !slices.Contains(pending, stop) || !slices.Contains(history, stop) {
				t.Fatal("generic stop missing", pending, history)
			}
			var seen, acknowledged bool
			if err := f.store.DB().QueryRow(`SELECT seen,acknowledged FROM inbox_recipient_state WHERE message_id=?`, stop).Scan(&seen, &acknowledged); err != nil || seen || acknowledged {
				t.Fatal("supersession modified generic receipt", seen, acknowledged, err)
			}
		})
	}
}

func seedCaptureReleaseFixture(t *testing.T, f *fixture, matchingTransition bool) string {
	t.Helper()
	operation, attempt := core.NewID("review_operation"), core.NewID("review_attempt")
	const at = "2026-12-01T00:00:00Z"
	reason := reviewexec.HostedFinishedIncompleteReason
	transition := reason
	if !matchingTransition {
		transition = "other_terminal_reason"
	}
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_operations(id,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at)
 VALUES(?,?,'service-test','',1,2,'hosted',printf('%040d',1),'failed',3,?,?,?,?)`, operation, f.a, reason, attempt, at, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_execution_attempts(id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id)
 VALUES(?,?,?,'coderabbit','test','failed',3,'{}','original-intent','101')`, attempt, operation, f.a); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_execution_transitions(attempt_id,revision,state,reason,external_id,created_at)
 VALUES(?,3,'failed',?,'101',?)`, attempt, transition, at)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return operation
}

func TestBackfillCaptureDuplicateResumesWithoutChangingLedger(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	if err := reviews.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO review_execution_config(project_id,revision,body_json) VALUES(?,1,'{}')`, f.a); err != nil {
		t.Fatal(err)
	}
	exact, other := seedCaptureReleaseFixture(t, f, true), seedCaptureReleaseFixture(t, f, true)
	unproven := seedCaptureReleaseFixture(t, f, false)
	capture := publishCaptureAttentionFixture(t, f, f.recipient, exact, inbox.AttentionCapture, false)
	stop := publishCaptureAttentionFixture(t, f, f.recipient, exact, inbox.AttentionStop, false)
	publishCaptureAttentionFixture(t, f, f.sender, other, inbox.AttentionCapture, false)
	otherStop := publishCaptureAttentionFixture(t, f, f.recipient, other, inbox.AttentionStop, false)
	publishCaptureAttentionFixture(t, f, f.recipient, unproven, inbox.AttentionCapture, false)
	unprovenStop := publishCaptureAttentionFixture(t, f, f.recipient, unproven, inbox.AttentionStop, false)
	w := f.request(http.MethodPost, f.path(f.a, "messages"), f.clientA, f.sender, "capture-projection-direct", map[string]any{
		"recipient_worker_id": f.recipient,
		"body":                "Direct request about the same PR.",
	})
	var direct struct {
		ID string `json:"id"`
	}
	decode(t, w, http.StatusCreated, &direct)

	// Cross the migration's batch boundary without filling the measured worker's inbox.
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for i := range 128 {
			operation := core.NewID("review_operation")
			if _, err := inbox.PublishControllerAttention(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-test"}, fmt.Sprintf("unrelated-capture-%d", i), f.sender, "Unrelated", inbox.Attention{
				PullNumber: 55, Lane: "hosted", Kind: inbox.AttentionCapture, OperationID: operation,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const checkpoint = "inbox_attention:capture_duplicate_v2"
	const ledger = `SELECT m.id,m.body,s.seen,s.acknowledged,s.revision FROM inbox_messages m
 JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id ORDER BY m.sequence`
	before := controllerRows(t, f.store.DB(), ledger)
	if _, err := f.store.DB().Exec(`CREATE TRIGGER stop_duplicate_capture_finish BEFORE UPDATE ON metadata
 WHEN NEW.key='inbox_attention:capture_duplicate_v2' AND NEW.value='done' BEGIN SELECT RAISE(ABORT,'synthetic interrupted migration'); END`); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.BackfillCaptureAttention(ctx, f.store); err == nil {
		t.Fatal("interrupted migration returned success")
	}
	var cursor string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key=?`, checkpoint).Scan(&cursor); err != nil || cursor == "" || cursor == "done" {
		t.Fatal("first batch cursor was not retained", cursor, err)
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER stop_duplicate_capture_finish`); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.BackfillCaptureAttention(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.BackfillCaptureAttention(ctx, f.store); err != nil {
		t.Fatal("repeat migration failed", err)
	}
	pending := captureAttentionIDs(t, f, true)
	if slices.Contains(pending, stop) || !slices.Contains(pending, capture) ||
		!slices.Contains(pending, otherStop) || !slices.Contains(pending, unprovenStop) || !slices.Contains(pending, direct.ID) {
		t.Fatal("migration disturbed unrelated or unresolved messages", pending)
	}
	if !reflect.DeepEqual(before, controllerRows(t, f.store.DB(), ledger)) {
		t.Fatal("migration changed durable history or receipts")
	}
}

func TestClosedPullRetiresStopAndCaptureNotices(t *testing.T) {
	f := setup(t)
	stop := publishCaptureAttentionFixture(t, f, f.recipient, core.NewID("review_operation"), inbox.AttentionStop, false)
	capture := publishCaptureAttentionFixture(t, f, f.recipient, core.NewID("review_operation"), inbox.AttentionCapture, false)
	if pending := captureAttentionIDs(t, f, true); !slices.Contains(pending, stop) || !slices.Contains(pending, capture) {
		t.Fatalf("notices not pending before close: %v", pending)
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return inbox.ClosePullAttention(ctx, tx, f.a, 2)
	}); err != nil {
		t.Fatal(err)
	}
	if pending := captureAttentionIDs(t, f, true); slices.Contains(pending, stop) || slices.Contains(pending, capture) {
		t.Fatalf("closed PR notices still pending: %v", pending)
	}
	if all := captureAttentionIDs(t, f, false); !slices.Contains(all, stop) || !slices.Contains(all, capture) {
		t.Fatalf("history lost retired notices: %v", all)
	}
}

// Listing a Controller notice with attention=true returns its exact subject, so
// a worker never copies an ID out of a cut preview. Without it the field is absent.
func TestInboxListAttentionIsOptIn(t *testing.T) {
	f := setup(t)
	operation := core.NewID("review_operation")
	id := publishCaptureAttentionFixture(t, f, f.recipient, operation, inbox.AttentionCapture, false)
	for _, opt := range []bool{false, true} {
		path := f.path(f.a, "inbox/"+f.recipient) + "?limit=10"
		if opt {
			path += "&attention=true"
		}
		w := controllerRead(t, f, path, true)
		var output struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &output) != nil || len(output.Items) != 1 || string(output.Items[0]["id"]) != `"`+id+`"` {
			t.Fatal(w.Code, w.Body.String())
		}
		raw, present := output.Items[0]["attention"]
		if present != opt {
			t.Fatalf("attention present=%v with opt-in %v", present, opt)
		}
		if !opt {
			continue
		}
		var a inbox.ItemAttention
		if json.Unmarshal(raw, &a) != nil || a != (inbox.ItemAttention{Kind: inbox.AttentionCapture, PullNumber: 2, Lane: "hosted", OperationID: operation}) {
			t.Fatalf("attention = %s", raw)
		}
	}
}

// Review-rounds notices are a newer kind: strict older clients that ask only
// for attention get them as plain notices, and the newest per lane stays pending.
func TestInboxRoundsAttentionNeedsItsOwnOptInAndSupersedes(t *testing.T) {
	f := setup(t)
	publish := func(key string) string {
		var id string
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var err error
			id, err = inbox.PublishControllerAttention(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-test"}, key, f.recipient, "Rounds changed",
				inbox.Attention{PullNumber: 2, Lane: "cli", Kind: inbox.AttentionRounds})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	publish("review-rounds:2:cli:2")
	latest := publish("review-rounds:2:cli:3")
	for _, query := range []string{"&attention=true", "&attention=true&attention_rounds=true"} {
		w := controllerRead(t, f, f.path(f.a, "inbox/"+f.recipient)+"?limit=10&unacknowledged=true"+query, true)
		var output struct {
			Items []struct {
				ID        string               `json:"id"`
				Attention *inbox.ItemAttention `json:"attention"`
			} `json:"items"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &output) != nil || len(output.Items) != 1 || output.Items[0].ID != latest {
			t.Fatal("the newer rounds notice did not supersede the older one", query, w.Code, w.Body.String())
		}
		want := strings.Contains(query, "attention_rounds")
		if got := output.Items[0].Attention; (got != nil) != want || want && *got != (inbox.ItemAttention{Kind: inbox.AttentionRounds, PullNumber: 2, Lane: "cli"}) {
			t.Fatal("rounds attention without its opt-in, or wrong subject", query, got)
		}
	}
}
