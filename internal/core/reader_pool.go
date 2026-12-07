package core

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// ReaderPoolSize bounds concurrent read transactions. WAL readers do not block
// each other or the single writer; the bound keeps SQLite page caches and CPU
// within the controller's container limits.
const ReaderPoolSize = 8

const readerPoolReportWindow = time.Minute

// readerPoolReport logs, at most once per window, how long reads waited for a
// pooled connection. Wait starts and completed wait durations may fall in
// different windows; report each delta independently. Reports ride on
// completed reads, so an idle process keeps no timer.
type readerPoolReport struct {
	mu       sync.Mutex
	started  time.Time
	waits    int64
	waitTime time.Duration
}

type readerPoolLogEntry struct {
	logger                  *slog.Logger
	observedAt              time.Time
	window, waits, waitTime int64
	maxOpen, open, inUse    int
}

// One bounded sink worker serves all stores. A stalled handler may drop a
// report but never holds a read, connection, request context, or observer lock.
var readerPoolLog = make(chan readerPoolLogEntry, 32)

func init() {
	go func() {
		for entry := range readerPoolLog {
			entry.logger.LogAttrs(context.Background(), slog.LevelInfo, "SQLite reader pool waits",
				slog.Time("observed_at", entry.observedAt),
				slog.Int64("window_ms", entry.window), slog.Int64("waits", entry.waits),
				slog.Int64("wait_ms_total", entry.waitTime), slog.Int("max_open", entry.maxOpen),
				slog.Int("open", entry.open), slog.Int("in_use", entry.inUse))
		}
	}()
}

func (r *readerPoolReport) observe(db *sql.DB, clock func() time.Time) {
	if !r.mu.TryLock() {
		return
	}
	defer r.mu.Unlock()
	if !r.started.IsZero() && clock().Sub(r.started) < readerPoolReportWindow {
		return
	}
	stats := db.Stats()
	// window_ms is the interval between observations. Stats samples counters
	// independently, so neither delta is an exact count within that window.
	now := clock()
	if r.started.IsZero() {
		r.started, r.waits, r.waitTime = now, stats.WaitCount, stats.WaitDuration
		return
	}
	waits, waitTime := stats.WaitCount-r.waits, stats.WaitDuration-r.waitTime
	window := now.Sub(r.started)
	r.started, r.waits, r.waitTime = now, stats.WaitCount, stats.WaitDuration
	if waits <= 0 && waitTime <= 0 {
		return
	}
	entry := readerPoolLogEntry{
		logger: slog.Default(), observedAt: now, window: window.Milliseconds(),
		waits: waits, waitTime: waitTime.Milliseconds(),
		maxOpen: stats.MaxOpenConnections, open: stats.OpenConnections, inUse: stats.InUse,
	}
	select {
	case readerPoolLog <- entry:
	default:
	}
}
