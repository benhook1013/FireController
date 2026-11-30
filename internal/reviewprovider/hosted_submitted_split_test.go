package reviewprovider

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func submittedSplitFixture(t *testing.T) (hfFixture, HostedPublicationSnapshot) {
	t.Helper()
	f, baseline := settledSubmissionFixture(t)
	first, latest := f.snapshot.Reviews[0], f.snapshot.Reviews[0]
	older := hfOutside(3, "engine/queue.go", "12-15", "Preserve the first outside finding.")
	newer := hfOutside(4, "engine/work.go", "18-19", "Preserve the new outside finding.")
	body := func(count string, outside string) string {
		outside = strings.Replace(outside, "Some comments are outside the diff and are listed below.", "Some comments are outside the diff and can’t be posted inline due to GitHub limitations.", 1)
		return strings.Replace(externalCurrentSubmission(f.intent.HeadSHA, false), "**Actionable comments posted: 1**", "**Actionable comments posted: "+count+"**\n\n"+outside, 1)
	}
	first.Body = body("4", hfOutsideCategory(1, older))
	latest.Body = body("2", hfOutsideCategory(2, newer, older))
	latest.ID = first.ID + 1
	latest.SubmittedAt = first.SubmittedAt.Add(2 * time.Second)
	// Invert input order to prove attribution follows submission, never list order.
	f.snapshot.Reviews = []HostedReview{latest, first}
	return f, baseline
}

func TestHostedSubmittedSplitSettlesOnlyWithOriginalBaseline(t *testing.T) {
	f, baseline := submittedSplitFixture(t)
	before, _ := json.Marshal(f.snapshot)
	if got := f.extract(t); got.Complete || got.Reason != "hosted_finished_inventory_unproven" {
		t.Fatal("post-submission updates must require the original baseline", got.Reason)
	}
	got, err := ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
	p := got.Publication
	if err != nil || !got.Complete || p.SubmittedReview == nil || p.SubmittedReview.ProviderRunID != submittedTestRun ||
		p.SubmittedReview.Acknowledgement.ID != f.snapshot.IssueComments[1].ID || !p.FinishedAt.Equal(f.snapshot.IssueComments[1].UpdatedAt) ||
		p.PublicationID != "" || p.ProviderAttemptID != "" || len(got.Findings) != 4 || len(p.Roots) != 2 {
		t.Fatalf("positive cohort stayed held or lost evidence: %s, findings=%d, error=%v", got.Reason, len(got.Findings), err)
	}
	if want := []HostedReview{f.snapshot.Reviews[1], f.snapshot.Reviews[0]}; !reflect.DeepEqual(p.Batches, want) {
		t.Fatal("the original submitted identities or bodies changed")
	}
	for i, finding := range got.Findings {
		wantBatch := p.Batches[0]
		if i == 3 {
			wantBatch = p.Batches[1]
		}
		if finding.ReviewID != wantBatch.ID || (i < 2) != (finding.Kind == "inline") ||
			i >= 2 && !strings.Contains(wantBatch.Body, finding.Detail) {
			t.Fatal("a finding lost its original source")
		}
	}
	if base, proven := ResolveHostedComparison(p, f.intent.HeadSHA, strings.Repeat("b", 40), strings.Repeat("c", 40)); !proven || base != strings.Repeat("b", 40) {
		t.Fatal("the two submitted records failed exact comparison proof")
	}
	after, _ := json.Marshal(f.snapshot)
	if string(before) != string(after) {
		t.Fatal("extracting split inventory mutated the capture")
	}
}

