package reviewprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// pullBaseResyncSpacing bounds repeated same-base writes for one exact
// child/parent pair. A write that GitHub did not act on is not retried until
// the spacing passes, so a held lane polling every few seconds costs one
// compare read per pair and at most one write per spacing.
const pullBaseResyncSpacing = 15 * time.Minute

type pullBaseResyncMemo struct {
	mu       sync.Mutex
	contains map[string]bool
	written  map[string]time.Time
}

var pullBaseResyncs = &pullBaseResyncMemo{contains: map[string]bool{}, written: map[string]time.Time{}}

type githubCompare struct {
	Status   string `json:"status,required"`
	BehindBy int64  `json:"behind_by,required"`
}

// ContainsCommit reports whether head already contains ancestor. The answer
// for two exact commit IDs never changes, so it is remembered for the process.
func (g *GitHub) ContainsCommit(ctx context.Context, repository, ancestor, head string) (bool, error) {
	if !validRepositorySelector(repository) || !validSHA(ancestor) || !validSHA(head) {
		return false, invalidSelector()
	}
	if ancestor == head {
		return true, nil
	}
	key := repository + "\x00" + ancestor + "\x00" + head
	pullBaseResyncs.mu.Lock()
	known, ok := pullBaseResyncs.contains[key]
	pullBaseResyncs.mu.Unlock()
	if ok {
		return known, nil
	}
	// One commit per page keeps the body small; status and behind_by do not
	// depend on the page.
	var raw githubCompare
	if err := g.getJSON(ctx, "/repos/"+repository+"/compare/"+ancestor+"..."+head, url.Values{"per_page": {"1"}}, &raw); err != nil {
		return false, err
	}
	if raw.BehindBy < 0 || raw.Status == "" {
		return false, invalidResponse(false, http.StatusOK)
	}
	contains := raw.BehindBy == 0 && (raw.Status == "ahead" || raw.Status == "identical")
	pullBaseResyncs.mu.Lock()
	if len(pullBaseResyncs.contains) >= 4096 {
		clear(pullBaseResyncs.contains)
	}
	pullBaseResyncs.contains[key] = contains
	pullBaseResyncs.mu.Unlock()
	return contains, nil
}

// ResyncPullBase sets an open PR's base to the branch it already targets.
// GitHub can keep an old base commit on a PR whose head was pushed just before
// its base branch moved; reapplying the same branch makes GitHub recompute it.
// No commit, branch or target changes, and no CI runs. It returns the PR
// GitHub reports after the write and false, with no write, when the same pair
// was already written within pullBaseResyncSpacing.
func (g *GitHub) ResyncPullBase(ctx context.Context, repository string, number int64, baseRef, head, parentHead string) (Pull, bool, error) {
	if !validRepositorySelector(repository) || !validPullNumber(number) || !validRequiredBranch(baseRef) || !validSHA(head) || !validSHA(parentHead) {
		return Pull{}, false, invalidSelector()
	}
	key := repository + "#" + strconv.FormatInt(number, 10) + "\x00" + head + "\x00" + parentHead
	now := time.Now()
	pullBaseResyncs.mu.Lock()
	if last, ok := pullBaseResyncs.written[key]; ok && now.Sub(last) < pullBaseResyncSpacing {
		pullBaseResyncs.mu.Unlock()
		return Pull{}, false, nil
	}
	for k, at := range pullBaseResyncs.written {
		if now.Sub(at) >= pullBaseResyncSpacing {
			delete(pullBaseResyncs.written, k)
		}
	}
	pullBaseResyncs.written[key] = now
	pullBaseResyncs.mu.Unlock()
	encoded, err := json.Marshal(struct {
		Base string `json:"base"`
	}{Base: baseRef})
	if err != nil {
		return Pull{}, false, invalidSelector()
	}
	var raw githubPull
	if err := g.requestJSON(ctx, http.MethodPatch, "/repos/"+repository+"/pulls/"+strconv.FormatInt(number, 10), nil, encoded, http.StatusOK, &raw); err != nil {
		return Pull{}, false, err
	}
	pull, err := normalizePull(raw, number)
	if err != nil {
		return Pull{}, false, invalidResponse(true, http.StatusOK)
	}
	return pull, true, nil
}
