package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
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
