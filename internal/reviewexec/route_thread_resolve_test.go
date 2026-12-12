package reviewexec

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

type countingThreadResolver struct {
	TargetReader
	calls atomic.Int64
}

func (r *countingThreadResolver) ResolveCommentThread(context.Context, string, int64, int64, string) (bool, error) {
	r.calls.Add(1)
	return true, nil
}

// A routed finding without a GitHub conversation (CLI or summary source)
// writes nothing, and the start sweep reads active routes on open PRs.
func TestRoutedThreadSweepSkipsFindingsWithoutConversation(t *testing.T) {
	f, _, evidence := routeFixture(t, 2)
	resolver := &countingThreadResolver{}
	f.e.setRouteThreadReaders(map[string]TargetReader{"test-capability": resolver})
	routeCreate(t, f, evidence, "route-thread", routeRequest(0, 0, 4))
	if got := f.e.ResolveRoutedThreads(t.Context()); got != 1 {
		t.Fatalf("swept %d routes, want 1", got)
	}
	if resolver.calls.Load() != 0 {
		t.Fatal("a CLI finding has no GitHub conversation to resolve")
	}
}

func TestRoutedThreadReplyNamesTarget(t *testing.T) {
	if got := routedThreadReply("review_route_1", 4, "Account owner fixes it"); !strings.Contains(got, "to #4 (route review_route_1)") || !strings.HasSuffix(got, "Reason: Account owner fixes it") {
		t.Fatal(got)
	}
	if got := routedThreadReply("review_route_2", 0, strings.Repeat("x", 1200)); !strings.Contains(got, "FireController (route review_route_2)") || len(got) > 1200 {
		t.Fatal(len(got))
	}
}

// Fixed, rejected and deferred inline Hosted findings get their GitHub
// conversation resolved like routed ones; only inline sources have one
// (#168, 12 Dec 2026: conversation resolution blocked an armed merge).
func TestFindingThreadsResolveOnlyInlineConversations(t *testing.T) {
	h, _, _ := hostedEvidenceMetadataFixture()
	got := inlineThreadComments(h, []int64{0, 1, 2, 7, -1})
	if len(got) != 1 || got[0] != 301 {
		t.Fatal(got)
	}
	if len(inlineThreadComments(nil, []int64{0})) != 0 {
		t.Fatal("CLI evidence has no conversation")
	}
}

func TestFindingThreadRepliesNameTheOutcome(t *testing.T) {
	sha := strings.Repeat("a", 40)
	if got := fixedThreadReply(sha, "Anchored the key check."); !strings.HasPrefix(got, "Fixed in "+sha) || !strings.HasSuffix(got, "Anchored the key check.") {
		t.Fatal(got)
	}
	if got := decidedThreadReply("rejected", "Out of scope"); !strings.HasPrefix(got, "Rejected in FireController") || !strings.HasSuffix(got, "Reason: Out of scope") {
		t.Fatal(got)
	}
	if got := decidedThreadReply("deferred", strings.Repeat("x", 1500)); !strings.HasPrefix(got, "Deferred in FireController") || len(got) > 1200 {
		t.Fatal(len(got))
	}
}

// A CLI finding's fix and rejection write nothing to GitHub.
func TestFindingThreadsSkipCLIEvidence(t *testing.T) {
	f, _, evidence := routeFixture(t, 2)
	resolver := &countingThreadResolver{}
	f.e.setRouteThreadReaders(map[string]TargetReader{"test-capability": resolver})
	f.e.resolveFindingThreads(attemptProject, evidence, map[int64]string{0: fixedThreadReply(strings.Repeat("b", 40), "proof"), 1: decidedThreadReply("rejected", "no")})
	if resolver.calls.Load() != 0 {
		t.Fatal("a CLI finding has no GitHub conversation to resolve")
	}
}
