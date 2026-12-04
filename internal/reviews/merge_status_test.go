package reviews

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestMergeStatusReflectsGitHubIndependentlyOfRequiredCI(t *testing.T) {
	for _, ci := range []string{"success", "not_required", "pending", "failure", "unknown"} {
		for _, conflict := range []string{"mergeable", "conflicting", "unknown"} {
			for _, native := range []struct{ github, state, reason string }{
				{"CLEAN", "ready", "github_clean"}, {"BLOCKED", "blocked", "github_blocked"},
				{"BEHIND", "blocked", "github_behind"}, {"DIRTY", "blocked", "github_dirty"},
				{"DRAFT", "blocked", "github_draft"}, {"UNSTABLE", "pending", "github_unstable"},
				{"HAS_HOOKS", "pending", "github_has_hooks"}, {"UNKNOWN", "unknown", "merge_state_unknown"},
				{"", "unknown", "merge_state_unknown"},
			} {
				got := mergeStatus(PullSummary{State: "open", CIState: ci, Mergeability: conflict, mergeStateStatus: native.github})
				if got == nil || got.State != native.state || got.Reason != native.reason {
					t.Fatalf("CI=%s conflicts=%s GitHub=%s got=%+v want=%s/%s", ci, conflict, native.github, got, native.state, native.reason)
				}
			}
		}
	}
	p := PullSummary{State: "open", CIState: "unknown", mergeStateStatus: "CLEAN"}
	draft := true
	p.IsDraft = &draft
	if got := mergeStatus(p); got.State != "blocked" || got.Reason != "draft" {
		t.Fatal(got)
	}
	p.IsDraft = nil
	p.State = "unknown"
	if got := mergeStatus(p); got.State != "unknown" || got.Reason != "pull_state_unknown" {
		t.Fatal("unknown lifecycle gained eligibility", got)
	}
	for _, state := range []string{"merged", "closed"} {
		p.State = state
		if mergeStatus(p) != nil {
			t.Fatal("terminal PR retained current merge claim")
		}
	}
}

func TestMergeStatusProjectionIsExplicitPinnedAndReadOnly(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	p.State = "open"
	p.CIState = "unknown"
	p.Mergeability = "mergeable"
	p.MergeStateStatus = "CLEAN"
	old := f.observe(t, reviewRequest(0, []PullInput{p}), "merge-start")["id"].(string)
	for _, route := range []string{"/queue", "/queue?view=recent", "/pulls/1"} {
		body := nativeRead(t, f, route, &json.RawMessage{})
		if bytes.Contains(body, []byte("merge_status")) || bytes.Contains(body, []byte("merge_state_status")) {
			t.Fatal("default response changed agent contract", route)
		}
		separator := "?"
		if strings.Contains(route, "?") {
			separator = "&"
		}
		var value map[string]any
		nativeRead(t, f, route+separator+"include_merge_status=true", &value)
		var pull map[string]any
		if route == "/pulls/1" {
			pull = value["pull"].(map[string]any)
		} else {
			pull = value["items"].([]any)[0].(map[string]any)
		}
		if pull["merge_status"].(map[string]any)["state"] != "ready" {
			t.Fatal(value)
		}
	}
	publishMergeState := func(ci, state string) {
		t.Helper()
		pins := sourcePins(t, f, 1)
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-test"}, 701, pins, []SourceStatus{{Pull: sourcePull(1, p.Title), CIState: ci, Mergeability: "mergeable", MergeStateStatus: state}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	publishMergeState("failure", "BLOCKED")
	var current PullResponse
	nativeRead(t, f, "/pulls/1?include_merge_status=true", &current)
	if current.Pull.MergeStatus.State != "blocked" || current.Pull.MergeStatus.Reason != "github_blocked" {
		t.Fatal(current.Pull.MergeStatus)
	}
	var pinned PullResponse
	nativeRead(t, f, "/pulls/1?snapshot="+old+"&include_merge_status=true", &pinned)
	if pinned.Pull.MergeStatus.State != "ready" {
		t.Fatal("historical facts changed", pinned.Pull.MergeStatus)
	}
	for _, route := range []string{"/queue?include_merge_status=false", "/queue?include_merge_status=true&include_merge_status=true", "/pulls/1?include_merge_status=1"} {
		w := f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews"+route, f.readToken, "", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatal("invalid projection selector accepted", w.Code)
		}
	}
	// A base move cannot carry a formerly clear merge gate to a different comparison.
	publishMergeState("success", "CLEAN")
	nativeRead(t, f, "/pulls/1?include_merge_status=true", &current)
	if current.Pull.HeadSHA != p.HeadSHA || current.Pull.BaseRef != p.BaseRef || current.Pull.BaseSHA != p.BaseSHA ||
		current.Pull.MergeStatus == nil || current.Pull.MergeStatus.State != "ready" || current.Pull.MergeStatus.Reason != "github_clean" {
		t.Fatalf("current comparison was not CLEAN before the base move: %+v, merge status %+v", current.Pull, current.Pull.MergeStatus)
	}

	moved := sourcePull(1, p.Title)
	moved.BaseSHA = strings.Repeat("c", 40)
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), moved, "success", "mergeable"); err != nil {
		t.Fatal(err)
	}
	var postMove PullResponse
	nativeRead(t, f, "/pulls/1?include_merge_status=true", &postMove)
	if postMove.Pull.HeadSHA != p.HeadSHA || postMove.Pull.BaseRef != p.BaseRef || postMove.Pull.BaseSHA != moved.BaseSHA ||
		postMove.Pull.MergeStatus == nil || postMove.Pull.MergeStatus.State != "unknown" || postMove.Pull.MergeStatus.Reason != "merge_state_unknown" {
		t.Fatalf("new comparison retained the previous merge status: %+v, merge status %+v", postMove.Pull, postMove.Pull.MergeStatus)
	}
}

