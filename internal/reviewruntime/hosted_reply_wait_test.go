package reviewruntime

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// holdReplyPending runs preparation with no CodeRabbit reply in the bounded
// window and records the resulting hold the way the supervisor does.
func holdReplyPending(t *testing.T, f *hostedDriverFixture) reviewexec.Operation {
	t.Helper()
	f.provider.delay = 1000
	op, a, c := f.startHosted(t)
	_, err := f.hosted.Prepare(t.Context(), op, c, a)
	var refusal *core.Error
	if !errors.As(err, &refusal) || refusal.Details.(map[string]string)["reason"] != reviewexec.HostedReplyWaitReason {
		t.Fatal("expected reply-pending hold", err)
	}
	if _, err := f.engine.Advance(t.Context(), f.project, a.ID, a.Revision, "held", reviewexec.HostedReplyWaitReason, ""); err != nil {
		t.Fatal(err)
	}
	return op
}

func replyWaitRow(t *testing.T, f *hostedDriverFixture, op string) (state string, checks int64, replacement, outcome string) {
	t.Helper()
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT state,checks,replacement_operation_id,outcome FROM review_hosted_reply_waits WHERE operation_id=?`, op).Scan(&state, &checks, &replacement, &outcome); err != nil {
		t.Fatal(err)
	}
	return
}

func makeReplyCheckDue(t *testing.T, f *hostedDriverFixture, op string) {
	t.Helper()
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE review_hosted_reply_waits SET next_check_at=? WHERE operation_id=?`, time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), op); err != nil {
		t.Fatal(err)
	}
}

