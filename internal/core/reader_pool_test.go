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
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	ctx := context.Background()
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
		time.Sleep(time.Millisecond)
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	report.observe(ctx, store.db, start.Add(4*readerPoolReportWindow))
	if !strings.Contains(logs.String(), "SQLite reader pool waits") || !strings.Contains(logs.String(), "waits=1") {
		t.Fatalf("missing wait report: %s", logs.String())
	}
}