func TestCINotRequiredStoredDistinctAndComparisonReset(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	p.State = "open"
	p.CIState = "not_required"
	f.observe(t, reviewRequest(0, []PullInput{p}), "not-required-import")
	if got := metadataRead(t, f, 1, "").Pull; got.CIState != "not_required" {
		t.Fatal("not-required observation lost", got.CIState)
	}
	metadata := sourcePull(1, p.Title)
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), metadata, "unknown", "unknown"); err != nil {
		t.Fatal(err)
	}
	if got := metadataRead(t, f, 1, "").Pull; got.CIState != "unknown" {
		t.Fatal("unknown became not-required", got.CIState)
	}
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), metadata, "not_required", "mergeable"); err != nil {
		t.Fatal(err)
	}
	old := metadataRead(t, f, 1, "")
	if old.Pull.CIState != "not_required" {
		t.Fatal("not-required source status lost", old.Pull.CIState)
	}
	for _, change := range []func(*PullInput){
		func(p *PullInput) { p.HeadSHA = strings.Repeat("c", 40) },
		func(p *PullInput) { p.BaseSHA = strings.Repeat("d", 40) },
		func(p *PullInput) { p.BaseRef = "develop" },
	} {
		if _, err := publishStatus(t, f, sourcePins(t, f, 1), metadata, "not_required", "mergeable"); err != nil {
			t.Fatal(err)
		}
		change(&metadata)
		if _, err := publishStatus(t, f, sourcePins(t, f, 1), metadata, "", "unknown"); err != nil {
			t.Fatal(err)
		}
		if got := metadataRead(t, f, 1, "").Pull; got.CIState != "unknown" {
			t.Fatal("comparison movement retained old CI", got.CIState)
		}
	}
}

func TestCINotRequiredQueueAndTransferAdmission(t *testing.T) {
	for _, state := range []string{"not_required", "unknown", "optional", "NOT_REQUIRED"} {
		t.Run(state, func(t *testing.T) {
			want := state == "not_required" || state == "unknown"
			pull := nativePull(1)
			pull.CIState = state
			edit := queueEditRequest(0, []QueuePullInput{{Number: 1, Title: pull.Title, State: pull.State, CIState: state, Mergeability: pull.Mergeability}}, nil)
			if err := validateQueueEdit(&edit); (err == nil) != want {
				t.Fatal("queue edit CI enum", err)
			}
			transfer := transferRequest(0, TransferGroup{Source: "synthetic-ci", Pulls: []PullInput{pull}})
			if _, err := normalizeTransfer(&transfer); (err == nil) != want {
				t.Fatal("canonical transfer CI enum", err)
			}
		})
	}
}