func TestHostedReplyWaitRechecksWithoutRepostAndFilesOneReplacement(t *testing.T) {
	f := newHostedDriverFixture(t)
	op := holdReplyPending(t, f)
	queries, histories := f.provider.queries, f.provider.histories

	// Adoption starts the wait; the first check is not due yet.
	f.hosted.checkReplyWaits(t.Context())
	if state, checks, _, _ := replyWaitRow(t, f, op.ID); state != "waiting" || checks != 0 || f.provider.histories != histories {
		t.Fatal("wait not adopted or checked early", state, checks)
	}

	// A fresh request for the same head attaches to the wait instead of posting.
	_, err := f.engine.Enqueue(t.Context(), f.scope(t, f.writer, false), "second-request", reviewexec.Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "hosted", HeadSHA: f.headSHA})
	var refusal *core.Error
	if !errors.As(err, &refusal) || refusal.Code != "hosted_allowance_reply_waiting" || refusal.Details.(map[string]string)["operation_id"] != op.ID {
		t.Fatal("new request was not held behind the reply wait", err)
	}

	// Still no reply: one read, backoff, no post.
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	if state, checks, _, _ := replyWaitRow(t, f, op.ID); state != "waiting" || checks != 1 || f.provider.queries != queries {
		t.Fatal("no-reply check changed state or reposted", state, checks)
	}

	// CodeRabbit answers late: one replacement request, still no new post.
	f.provider.delay = 0
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	state, _, replacement, outcome := replyWaitRow(t, f, op.ID)
	if state != "replied" || replacement == "" || outcome != "" || f.provider.queries != queries || f.provider.reviews != 0 {
		t.Fatal("late reply did not file exactly one replacement", state, replacement, outcome)
	}
	queued, err := f.engine.ReadOperation(t.Context(), f.scope(t, f.writer, false), replacement)
	if err != nil || queued.State != "queued" || queued.HeadSHA != f.headSHA || queued.Channel != "hosted" {
		t.Fatal("replacement is not an ordinary queued request", queued, err)
	}

	// A duplicate pass (restart, duplicate reply) files nothing more.
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	var count int
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM review_operations WHERE pull_number=2 AND channel='hosted'`).Scan(&count); err != nil || count != 2 {
		t.Fatal("duplicate replacement", count, err)
	}
}

// 12 Dec 2026 (#168): CodeRabbit answered in new wording. The hold must keep
// re-reading the same query so a deployed grammar fix releases it unaided.
func TestHostedReplyWaitResumesUnsupportedReplyAfterGrammarFix(t *testing.T) {
	f := newHostedDriverFixture(t)
	f.provider.delay = 0
	f.provider.reply = "Status is not available."
	op, a, c := f.startHosted(t)
	_, err := f.hosted.Prepare(t.Context(), op, c, a)
	var refusal *core.Error
	if !errors.As(err, &refusal) || refusal.Details.(map[string]string)["reason"] != reviewexec.HostedReplyWaitReason {
		t.Fatal("unsupported reply was not held as reply-pending", err)
	}
	if _, err := f.engine.Advance(t.Context(), f.project, a.ID, a.Revision, "held", reviewexec.HostedReplyWaitReason, ""); err != nil {
		t.Fatal(err)
	}
	queries := f.provider.queries
	f.hosted.checkReplyWaits(t.Context())
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	if state, checks, _, _ := replyWaitRow(t, f, op.ID); state != "waiting" || checks != 1 {
		t.Fatal("unreadable reply ended the wait", state, checks)
	}
	// A grammar fix now reads the same reply, modelled as its stored bytes
	// becoming the supported sentence (same ID and timestamps, not an edit).
	if len(f.provider.comments) != 2 {
		t.Fatal("unexpected reply fixture", len(f.provider.comments))
	}
	f.provider.comments[1].Body = runtimeAllowanceAvailable
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	if state, _, replacement, _ := replyWaitRow(t, f, op.ID); state != "replied" || replacement == "" || f.provider.queries != queries {
		t.Fatal("readable reply did not file one replacement without reposting", state, replacement)
	}
}

func TestHostedReplyWaitEndsOnHeadChangeDeadlineAndAbandon(t *testing.T) {
	t.Run("head_changed", func(t *testing.T) {
		f := newHostedDriverFixture(t)
		op := holdReplyPending(t, f)
		f.hosted.checkReplyWaits(t.Context())
		pull := f.reader.pulls[2]
		pull.HeadSHA = "c0ffee0000000000000000000000000000000000"
		f.reader.pulls[2] = pull
		makeReplyCheckDue(t, f, op.ID)
		f.hosted.checkReplyWaits(t.Context())
		if state, _, replacement, outcome := replyWaitRow(t, f, op.ID); state != "superseded" || outcome != "head_changed" || replacement != "" {
			t.Fatal("head change did not supersede", state, outcome)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		f := newHostedDriverFixture(t)
		op := holdReplyPending(t, f)
		f.hosted.checkReplyWaits(t.Context())
		if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE review_hosted_reply_waits SET deadline_at=? WHERE operation_id=?`, time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), op.ID); err != nil {
			t.Fatal(err)
		}
		makeReplyCheckDue(t, f, op.ID)
		f.hosted.checkReplyWaits(t.Context())
		// The first unanswered wait re-asks once with a fresh request.
		if state, _, replacement, outcome := replyWaitRow(t, f, op.ID); state != "expired" || outcome != "no_reply_reasked" || replacement == "" {
			t.Fatal("deadline did not expire the wait with one re-ask", state, outcome, replacement)
		}
	})
	t.Run("deadline_after_reask", func(t *testing.T) {
		f := newHostedDriverFixture(t)
		op := holdReplyPending(t, f)
		f.hosted.checkReplyWaits(t.Context())
		// This wait is itself the re-ask of an earlier unanswered one.
		conn, err := f.store.DB().Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO review_hosted_reply_waits(operation_id,project_id,attempt_id,pull_number,head_sha,capability_fingerprint,generation,state,checks,next_check_at,deadline_at,outcome,replacement_operation_id,updated_at) SELECT 'review_operation_earlier',project_id,attempt_id,pull_number,head_sha,capability_fingerprint,0,'expired',0,next_check_at,deadline_at,'no_reply_reasked',operation_id,updated_at FROM review_hosted_reply_waits WHERE operation_id=?`, op.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`); err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE review_hosted_reply_waits SET deadline_at=? WHERE operation_id=?`, time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), op.ID); err != nil {
			t.Fatal(err)
		}
		makeReplyCheckDue(t, f, op.ID)
		f.hosted.checkReplyWaits(t.Context())
		if state, _, replacement, outcome := replyWaitRow(t, f, op.ID); state != "expired" || outcome != "no_reply" || replacement != "" {
			t.Fatal("second unanswered wait re-asked again instead of alerting", state, outcome, replacement)
		}
		// The ended chain is an owned blocked-review condition, not an operator fault.
		tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pulls, err := reviewexec.BlockedPulls(t.Context(), tx, time.Now())
		if err != nil || len(pulls) != 1 || pulls[0].PullNumber != 2 || pulls[0].Reason != reviewexec.HostedReplyWaitReason || pulls[0].Head != f.headSHA {
			t.Fatal("ended reply-wait chain is not a blocked review", pulls, err)
		}
		var faults int
		if err := tx.QueryRowContext(t.Context(), `SELECT count(*) FROM review_operations o WHERE o.id=? AND `+reviewexec.FaultStopSQL("o"), op.ID).Scan(&faults); err != nil || faults != 0 {
			t.Fatal("ended reply-wait chain still counts as an operator fault", faults, err)
		}
	})
	t.Run("abandon", func(t *testing.T) {
		f := newHostedDriverFixture(t)
		op := holdReplyPending(t, f)
		f.hosted.checkReplyWaits(t.Context())
		held, err := f.engine.ReadOperation(t.Context(), f.scope(t, f.writer, false), op.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := f.engine.ControlOperation(t.Context(), f.scope(t, f.writer, false), "abandon", op.ID, reviewexec.OperationControl{ExpectedRevision: held.Revision, Action: "abandon_reply_wait"})
		var receipt reviewexec.OperationControlReceipt
		if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.State != "held" || receipt.Revision != held.Revision {
			t.Fatal("abandon receipt", string(raw), err)
		}
		if state, _, _, _ := replyWaitRow(t, f, op.ID); state != "abandoned" {
			t.Fatal("wait not abandoned", state)
		}
		if _, err := f.engine.Enqueue(t.Context(), f.scope(t, f.writer, false), "after-abandon", reviewexec.Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "hosted", HeadSHA: f.headSHA}); err != nil {
			t.Fatal("fresh request refused after abandon", err)
		}
	})
}

// A request that arrives before the periodic adoption must still be held
// behind the reply wait: FireMUD #3445 posted a second allowance query per
// head about a minute after each hold (8 Dec 2026).
func TestHostedReplyWaitHoldsRequestBeforePeriodicAdoption(t *testing.T) {
	f := newHostedDriverFixture(t)
	op := holdReplyPending(t, f)
	_, err := f.engine.Enqueue(t.Context(), f.scope(t, f.writer, false), "early-request", reviewexec.Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "hosted", HeadSHA: f.headSHA})
	var refusal *core.Error
	if !errors.As(err, &refusal) || refusal.Code != "hosted_allowance_reply_waiting" || refusal.Details.(map[string]string)["operation_id"] != op.ID {
		t.Fatal("request before adoption was not held behind the reply wait", err)
	}
}

// A late reply that states a cooldown defers the replacement until it ends
// instead of posting another query at once (FireController #154, 8 Dec 2026).
func TestHostedReplyWaitHonoursStatedCooldown(t *testing.T) {
	f := newHostedDriverFixture(t)
	op := holdReplyPending(t, f)
	queries := f.provider.queries
	f.hosted.checkReplyWaits(t.Context())
	f.provider.reply = "<!-- coderabbit-ai-generated:v1 -->\n\n<!-- This is an auto-generated reply by CodeRabbit -->\n@someone I'll check your CodeRabbit review quota.\n\nYour [plan](https://docs.coderabbit.ai/management/plans) includes PR reviews subject to [rate limits](https://docs.coderabbit.ai/management/plans#rate-limits). More reviews will be available in 11 minutes."
	f.provider.delay = 0
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	state, checks, replacement, _ := replyWaitRow(t, f, op.ID)
	if state != "waiting" || replacement != "" || checks != 1 || f.provider.queries != queries {
		t.Fatal("stated cooldown did not defer the replacement", state, checks, replacement)
	}
	var next string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT next_check_at FROM review_hosted_reply_waits WHERE operation_id=?`, op.ID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if at, _ := time.Parse(time.RFC3339Nano, next); at.Before(time.Now().Add(11 * time.Minute)) {
		t.Fatal("next check before the stated cooldown", next)
	}
	// Once the stated wait has passed, exactly one replacement is filed
	// (simulated by a reply whose wait is already over).
	makeReplyCheckDue(t, f, op.ID)
	reply := &f.provider.comments[len(f.provider.comments)-1]
	reply.Body = strings.Replace(reply.Body, "More reviews will be available in 11 minutes.", "Reviews are available now.", 1)
	f.hosted.checkReplyWaits(t.Context())
	if state, _, replacement, _ := replyWaitRow(t, f, op.ID); state != "replied" || replacement == "" {
		t.Fatal("replacement not filed after the cooldown", state, replacement)
	}
}

// A reply posted after a newer command cannot be attributed to the waiting
// query (it may answer the newer one), so it never files a replacement.
func TestHostedReplyWaitIgnoresReplyAfterNewerCommand(t *testing.T) {
	f := newHostedDriverFixture(t)
	op := holdReplyPending(t, f)
	f.hosted.checkReplyWaits(t.Context())
	query := f.provider.comments[0]
	command := reviewprovider.IssueComment{ID: 150, Body: "@coderabbitai rate limit", Author: f.provider.actor,
		CreatedAt: query.CreatedAt.Add(time.Second), UpdatedAt: query.CreatedAt.Add(time.Second)}
	at := query.CreatedAt.Add(2 * time.Second)
	reply := reviewprovider.IssueComment{ID: 101, Body: f.provider.reply, Author: f.provider.bot, CreatedAt: at, UpdatedAt: at}
	f.provider.comments = append(f.provider.comments, command, reply)
	makeReplyCheckDue(t, f, op.ID)
	f.hosted.checkReplyWaits(t.Context())
	if state, checks, replacement, _ := replyWaitRow(t, f, op.ID); state != "waiting" || checks != 1 || replacement != "" {
		t.Fatal("unattributable reply drove the wait", state, checks, replacement)
	}
}
