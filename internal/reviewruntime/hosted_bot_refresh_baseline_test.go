package reviewruntime

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestRetainHostedBaselineBotRefreshNativeOnceOnly(t *testing.T) {
	for _, mode := range []string{"identifiers", "unchanged", "prose", "command", "removed_command", "human", "identity", "after_ack", "positive_five", "grouped_six", "new_bot_report", "new_bot_positive", "new_bot_human", "new_bot_posting", "new_bot_unknown", "new_bot_mention", "missing_baseline"} {
		t.Run(mode, func(t *testing.T) {
			var old reviewprovider.IssueComment
			f, record := runtimeStandingFixture(t, func(b *HostedCaptureRecord) {
				old = reviewprovider.IssueComment{ID: 9001, Author: reviewprovider.Author{ID: 9002, Login: "synthetic-status[bot]", Kind: "Bot"}, CreatedAt: b.StartedAt.Add(-time.Hour), UpdatedAt: b.StartedAt.Add(-time.Minute), Body: "Status head=" + strings.Repeat("a", 40) + " run=123.\nReady."}
				if mode == "removed_command" {
					old.Body += "<!-- coderabbit -->"
				}
				if mode == "human" {
					old.Author.Kind = "User"
				}
				if mode != "missing_baseline" && !strings.HasPrefix(mode, "new_bot_") {
					b.Snapshot.IssueComments = append(b.Snapshot.IssueComments, old)
				}
			}, nil)
			// Real API trigger timestamps may follow admission. Keep the admitted
			// boundary unchanged while placing the trigger after immutable baseline.
			for i := range record.Snapshot.IssueComments {
				c := &record.Snapshot.IssueComments[i]
				c.UpdatedAt = c.UpdatedAt.Add(2 * time.Second)
				if i != 1 {
					c.CreatedAt = c.CreatedAt.Add(2 * time.Second)
				}
			}
			record.Snapshot.ObservedAt = record.Snapshot.ObservedAt.Add(2 * time.Second)
			record.FinishedAt = record.Snapshot.ObservedAt
			current := old
			current.UpdatedAt = record.Snapshot.IssueComments[0].CreatedAt.Add(time.Second)
			current.Body = "Status head=" + strings.Repeat("b", 40) + " run=456.\nReady."
			switch mode {
			case "unchanged":
				current.Body = old.Body
			case "prose":
				current.Body += " Changed."
			case "command":
				current.Body += "<!-- coderabbit -->"
			case "removed_command":
				current.Body = "An unrelated current report."
			case "identity":
				current.Author.ID++
			case "new_bot_report", "new_bot_positive", "new_bot_human", "new_bot_posting", "new_bot_unknown", "new_bot_mention":
				current.CreatedAt = record.Snapshot.IssueComments[0].CreatedAt.Add(time.Millisecond)
				current.UpdatedAt = record.Snapshot.ObservedAt
				switch mode {
				case "new_bot_human":
					current.Author.Kind = "User"
				case "new_bot_posting":
					current.Author = record.PostingActor
				case "new_bot_unknown":
					current.Author.Kind = "Other"
				case "new_bot_mention":
					current.Body += "\n<!-- CoDeRaBbIt -->"
				}
			case "after_ack":
				current.UpdatedAt = record.Snapshot.ObservedAt
			}
			record.Snapshot.IssueComments = append(record.Snapshot.IssueComments, current)
			if mode == "positive_five" || mode == "grouped_six" || mode == "new_bot_positive" {
				trigger := record.Snapshot.IssueComments[0].CreatedAt
				record.Snapshot.IssueComments = append(record.Snapshot.IssueComments[:1], record.Snapshot.IssueComments[2:]...)
				record.Snapshot.IssueComments[len(record.Snapshot.IssueComments)-1].UpdatedAt = record.Snapshot.ObservedAt
				record.Snapshot.Reviews = []reviewprovider.HostedReview{{ID: 200, Author: record.ProviderActor, State: "commented", HeadSHA: record.Intent.HeadSHA, SubmittedAt: trigger.Add(time.Second), Body: "**Actionable comments posted: 5**\n\n" + hostedRetainScope(f.f.baseSHA, f.f.headSHA) + "\n\n" + hostedRetainPublicationMarker()}}
				line := int64(7)
				for i := 1; i <= 5; i++ {
					record.Snapshot.ReviewComments = append(record.Snapshot.ReviewComments, reviewprovider.ReviewComment{ID: int64(300 + i), ReviewID: 200, Author: record.ProviderActor, Body: hostedRetainInline(i, "Preserve exact evidence."), Path: "source.go", Line: &line, HeadSHA: record.Intent.HeadSHA, OriginalHeadSHA: record.Intent.HeadSHA, CreatedAt: trigger.Add(time.Second), UpdatedAt: trigger.Add(time.Second)})
				}
			}
			if mode == "grouped_six" {
				record.Snapshot.Reviews[0].Body = strings.Replace(record.Snapshot.Reviews[0].Body, "Actionable comments posted: 5", "Actionable comments posted: 6", 1)
				record.Snapshot.ReviewComments[0].Body += "\n\n---\n\n" + hostedRetainInline(6, "Retain a second independent finding.")
			}
			before := cliAttemptState(t, f.f.store, f.a.ID)
			result, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, record)
			if err != nil {
				t.Fatal(err)
			}
			want := mode == "identifiers" || mode == "unchanged" || mode == "prose" || mode == "after_ack" || mode == "positive_five" || mode == "grouped_six" || mode == "removed_command" || mode == "identity" || mode == "new_bot_report" || mode == "new_bot_positive" || mode == "missing_baseline"
			if result.Complete != want {
				t.Fatalf("complete=%v reason=%s want=%v", result.Complete, result.Reason, want)
			}
			loaded, err := f.captures.Read(t.Context(), f.a.ID, result.Capture)
			if err != nil || !reflect.DeepEqual(loaded, record) || cliAttemptState(t, f.f.store, f.a.ID) != before {
				t.Fatal("source or attempt changed", err)
			}
			if !want {
				if cliCount(t, f.f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, f.a.ID) != 0 {
					t.Fatal("held source credited")
				}
				return
			}
			replay, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, record)
			if err != nil || replay != result || cliCount(t, f.f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, f.a.ID) != 1 {
				t.Fatal("native evidence not once-only", err)
			}
			if mode == "positive_five" || mode == "grouped_six" || mode == "new_bot_positive" {
				evidence, readErr := f.f.engine.ReadReviewEvidence(t.Context(), f.f.scopeWithAccess(t, f.f.reader, false, "read"), result.Receipt.ID)
				want := 5
				if mode == "grouped_six" {
					want = 6
				}
				if readErr != nil || evidence.Capture.Review.ReportedFindings != int64(want) || len(evidence.Capture.Review.Findings) != want || len(evidence.Capture.Hosted.Sources) != want {
					t.Fatal("native positive inventory lost", readErr)
				}
				zero := int64(0)
				if _, err = f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-refresh-premature", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &zero}); err == nil {
					t.Fatal("active finding-bearing capture finalized")
				}
				pending, readErr := f.f.engine.ReadReviewAdjudication(t.Context(), f.f.scope(t, f.f.writer, false), result.Receipt.ID)
				if readErr != nil || pending.Finalized || pending.Revision != 0 || len(pending.Findings) != want {
					t.Fatal("active finding-bearing capture lost pending adjudication", pending, readErr)
				}
				for i, finding := range pending.Findings {
					if finding.Finding != int64(i) || finding.Disposition != "unadjudicated" {
						t.Fatal("active finding-bearing capture lost undecided source finding", pending)
					}
				}
				return
			}
			f.a, err = f.f.engine.Advance(t.Context(), f.f.project, f.a.ID, f.a.Revision, "completed", "synthetic_complete", f.a.ExternalID)
			if err != nil {
				t.Fatal(err)
			}
			automatic, err := f.f.engine.ReadReviewAdjudication(t.Context(), f.f.scope(t, f.f.writer, false), result.Receipt.ID)
			if err != nil || !automatic.Finalized || automatic.Revision != 1 || automatic.FrozenCounts == nil || *automatic.FrozenCounts != (reviewexec.FindingCounts{}) || cliCount(t, f.f.store, "SELECT count(*) FROM review_round_completions") != 0 {
				t.Fatal("settled zero-finding result was not automatically finalized", automatic, err)
			}
			zero := int64(0)
			if _, err = f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-refresh-stale-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &zero}); err == nil {
				t.Fatal("stale pre-settlement revision accepted")
			}
			one := int64(1)
			receipt, err := f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-refresh-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &one})
			if err != nil {
				t.Fatal(err)
			}
			again, err := f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-refresh-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &one})
			confirmed, readErr := f.f.engine.ReadReviewAdjudication(t.Context(), f.f.scope(t, f.f.writer, false), result.Receipt.ID)
			if err != nil || readErr != nil || !reflect.DeepEqual(receipt, again) || !reflect.DeepEqual(confirmed, automatic) {
				t.Fatal("finalization replay changed", err)
			}
		})
	}
}

