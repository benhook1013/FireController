package main

import (
	"log"
	"sync"
)

// problems keeps at most one open problem per worker and kind, so a failing
// or stuck wake is reported once and closed when a wake succeeds again.
// Kinds: wake_failed (delivery refused or errored) and wake_stuck (a queued
// Codex wake not taken within stuckAfter, as after Stop or with the chat
// closed). Reports go to the helper log; the health-issue store will take
// them once it accepts reports from clients.
type problems struct {
	mu   sync.Mutex
	open map[string]string
}

var openProblems = &problems{open: map[string]string{}}

func (p *problems) raise(worker, kind, detail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := worker + "/" + kind
	if _, ok := p.open[key]; ok {
		return
	}
	p.open[key] = detail
	log.Printf("PROBLEM open: worker %s %s: %s", worker, kind, detail)
}

func (p *problems) resolve(worker, kind string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := worker + "/" + kind
	if _, ok := p.open[key]; !ok {
		return
	}
	delete(p.open, key)
	log.Printf("PROBLEM resolved: worker %s %s", worker, kind)
}
