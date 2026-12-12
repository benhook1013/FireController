package reviewruntime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestHostedProcessingIsRetainedWhileActiveWithoutFinalCredit(t *testing.T) {
	var old reviewprovider.IssueComment
	f, record := runtimeStandingFixture(t, func(b *HostedCaptureRecord) {
		old = reviewprovider.IssueComment{ID: 501, Body: "Previous synthetic standing summary.", Author: b.ProviderActor, CreatedAt: b.StartedAt.Add(-time.Hour), UpdatedAt: b.StartedAt.Add(-time.Minute)}
		b.Snapshot.IssueComments = append(b.Snapshot.IssueComments, old)
	}, nil)
	body := runtimeStandingBody(f.f.baseSHA, f.f.headSHA)
	body = body[strings.Index(body, "<details>"):strings.Index(body, "<!-- recent_review_end -->")]
	body = strings.Replace(body, "ℹ️ Recent review info", "ℹ️ Review info", 1)
	record.Snapshot.IssueComments[1].Body = "<!-- This is an auto-generated comment: review in progress by coderabbit.ai -->\n> [!NOTE]\n>\n> Currently processing new changes in this PR. This may take a few minutes, please wait...\n" + body + "<!-- end of auto-generated comment: review in progress by coderabbit.ai -->"
	record.Snapshot.IssueComments[1].CreatedAt = old.CreatedAt
	record.Snapshot.IssueComments = record.Snapshot.IssueComments[:2]
	baseline, reason, err := loadHostedStandingBaseline(t.Context(), f.captures, f.f.engine, f.a, record)
	if err != nil || reason != "" {
		t.Fatal("baseline", reason, err)
	}
	parsed, err := reviewprovider.ExtractHostedProcessing(record.Snapshot, baseline.Snapshot, record.Intent, record.PostingActor, record.ProviderActor, record.EarliestPosting)
	if err != nil || parsed == nil {
		t.Fatalf("synthetic processing did not parse: %v; baseline %s trigger %s", err, baseline.Snapshot.ObservedAt, record.Snapshot.IssueComments[0].CreatedAt)
	}
	before := cliAttemptState(t, f.f.store, f.a.ID)
	result, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, record)
	if err != nil || result.Complete {
		t.Fatal("processing changed final evidence", result, err)
	}
	var raw string
	if err := f.f.store.DB().QueryRow(`SELECT body_json FROM review_activity_evidence WHERE attempt_id=?`, f.a.ID).Scan(&raw); err != nil {
		t.Fatal("processing observation missing during active attempt", err)
	}
	var evidence reviewexec.ActivityEvidence
	if json.Unmarshal([]byte(raw), &evidence) != nil || evidence.Kind != "hosted_processing_observed" || evidence.SourceCommentID != 501 || evidence.ProviderRunID != runtimeStandingRun || evidence.TriggerID != "100" || evidence.ObservedAt != record.Snapshot.ObservedAt.Format(time.RFC3339Nano) || evidence.CommentUpdatedAt != record.Snapshot.IssueComments[1].UpdatedAt.Format(time.RFC3339Nano) || evidence.ProcessStartedAt != "" {
		t.Fatal("invalid processing evidence", raw)
	}
	if _, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, record); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.f.store.DB().QueryRow(`SELECT count(*) FROM review_activity_evidence WHERE attempt_id=?`, f.a.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("repeated poll created duplicate", count, err)
	}
	if before != cliAttemptState(t, f.f.store, f.a.ID) {
		t.Fatal("diagnostic changed scheduler attempt")
	}
}

type checkOnlyReader struct {
	HostedRecoveryReader
	activity reviewprovider.HostedActivity
}

func (r checkOnlyReader) ObserveHostedCheck(context.Context, string, string) (reviewprovider.HostedActivity, error) {
	return r.activity, nil
}

