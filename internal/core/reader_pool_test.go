package core

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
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
	var logs bytes.Buffer
	setTestDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := &readerPoolReport{}
	start := time.Now()
	report.observe(ctx, store.db, start)
	report.observe(ctx, store.db, start.Add(2*readerPoolReportWindow))
	if logs.Len() != 0 {
		t.Fatalf("logged a window without waits: %s", logs.String())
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
	report.observe(ctx, store.db, start.Add(4*readerPoolReportWindow))
	if !strings.Contains(logs.String(), "waits=1 wait_ms_total=0") {
		t.Fatalf("missing wait-start report: %s", logs.String())
	}
	logs.Reset()
	// WaitDuration advances on release, after the wait count was reported.
	time.Sleep(2 * time.Millisecond)
	for _, conn := range conns {
		_ = conn.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	report.observe(ctx, store.db, start.Add(6*readerPoolReportWindow))
	if !strings.Contains(logs.String(), "waits=0 wait_ms_total=") || store.db.Stats().WaitDuration < time.Millisecond {
		t.Fatalf("missing completed duration in a later window: %s", logs.String())
	}
	logs.Reset()
	report.observe(ctx, store.db, start.Add(8*readerPoolReportWindow))
	if logs.Len() != 0 {
		t.Fatalf("reported the same wait duration again: %s", logs.String())
	}
}
