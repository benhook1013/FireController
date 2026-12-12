package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// notifier coalesces one worker's attention signals into wakes: it waits for a
// burst to settle, holds wakes through quiet hours, spaces wakes by the minimum
// interval and skips workers whose coordination pause is on.
type notifier struct {
	// hostLookup is used only by explicitly enrolled project host streams.
	// It grants no access to the target worker's inbox or write endpoints.
	hostLookup func(context.Context) (client.WakeLocation, error)

	config *Config
	worker *Worker
	now    func() time.Time
	kick   chan struct{}

	mu             sync.Mutex
	messages, jobs int
	// backlog is the unread count found at start; capped means at least that.
	backlog int
	capped  bool
	// lastBacklog/lastCapped describe the wake being delivered now.
	lastBacklog int
	lastCapped  bool
	first, last time.Time
	lastWake    time.Time
	stuckTimer  *time.Timer
}

func newNotifier(config *Config, w *Worker) *notifier {
	return &notifier{config: config, worker: w, now: time.Now, kick: make(chan struct{}, 1)}
}

// signalBacklog records unread messages found at start, so the one start-up
// wake says "waiting" rather than counting them as new.
func (n *notifier) signalBacklog(unread int, capped bool) {
	n.mu.Lock()
	n.backlog, n.capped = unread, capped
	n.mu.Unlock()
	n.signal(0, 0)
}

func (n *notifier) signal(messages, jobs int) {
	n.mu.Lock()
	now := n.now()
	if n.messages+n.jobs+n.backlog == 0 || n.first.IsZero() {
		n.first = now
	}
	n.messages += messages
	n.jobs += jobs
	n.last = now
	n.mu.Unlock()
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

// due reports how long to wait before the pending wake may go out; ok is false
// when nothing is pending.
func (n *notifier) due() (wait time.Duration, ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.messages+n.jobs+n.backlog == 0 {
		return 0, false
	}
	now := n.now()
	settle := time.Duration(n.config.SettleSeconds) * time.Second
	// Wait for quiet, but never hold a steady trickle longer than 3x settle.
	at := n.last.Add(settle)
	if capAt := n.first.Add(3 * settle); capAt.Before(at) {
		at = capAt
	}
	if next := n.lastWake.Add(time.Duration(n.config.MinIntervalSeconds) * time.Second); next.After(at) {
		at = next
	}
	if quiet := n.config.quietUntil(maxTime(at, now)); !quiet.IsZero() {
		at = quiet
	}
	return max(at.Sub(now), 0), true
}

// outstanding reports a signal that has not yet been handed to a wake.
func (n *notifier) outstanding() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.messages+n.jobs+n.backlog != 0
}

func (n *notifier) take() (messages, jobs int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	messages, jobs = n.messages, n.jobs
	n.messages, n.jobs = 0, 0
	n.lastBacklog, n.lastCapped = n.backlog, n.capped
	n.backlog, n.capped = 0, false
	n.lastWake = n.now()
	return
}

func (n *notifier) run(ctx context.Context) {
	for {
		wait, ok := n.due()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-n.kick:
				continue
			}
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-n.kick:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			}
		}
		n.fire(ctx)
	}
}

func (n *notifier) fire(ctx context.Context) {
	w := n.worker
	messages, jobs := n.take()
	var location client.WakeLocation
	var err error
	if n.hostLookup == nil {
		c := w.client.Load()
		if c == nil {
			log.Printf("worker %s: not connected, wake dropped", w.name())
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		pause, pauseErr := c.WorkerPause(readCtx)
		location, err = c.WakeLocation(readCtx)
		cancel()
		if pauseErr == nil && pause.Paused {
			log.Printf("worker %s: paused, wake skipped", w.name())
			return
		}
	}
	if err != nil {
		log.Printf("worker %s: wake location unreadable, wake dropped: %v", w.name(), describe(err))
		return
	}
	n.mu.Lock()
	backlog, capped := n.lastBacklog, n.lastCapped
	n.mu.Unlock()
	text := n.config.wakeText(w, messages, jobs, backlog, capped)
	for attempt, delay := 1, 5*time.Second; attempt <= 3; attempt, delay = attempt+1, delay*4 {
		if n.hostLookup != nil {
			readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			location, err = n.hostLookup(readCtx)
			cancel()
			if err != nil {
				break
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err = deliver(callCtx, n.config, location, text)
		cancel()
		if err == nil || permanent(err) || errors.Is(err, errUnclaimed) || errors.Is(err, errElsewhere) || errors.Is(err, errBusy) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
	switch {
	case errors.Is(err, errBusy):
		// Keep the attention; the next attempt comes after the minimum interval.
		log.Printf("worker %s: wake held: %v", w.name(), err)
		n.signal(messages, jobs)
		if backlog > 0 {
			n.signalBacklog(backlog, capped)
		}
		if location.Kind == "codex" && n.hostLookup == nil {
			n.watchCodex(location.Target)
		}
	case errors.Is(err, errElsewhere):
		log.Printf("worker %s: not woken here: %v", w.name(), err)
	case errors.Is(err, errUnclaimed):
		log.Printf("worker %s: %v", w.name(), err)
	case err != nil:
		log.Printf("worker %s: wake not delivered: %v", w.name(), err)
		if n.hostLookup == nil {
			openProblems.raise(w, "wake_failed", err.Error())
		}
	default:
		log.Printf("worker %s: woke %s %s (%d messages, %d jobs)", w.name(), location.Kind, location.Target, messages, jobs)
		if n.hostLookup == nil {
			openProblems.resolve(w, "wake_failed")
		}
		if location.Kind == "codex" && n.hostLookup == nil {
			n.watchCodex(location.Target)
		}
	}
}

// watchCodex reports a queued Codex wake still waiting after StuckMinutes.
// Codex leaves queued messages waiting after Stop, even across
// reopening, until the next message typed into the chat, and a chat held by
// another Codex process runs them only when that process does. The helper never re-queues or steers: it reports once and
// clears the problem when the wake is taken.
func (n *notifier) watchCodex(thread string) {
	stuckAfter := time.Duration(n.config.StuckMinutes) * time.Minute
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stuckTimer != nil {
		return
	}
	var check func()
	check = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		waiting, err := codexWakeWaiting(ctx, thread)
		cancel()
		n.mu.Lock()
		defer n.mu.Unlock()
		if err == nil && waiting {
			openProblems.raise(n.worker, "wake_stuck", fmt.Sprintf("a wake has waited over %d minutes in Codex chat %s: the chat was stopped or is closed", n.config.StuckMinutes, thread))
			n.stuckTimer = time.AfterFunc(stuckAfter, check)
			return
		}
		if err == nil {
			openProblems.resolve(n.worker, "wake_stuck")
		}
		n.stuckTimer = nil
	}
	n.stuckTimer = time.AfterFunc(stuckAfter, check)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
