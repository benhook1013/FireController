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
