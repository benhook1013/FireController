package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

// problems keeps at most one open problem per worker and kind and reports it
// to FireController's instance health issues (one open issue per worker and
// kind there too), so a failing or stuck wake is reported once and closed when
// a wake succeeds again. Kinds: wake_failed (delivery refused or errored) and
// wake_stuck (a queued Codex wake not taken within stuck_minutes, as after
// Stop).
type problems struct {
	mu     sync.Mutex
	open   map[string]bool
	synced map[string]bool
}

var openProblems = &problems{open: map[string]bool{}, synced: map[string]bool{}}

func (p *problems) raise(w *Worker, kind, detail string) {
	p.mu.Lock()
	key := w.problemKey() + "/" + kind
	already := p.open[key]
	p.open[key] = true
	p.mu.Unlock()
	if already {
		return
	}
	log.Printf("PROBLEM open: worker %s %s: %s", w.name(), kind, detail)
	report(w, kind, "open", detail)
}

// resolve clears an open problem. The first resolve for a worker after the
// helper starts is always sent, so an issue left open by an earlier helper run
// is closed too.
func (p *problems) resolve(w *Worker, kind string) {
	p.mu.Lock()
	key := w.problemKey() + "/" + kind
	wasOpen, synced := p.open[key], p.synced[key]
	delete(p.open, key)
	p.synced[key] = true
	p.mu.Unlock()
	if !wasOpen && synced {
		return
	}
	if wasOpen {
		log.Printf("PROBLEM resolved: worker %s %s", w.name(), kind)
	}
	report(w, kind, "resolved", "")
}

func report(w *Worker, kind, state, detail string) {
	c := w.client.Load()
	if c == nil {
		log.Printf("worker %s: health report %s %s skipped: not connected", w.name(), kind, state)
		return
	}
	if len(detail) > 2000 {
		detail = detail[:2000]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	key := fmt.Sprintf("fc-wake-%s-%s-%d", kind, state, time.Now().UnixNano())
	if _, err := c.ReportHealthIssue(ctx, key, "", kind, state, detail, ""); err != nil {
		log.Printf("worker %s: health report %s %s failed: %s", w.name(), kind, state, describe(err))
	}
}
