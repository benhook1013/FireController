package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestReaderPoolReportsOnlyWindowsWithWaits(t *testing.T) {
	// The package's log sink runs outside the fake-clock bubble.
	logs := make(mutationTestLog, 4)
	setTestDefaultLogger(t, slog.New(slog.NewTextHandler(logs, nil)))
	watchdog, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := watchdog.Done()
	defer cancel()
	synctest.Test(t, func(t *testing.T) {
		testReaderPoolReportsOnlyWindowsWithWaits(t, logs, done)
	})
}

func testReaderPoolReportsOnlyWindowsWithWaits(t *testing.T, logs mutationTestLog, watchdog <-chan struct{}) {
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := store.db.Stats().MaxOpenConnections; got != ReaderPoolSize {
		t.Fatalf("reader pool = %d, want %d", got, ReaderPoolSize)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := &store.readerPool
	start := report.started
	if start.IsZero() {
		t.Fatal("reader baseline was not initialized before the store opened")
	}
	expectQuiet := func() {
		t.Helper()
		// A marker queued behind the observation cannot overtake a report.
		const marker = "window_ms=-1"
		select {
		case readerPoolLog <- readerPoolLogEntry{logger: slog.Default(), window: -1}:
		case <-watchdog:
			t.Fatal("reader pool log barrier could not be queued")
		}
		select {
		case entry := <-logs:
			if !strings.Contains(entry, marker) {
				t.Fatalf("logged a window without new waits: %s", entry)
			}
		case <-watchdog:
			t.Fatal("reader pool log barrier did not drain")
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
		case <-watchdog:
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
	synctest.Wait()
	if got := store.db.Stats().WaitCount; got != 1 {
		t.Fatalf("pool wait count = %d, want 1", got)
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
	entry := expectLog("window_ms=" + strconv.FormatInt(sampleAt.Sub(start).Milliseconds(), 10) + " waits=1 wait_ms_total=0")
	if !strings.Contains(entry, "observed_at="+sampleAt.Format("2006-01-02T15:04:05.000Z07:00")) {
		t.Fatalf("pool report omitted the counter sample time: %s", entry)
	}
	// Advance database/sql's fake clock before releasing the queued reader.
	// WaitDuration records this time only when the wait finishes.
	time.Sleep(2 * time.Millisecond)
	for _, conn := range conns {
		_ = conn.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	report.observe(store.db, func() time.Time { return start.Add(6 * readerPoolReportWindow) })
	expectLog("waits=0 wait_ms_total=2 ")
	report.observe(store.db, func() time.Time { return start.Add(8 * readerPoolReportWindow) })
	expectQuiet()
}

func TestReaderPoolDeadlineDoesNotWaitForLogSink(t *testing.T) {
	out := blockedMutationLog{make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)}
	setTestDefaultLogger(t, slog.New(slog.NewTextHandler(out, nil)))
	var release sync.Once
	unblock := func() { release.Do(func() { close(out.release) }) }
	defer unblock()
	// The logger is outside the bubble. Its watchdog is independent of
	// the synthetic time used to exercise reader admission.
	watchdog, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := watchdog.Done()
	drained := make(mutationTestLog, 1)
	synctest.Test(t, func(t *testing.T) {
		testReaderPoolDeadlineDoesNotWaitForLogSink(t, out, unblock, done, drained)
	})
}

func testReaderPoolDeadlineDoesNotWaitForLogSink(t *testing.T, out blockedMutationLog, unblock func(), watchdog <-chan struct{}, drained mutationTestLog) {
	s, scope, _ := streamFixture(t)
	defer unblock()
	parent, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	for range ReaderPoolSize {
		conn, err := s.db.Conn(parent)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	// Force real rollover observations without waiting a minute. Calls are
	// sequential, with the previous result joined before advancing its window.
	forceReport := func() <-chan error {
		s.readerPool.mu.Lock()
		s.readerPool.started = s.readerPool.started.Add(-2 * readerPoolReportWindow)
		s.readerPool.mu.Unlock()
		waits := s.db.Stats().WaitCount
		result := make(chan error, 1)
		go func() {
			result <- s.Read(parent, scope, func(context.Context, *sql.Tx) error {
				t.Error("apply ran without a reader connection")
				return nil
			})
		}()
		synctest.Wait()
		if got := s.db.Stats().WaitCount; got != waits+1 {
			t.Fatalf("reader did not start waiting: got %d waits, want %d", got, waits+1)
		}
		time.Sleep(2 * time.Second)
		return result
	}
	checkResult := func(result <-chan error) {
		t.Helper()
		select {
		case err := <-result:
			if !IsReadAdmissionOverload(err) || parent.Err() != nil {
				t.Fatal("reader deadline classification or caller budget changed", err, parent.Err())
			}
		case <-watchdog:
			t.Fatal("reader admission refusal waited for the diagnostic sink")
		}
	}
	first := forceReport()
	select {
	case <-out.entered:
	case <-watchdog:
		t.Fatal("overloaded reader did not queue a wait report")
	}
	checkResult(first)

	// The sink took the first report and is blocked. Fill every remaining
	// slot so a blocking send during the next real observation cannot pass.
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	for len(readerPoolLog) < cap(readerPoolLog) {
		select {
		case readerPoolLog <- readerPoolLogEntry{logger: discard}:
		default:
			t.Fatal("diagnostic queue filled unexpectedly")
		}
	}
	if len(readerPoolLog) != cap(readerPoolLog) {
		t.Fatal("diagnostic queue did not stay full while the sink was blocked")
	}
	waits := s.db.Stats().WaitCount
	checkResult(forceReport())
	s.readerPool.mu.Lock()
	observed := s.readerPool.waits
	s.readerPool.mu.Unlock()
	if observed <= waits {
		t.Fatalf("reader did not observe the new connection wait with a full queue: got %d, previous %d", observed, waits)
	}
	unblock()
	// The first write acknowledgment does not cover entries still queued
	// behind it. Wait for a FIFO barrier to isolate subsequent tests.
	const barrierWindow = -2
	barrier := slog.New(slog.NewTextHandler(drained, nil))
	select {
	case readerPoolLog <- readerPoolLogEntry{logger: barrier, window: barrierWindow}:
	case <-watchdog:
		t.Fatal("the reader log barrier could not be queued")
	}
	select {
	case line := <-drained:
		if !strings.Contains(line, "window_ms=-2") {
			t.Fatalf("unexpected reader log barrier: %s", line)
		}
	case <-watchdog:
		t.Fatal("the reader log barrier did not drain")
	}
}

func TestReadForWriteGuardsAndRestoresPreviewConnection(t *testing.T) {
	store, scope, _ := streamFixture(t)
	probeGuardedRead(t, store, scope, store.ReadForWrite)
}

func TestReadGuardsAndRestoresAutomationConnection(t *testing.T) {
	store, _ := automationFixture(t)
	tx := automationTx(t, store)
	scope, err := store.ProjectAutomationScope(t.Context(), tx, "project", "principal", "worker", "credential")
	_ = tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	probeGuardedRead(t, store, scope, store.Read)
}

func probeGuardedRead(t *testing.T, store *Store, scope Scope, read func(context.Context, Scope, func(context.Context, *sql.Tx) error) error) {
	t.Helper()
	store.DB().SetMaxOpenConns(1)
	for _, cancelPreview := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		err := read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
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
		verifyPreviewConnectionRestored(t, store.DB())
	}
}

func verifyPreviewConnectionRestored(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM metadata WHERE key = 'test:preview_write_probe'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("preview storage changed or checkout was not released: rows=%d, err=%v", count, err)
	}
	var queryOnly int
	if err := db.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 {
		t.Fatalf("pooled query_only after preview = %d, err = %v", queryOnly, err)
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

func TestReadForWriteSuccessfulResetReusesPhysicalConnection(t *testing.T) {
	store, scope, _ := streamFixture(t)
	original := store.db
	defer original.Close()
	var seq int
	var name, path string
	if err := original.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	dsn := databaseURL(path)
	var physicalConnections atomic.Int32
	store.db = sql.OpenDB(previewResetConnector{schemaCommitReturnConnector: schemaCommitReturnConnector{
		driver: original.Driver(), dsn: dsn.String(),
	}, physicalConnections: &physicalConnections})
	store.db.SetMaxOpenConns(1)
	var value int
	if err := store.db.QueryRowContext(t.Context(), "SELECT 1").Scan(&value); err != nil || value != 1 || physicalConnections.Load() != 1 {
		t.Fatalf("warm reader = %d, connections=%d, err=%v", value, physicalConnections.Load(), err)
	}
	if err := store.ReadForWrite(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var queryOnly int
		if err := tx.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
			t.Fatalf("preview query_only = %d, err=%v", queryOnly, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var queryOnly int
	if err := store.db.QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 || physicalConnections.Load() != 1 {
		t.Fatalf("post-preview query_only = %d, connections=%d, err=%v", queryOnly, physicalConnections.Load(), err)
	}
}

func TestReadForWriteDiscardsConnectionWhenPreviewResetFails(t *testing.T) {
	store, scope, _ := streamFixture(t)
	original := store.db
	defer original.Close()
	var seq int
	var name, path string
	if err := original.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	resets := 0
	var physicalConnections atomic.Int32
	u := databaseURL(path)
	store.db = sql.OpenDB(previewResetConnector{schemaCommitReturnConnector: schemaCommitReturnConnector{
		driver: original.Driver(), dsn: u.String(),
		beforeExec: func(_ context.Context, statement string) error {
			if statement == "PRAGMA query_only=OFF" {
				resets++
				return errors.New("preview reset failed before reaching SQLite")
			}
			return nil
		},
	}, physicalConnections: &physicalConnections})
	store.db.SetMaxOpenConns(1)
	err := store.ReadForWrite(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var queryOnly int
		if err := tx.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
			t.Fatalf("preview query_only = %d, err = %v", queryOnly, err)
		}
		return nil
	})
	if err != nil || resets != 1 || physicalConnections.Load() != 1 {
		t.Fatalf("preview or reset probe failed: err=%v resets=%d connections=%d", err, resets, physicalConnections.Load())
	}
	probeCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var queryOnly int
	if err := store.db.QueryRowContext(probeCtx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 0 {
		t.Fatalf("replacement query_only = %d, err = %v", queryOnly, err)
	}
	if got := physicalConnections.Load(); got != 2 {
		t.Fatalf("opened %d physical connections; want preview and replacement", got)
	}
}

// Preserve modernc's read-only transaction option while intercepting the reset.
type previewResetConnector struct {
	schemaCommitReturnConnector
	physicalConnections *atomic.Int32
}

func (c previewResetConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.schemaCommitReturnConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.physicalConnections.Add(1)
	wrapped := raw.(schemaCommitReturnConn)
	return previewResetConn{wrapped, wrapped.Conn.(driver.ConnBeginTx)}, nil
}

type previewResetConn struct {
	schemaCommitReturnConn
	driver.ConnBeginTx
}
