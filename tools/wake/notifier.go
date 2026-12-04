package main

import (
	"context"
	"log"
	"sync"
	"time"
)

// notifier coalesces one worker's attention signals into wakes: it waits for a
// burst to settle, holds wakes through quiet hours, spaces wakes by the minimum
// interval and skips workers whose coordination pause is on.
type notifier struct {
	config *Config
	worker *Worker
	now    func() time.Time
	kick   chan struct{}

	mu             sync.Mutex
	messages, jobs int
	first, last    time.Time
	lastWake       time.Time
}

func newNotifier(config *Config, w *Worker) *notifier {
	return &notifier{config: config, worker: w, now: time.Now, kick: make(chan struct{}, 1)}
}

func (n *notifier) signal(messages, jobs int) {
	n.mu.Lock()
	now := n.now()
	if n.messages+n.jobs == 0 {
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
	if n.messages+n.jobs == 0 {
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

func (n *notifier) take() (messages, jobs int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	messages, jobs = n.messages, n.jobs
	n.messages, n.jobs = 0, 0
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
	if paused, known := n.paused(ctx); paused {
		n.take()
		log.Printf("worker %s: paused, wake skipped", w.Name)
		return
	} else if !known {
		log.Printf("worker %s: pause state unknown, waking anyway", w.Name)
	}
	messages, jobs := n.take()
	text := n.config.wakeText(w, messages, jobs)
	var err error
	for attempt, delay := 1, 5*time.Second; attempt <= 3; attempt, delay = attempt+1, delay*4 {
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err = deliver(callCtx, w, text)
		cancel()
		if err == nil || permanent(err) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
	if err != nil {
		log.Printf("worker %s: wake not delivered: %v", w.Name, err)
		return
	}
	log.Printf("worker %s: woke (%d messages, %d jobs)", w.Name, messages, jobs)
}

func (n *notifier) paused(ctx context.Context) (paused, known bool) {
	c := n.worker.client.Load()
	if c == nil {
		return false, false
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	state, err := c.WorkerPause(callCtx)
	if err != nil {
		return false, false
	}
	return state.Paused, true
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
