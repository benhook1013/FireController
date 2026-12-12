package reviewexec

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
)

// Webhook deliveries used to wait for one of the two hint slots inside the
// HTTP request. During a CI run dozens of check deliveries arrive at once, a
// delivery that could not get a slot before GitHub gave up was answered 503,
// and GitHub does not redeliver: about 8% of deliveries were lost on 11 Dec
// 2026 and their PRs waited for the 15-minute fallback poll. Deliveries are now
// accepted at once into a bounded local queue that merges identical hints;
// the queue's workers run the same admission (HintGitHub) in the background.

// At most this many distinct hints wait; identical hints merge into one.
const webhookHintQueueLimit = 1024

// Each queued hint gets this long for its admission.
const webhookHintAdmissionBudget = 30 * time.Second

type webhookHintQueue struct {
	mu      sync.Mutex
	pending []githubhook.Hint
	index   map[string]int
	workers int
	idle    sync.WaitGroup
}

// webhookHintKey identifies hints whose admission is identical. Started is
// left out: merged hints keep Started only if every merged delivery had it.
func webhookHintKey(h githubhook.Hint) string {
	pulls := slices.Clone(h.PullNumbers)
	slices.Sort(pulls)
	return fmt.Sprint(h.RepositoryID, h.Metadata, h.CI, h.HeadSHA, h.BaseRef, h.BranchRef, pulls, h.CheckName, h.Progress)
}

// QueueGitHubHint accepts a webhook hint without waiting for its admission.
// It refuses only when the queue is full of distinct hints.
func (e *Engine) QueueGitHubHint(ctx context.Context, hint githubhook.Hint) error {
	if ctx == nil || e == nil || e.store == nil {
		return invalid()
	}
	if hint.RepositoryID <= 0 || !hint.Metadata && !hint.CI || len(hint.PullNumbers) > 100 || hint.HeadSHA != "" && !sha.MatchString(hint.HeadSHA) {
		return nil
	}
	q := &e.webhookHints
	key := webhookHintKey(hint)
	q.mu.Lock()
	if i, ok := q.index[key]; ok {
		q.pending[i].Started = q.pending[i].Started && hint.Started
		q.mu.Unlock()
		return nil
	}
	if len(q.pending) >= webhookHintQueueLimit {
		q.mu.Unlock()
		return lifecycleHintUnavailable()
	}
	if q.index == nil {
		q.index = map[string]int{}
	}
	hint.PullNumbers = slices.Clone(hint.PullNumbers)
	q.index[key] = len(q.pending)
	q.pending = append(q.pending, hint)
	q.idle.Add(1)
	start := q.workers < cap(webhookHintSlots)
	if start {
		q.workers++
	}
	q.mu.Unlock()
	if start {
		go e.runWebhookHints()
	}
	return nil
}

// runWebhookHints admits queued hints in arrival order until none wait.
func (e *Engine) runWebhookHints() {
	q := &e.webhookHints
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.workers--
			q.mu.Unlock()
			return
		}
		hint := q.pending[0]
		q.pending[0] = githubhook.Hint{}
		q.pending = q.pending[1:]
		clear(q.index)
		for i, h := range q.pending {
			q.index[webhookHintKey(h)] = i
		}
		q.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), webhookHintAdmissionBudget)
		if err := e.HintGitHub(ctx, hint); err != nil {
			slog.Warn("GitHub webhook hint was not admitted", "repository_id", hint.RepositoryID, "error", err)
		}
		cancel()
		q.idle.Done()
	}
}

// waitWebhookHints waits until every queued hint was admitted or dropped.
func (e *Engine) waitWebhookHints() { e.webhookHints.idle.Wait() }