// The CodeRabbit check run shows an active review even when the progress
// comment cannot be parsed; a parsed comment later adds the provider run ID.
func TestHostedCheckRunShowsActiveReviewAndYieldsToProcessingComment(t *testing.T) {
	var old reviewprovider.IssueComment
	f, record := runtimeStandingFixture(t, func(b *HostedCaptureRecord) {
		old = reviewprovider.IssueComment{ID: 501, Body: "Previous synthetic standing summary.", Author: b.ProviderActor, CreatedAt: b.StartedAt.Add(-time.Hour), UpdatedAt: b.StartedAt.Add(-time.Minute)}
		b.Snapshot.IssueComments = append(b.Snapshot.IssueComments, old)
	}, nil)
	triggerComment := record.Snapshot.IssueComments[0]
	trigger := reviewprovider.HostedTriggerRecovery{State: "adopted", CommentID: triggerComment.ID, CreatedAt: triggerComment.CreatedAt}
	read := func() (reviewexec.ActivityEvidence, bool) {
		var raw string
		if err := f.f.store.DB().QueryRow(`SELECT body_json FROM review_activity_evidence WHERE attempt_id=?`, f.a.ID).Scan(&raw); err != nil {
			return reviewexec.ActivityEvidence{}, false
		}
		var v reviewexec.ActivityEvidence
		if json.Unmarshal([]byte(raw), &v) != nil {
			t.Fatal(raw)
		}
		return v, true
	}
	now := time.Now().UTC()
	check := func(started time.Time, state string) checkOnlyReader {
		return checkOnlyReader{activity: reviewprovider.HostedActivity{State: state, SourceID: 77, StartedAt: started, ObservedAt: now}}
	}
	before := cliAttemptState(t, f.f.store, f.a.ID)
	recordHostedCheck(t.Context(), check(trigger.CreatedAt.Add(-time.Second), "active"), f.f.engine, f.a.ProjectID, f.a, "synthetic/project", trigger)
	recordHostedCheck(t.Context(), check(now, "idle"), f.f.engine, f.a.ProjectID, f.a, "synthetic/project", trigger)
	if _, found := read(); found {
		t.Fatal("an earlier or finished check run counted as this request's review")
	}
	started := now // the fixture's trigger is the current second
	recordHostedCheck(t.Context(), check(started, "active"), f.f.engine, f.a.ProjectID, f.a, "synthetic/project", trigger)
	got, found := read()
	if !found || got.Kind != "hosted_check_observed" || got.CheckRunID != 77 || got.CheckStartedAt != started.UTC().Format(time.RFC3339Nano) || got.TriggerID != "100" || got.ProviderRunID != "" {
		t.Fatalf("check run evidence missing or wrong: %+v", got)
	}
	if before != cliAttemptState(t, f.f.store, f.a.ID) {
		t.Fatal("check evidence changed scheduler attempt")
	}

	body := runtimeStandingBody(f.f.baseSHA, f.f.headSHA)
	body = body[strings.Index(body, "<details>"):strings.Index(body, "<!-- recent_review_end -->")]
	body = strings.Replace(body, "ℹ️ Recent review info", "ℹ️ Review info", 1)
	record.Snapshot.IssueComments[1].Body = "<!-- This is an auto-generated comment: review in progress by coderabbit.ai -->\n> [!NOTE]\n>\n> Currently processing new changes in this PR. This may take a few minutes, please wait...\n" + body + "<!-- end of auto-generated comment: review in progress by coderabbit.ai -->"
	record.Snapshot.IssueComments[1].CreatedAt = old.CreatedAt
	record.Snapshot.IssueComments = record.Snapshot.IssueComments[:2]
	if _, err := RetainHosted(t.Context(), f.captures, f.f.engine, f.a, record); err != nil {
		t.Fatal(err)
	}
	if got, _ = read(); got.Kind != "hosted_processing_observed" || got.ProviderRunID != runtimeStandingRun {
		t.Fatalf("processing comment did not add the run ID: %+v", got)
	}
	recordHostedCheck(t.Context(), check(started, "active"), f.f.engine, f.a.ProjectID, f.a, "synthetic/project", trigger)
	if got, _ = read(); got.Kind != "hosted_processing_observed" {
		t.Fatalf("check run replaced the richer processing signal: %+v", got)
	}
}