func TestHostedSubmittedSplitCountUsesAtomicInlineFindings(t *testing.T) {
	f, baseline := submittedSplitFixture(t)
	f.snapshot.ReviewComments[0].Body = hfGroupInline(f.snapshot.ReviewComments[0].Body, "\n\n"+hfInline(5))
	got, err := ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
	if err != nil || got.Complete {
		t.Fatal("matching the number of root comments cannot prove a smaller atomic count")
	}
	latest := &f.snapshot.Reviews[0]
	latest.Body = strings.Replace(latest.Body, "Actionable comments posted: 2", "Actionable comments posted: 3", 1)
	got, err = ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
	if err != nil || !got.Complete || len(got.Publication.Roots) != 2 || len(got.Findings) != 5 || got.Findings[0].CommentID != got.Findings[1].CommentID {
		t.Fatalf("grouped inline findings lost their source identities: %s, error=%v", got.Reason, err)
	}
}

func TestHostedSubmittedSplitWithProvenHistoricalAnnotations(t *testing.T) {
	for _, mode := range []string{"proven", "unproven", "late", "missing baseline"} {
		t.Run(mode, func(t *testing.T) {
			f, baseline := submittedSplitFixture(t)
			oldSource, oldBaseline := positiveAnnotationFixture(t)
			baseline.Reviews = oldBaseline.Reviews
			baseline.ReviewComments = oldBaseline.ReviewComments
			f.snapshot.Reviews = append(f.snapshot.Reviews, oldSource.snapshot.Reviews[1])
			updatedRoot := oldSource.snapshot.ReviewComments[len(oldSource.snapshot.ReviewComments)-1]
			switch mode {
			case "unproven":
				updatedRoot.Body += "\nUnknown change"
			case "late":
				updatedRoot.UpdatedAt = f.snapshot.ObservedAt
			case "missing baseline":
				baseline.ReviewComments = []ReviewComment{}
			}
			f.snapshot.ReviewComments = append(f.snapshot.ReviewComments, updatedRoot)
			got, err := ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
			if err != nil || got.Complete != (mode == "proven") {
				t.Fatalf("annotation disposition changed: %s, error=%v", got.Reason, err)
			}
			if got.Complete && len(got.Findings) != 4 {
				t.Fatal("historical annotation counted as a new finding")
			}
		})
	}
}

func TestHostedSubmittedSplitRefusesConflictingEvidence(t *testing.T) {
	for _, mode := range []string{"clone", "other run", "different selected scope", "changed item", "changed item trailer", "wrong last count", "latest has root", "same time", "late root", "preexisting latest", "missing revision"} {
		t.Run(mode, func(t *testing.T) {
			f, baseline := submittedSplitFixture(t)
			latest, first := &f.snapshot.Reviews[0], &f.snapshot.Reviews[1]
			switch mode {
			case "clone":
				latest.Body = first.Body
			case "other run":
				latest.Body = strings.ReplaceAll(latest.Body, submittedTestRun, "44444444-4444-4444-8444-444444444445")
			case "different selected scope":
				latest.Body = strings.Replace(latest.Body, "* `engine/work.go`", "* `engine/other.go`", 1)
			case "changed item":
				latest.Body = strings.Replace(latest.Body, "Preserve the first outside finding.", "Replaced finding.", 1)
			case "changed item trailer":
				latest.Body = strings.ReplaceAll(latest.Body, "_Source: Path instructions_", "_Source: New instructions_")
			case "wrong last count":
				latest.Body = strings.Replace(latest.Body, "Actionable comments posted: 2", "Actionable comments posted: 3", 1)
			case "latest has root":
				f.snapshot.ReviewComments[1].ReviewID = latest.ID
			case "same time":
				latest.SubmittedAt = first.SubmittedAt
			case "late root":
				f.snapshot.ReviewComments[0].UpdatedAt = f.snapshot.IssueComments[1].UpdatedAt
			case "preexisting latest":
				old := *latest
				old.SubmittedAt = baseline.ObservedAt
				baseline.Reviews = append(baseline.Reviews, old)
			case "missing revision":
				f.snapshot.Reviews = f.snapshot.Reviews[1:]
			}
			got, err := ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
			if err != nil || got.Complete {
				t.Fatalf("conflicting cohort result: complete=%v, reason=%s, error=%v", got.Complete, got.Reason, err)
			}
		})
	}
}