func TestRetainHostedBotRefreshPendingThenOriginalCompletesOnce(t *testing.T) {
	var old reviewprovider.IssueComment
	f, complete := runtimeStandingFixture(t, func(b *HostedCaptureRecord) {
		old = reviewprovider.IssueComment{ID: 9001, Author: reviewprovider.Author{ID: 9002, Login: "synthetic-status[bot]", Kind: "Bot"}, CreatedAt: b.StartedAt.Add(-time.Hour), UpdatedAt: b.StartedAt.Add(-time.Minute), Body: "Build pending."}
		b.Snapshot.IssueComments = append(b.Snapshot.IssueComments, old)
	}, nil)
	for i := range complete.Snapshot.IssueComments {
		c := &complete.Snapshot.IssueComments[i]
		c.UpdatedAt = c.UpdatedAt.Add(2 * time.Second)
		if i != 1 {
			c.CreatedAt = c.CreatedAt.Add(2 * time.Second)
		}
	}
	complete.Snapshot.ObservedAt = complete.Snapshot.ObservedAt.Add(2 * time.Second)
	complete.FinishedAt = complete.Snapshot.ObservedAt
	current := old
	current.Body = "Build passed."
	current.UpdatedAt = complete.Snapshot.IssueComments[0].CreatedAt.Add(time.Second)
	complete.Snapshot.IssueComments = append(complete.Snapshot.IssueComments, current)
	pending := complete
	pending.Snapshot.IssueComments = []reviewprovider.IssueComment{complete.Snapshot.IssueComments[0], current}
	pending.Snapshot.ObservedAt = complete.Snapshot.ObservedAt.Add(-time.Second)
	pending.FinishedAt = pending.Snapshot.ObservedAt
	before := cliAttemptState(t, f.f.store, f.a.ID)
	first, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, pending)
	if err != nil || first.Complete || first.Reason != "publication_not_proven" || cliAttemptState(t, f.f.store, f.a.ID) != before || cliCount(t, f.f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, f.a.ID) != 0 {
		t.Fatal("qualified pending report looked permanently closed or gained credit", first, err)
	}
	journal, _ := f.f.engine.ReadHostedObservations(t.Context(), f.f.project, f.a.ID)
	again, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, pending)
	after, readErr := f.f.engine.ReadHostedObservations(t.Context(), f.f.project, f.a.ID)
	if err != nil || readErr != nil || again != first || !reflect.DeepEqual(journal, after) {
		t.Fatal("pending replay changed original observation", err, readErr)
	}
	result, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, complete)
	if err != nil || !result.Complete {
		t.Fatal("later original result did not complete", result, err)
	}
	replay, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, complete)
	if err != nil || result != replay || cliCount(t, f.f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, f.a.ID) != 1 {
		t.Fatal("original result counted more than once", err)
	}
	f.a, err = f.f.engine.Advance(t.Context(), f.f.project, f.a.ID, f.a.Revision, "completed", "synthetic_complete", f.a.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	automatic, err := f.f.engine.ReadReviewAdjudication(t.Context(), f.f.scope(t, f.f.writer, false), result.Receipt.ID)
	if err != nil || !automatic.Finalized || automatic.Revision != 1 || automatic.FrozenCounts == nil || *automatic.FrozenCounts != (reviewexec.FindingCounts{}) || cliCount(t, f.f.store, "SELECT count(*) FROM review_round_completions") != 0 {
		t.Fatal("settled original zero-finding result was not automatically finalized", automatic, err)
	}
	zero := int64(0)
	if _, err = f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-pending-stale-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &zero}); err == nil {
		t.Fatal("stale pre-settlement revision accepted")
	}
	one := int64(1)
	receipt, err := f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-pending-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &one})
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := f.f.engine.FinalizeReviewEvidence(t.Context(), f.f.scope(t, f.f.writer, false), "bot-pending-finalize", result.Receipt.ID, reviewexec.FinalizeReviewRequest{ExpectedRevision: &one})
	confirmed, readErr := f.f.engine.ReadReviewAdjudication(t.Context(), f.f.scope(t, f.f.writer, false), result.Receipt.ID)
	if err != nil || readErr != nil || !reflect.DeepEqual(receipt, repeated) || !reflect.DeepEqual(confirmed, automatic) {
		t.Fatal("finalization counted twice", err)
	}
}
