package core

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReaderPoolReportsOnlyWindowsWithWaits(t *testing.T) {
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := store.db.Stats().MaxOpenConnections; got != ReaderPoolSize {
		t.Fatalf("reader pool = %d, want %d", got, ReaderPoolSize)
	}
	logs := make(mutationTestLog, 4)
	setTestDefaultLogger(t, slog.New(slog.NewTextHandler(logs, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := &store.readerPool
	start := report.started
	if start.IsZero() {
		t.Fatal("reader baseline was not initialized before the store opened")
	}
	expectQuiet := func() {
		t.Helper()
		select {
		case entry := <-logs:
			t.Fatalf("logged a window without new waits: %s", entry)
		case <-time.After(20 * time.Millisecond):
		}
	}
	expectLog := func(want string) string {
		t.Helper()
		select {
		case entry := <-logs:
			if !strings.Contains(entry, want) {
				t.Fatalf("wrong pool report: %s", entry)
			}
			return entry
		case <-time.After(time.Second):
			t.Fatal("reader pool report was not emitted")
		}
		return ""
	}

	// Hold every connection so one more read waits for a release.
	conns := make([]interface{ Close() error }, 0, ReaderPoolSize)
	for range ReaderPoolSize {
		conn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		t.Cleanup(func() { _ = conn.Close() })
	}
	done := make(chan error, 1)
	go func() {
		conn, err := store.db.Conn(ctx)
		if err == nil {
			err = conn.Close()
		}
		done <- err
	}()
	for store.db.Stats().WaitCount == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("connection acquisition never entered the wait queue")
		case <-time.After(time.Millisecond):
		}
	}
	checkAt := start.Add(4 * readerPoolReportWindow)
	sampleAt := checkAt.Add(17 * time.Millisecond)
	clockCalls := 0
	report.observe(store.db, func() time.Time {
		if report.mu.TryLock() {
			report.mu.Unlock()
			t.Fatal("sample clock called without the observer lock")
		}
		clockCalls++
		if clockCalls == 1 {
			return checkAt
		}
		return sampleAt
	})
	if report.started != sampleAt {
		t.Fatalf("sampling window started at %v, want the counter sample at %v", report.started, sampleAt)
	}
	expectLog("window_ms=" + strconv.FormatInt(sampleAt.Sub(start).Milliseconds(), 10) + " waits=1 wait_ms_total=0")
	// WaitDuration advances on release, after the wait count was reported.
	time.Sleep(2 * time.Millisecond)
	for _, conn := range conns {
		_ = conn.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	report.observe(store.db, func() time.Time { return start.Add(6 * readerPoolReportWindow) })
	entry := expectLog("waits=0 wait_ms_total=")
	_, duration, _ := strings.Cut(entry, "wait_ms_total=")
	fields := strings.Fields(duration)
	if len(fields) == 0 {
		t.Fatal("wait duration missing from report")
	}
	millis, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || millis < 1 {
		t.Fatalf("completed wait report did not contain a positive duration: %s", entry)
	}
	report.observe(store.db, func() time.Time { return start.Add(8 * readerPoolReportWindow) })
	expectQuiet()
}

func TestReaderPoolDeadlineDoesNotWaitForLogSink(t *testing.T) {
	s, scope, _ := streamFixture(t)
	out := blockedMutationLog{make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)}
	setTestDefaultLogger(t, slog.New(slog.NewTextHandler(out, nil)))
	var release sync.Once
	unblock := func() { release.Do(func() { close(out.release) }) }
	defer unblock()

	parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range ReaderPoolSize {
		conn, err := s.db.Conn(parent)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	// Seed a real rollover window without waiting a minute.
	s.readerPool.started = s.readerPool.started.Add(-2 * readerPoolReportWindow)
	result := make(chan error, 1)
	go func() {
		result <- s.Read(parent, scope, func(context.Context, *sql.Tx) error {
			t.Error("apply ran without a reader connection")
			return nil
		})
	}()
	select {
	case <-out.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("overloaded reader did not queue a wait report")
	}
	select {
	case err := <-result:
		if !IsReadAdmissionOverload(err) || parent.Err() != nil {
			t.Fatal("reader deadline classification or caller budget changed", err, parent.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("reader admission refusal waited for the diagnostic sink")
	}
	unblock()
	select {
	case <-out.written:
	case <-time.After(time.Second):
		t.Fatal("the reader diagnostic did not drain")
	}
}

func TestReadForWriteGuardsAndRestoresPreviewConnection(t *testing.T) {
	store, scope, _ := streamFixture(t)
	store.DB().SetMaxOpenConns(1)
	for _, cancelPreview := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		err := store.ReadForWrite(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
			var queryOnly int
			if err := tx.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
				t.Fatalf("preview query_only = %d, err = %v", queryOnly, err)
			}
			var value int
			if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&value); err != nil || value != 1 {
				t.Fatalf("preview SELECT = %d, err = %v", value, err)
			}
			// A valid mutation must fail specifically at SQLite's read-only
			// boundary, not only disappear when the preview rolls back.
			const probeKey = "test:preview_write_probe"
			_, err := tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES(?,?)", probeKey, "unchanged")
			var sqlite interface{ Code() int }
			if !errors.As(err, &sqlite) || sqlite.Code()&255 != 8 { // SQLITE_READONLY
				t.Fatalf("preview write did not fail read-only: %v", err)
			}
			if cancelPreview {
				cancel()
			}
			return nil
		})
		cancel()
		var failure *Error
		if (cancelPreview && (!errors.As(err, &failure) || failure.Code != "overloaded")) || (!cancelPreview && err != nil) {
			t.Fatalf("preview canceled=%v: %v", cancelPreview, err)
		}
		var count int
		if err := store.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM metadata WHERE key = 'test:preview_write_probe'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("preview storage changed: rows=%d, err=%v", count, err)
		}
		var queryOnly int
		if err := store.DB().QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 {
			t.Fatalf("pooled query_only after preview = %d, err = %v", queryOnly, err)
		}
	}
}

// setTestDefaultLogger also restores legacy log's output, which slog.SetDefault can change.
func setTestDefaultLogger(t *testing.T, logger *slog.Logger) {
	t.Helper()
	previous := slog.Default()
	writer, flags, prefix := log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}
