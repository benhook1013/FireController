package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestBackgroundWriteLogsSanitizedStorageFailure(t *testing.T) {
	store, _, _ := streamFixture(t)
	out := backgroundDiagnosticWriter{entered: make(chan struct{}), release: make(chan struct{}, 1), logs: make(mutationTestLog, 2)}
	setTestDefaultLogger(t, slog.New(slog.NewJSONHandler(out, nil)))
	defer close(out.release)
	results := make(chan error, 1)
	go func() {
		results <- store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "SELECT * FROM private_missing_fixture_table")
			return err
		})
	}()
	select {
	case <-out.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("storage diagnostic did not reach the blocked sink")
	}
	var err error
	select {
	case err = <-results:
	case <-time.After(time.Second):
		t.Fatal("BackgroundWrite waited for the diagnostic sink")
	}
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
		t.Fatalf("expected unchanged public storage error, got %v", err)
	}
	// Release the writer once the caller has returned; cleanup also releases it
	// if the bounded wait fails.
	out.release <- struct{}{}
	var raw string
	select {
	case raw = <-out.logs:
	case <-time.After(3 * time.Second):
		t.Fatal("sanitized diagnostic did not finish")
	}
	var observation struct {
		Message     string `json:"msg"`
		Stage       string `json:"stage"`
		Cause       string `json:"cause"`
		Code        int    `json:"sqlite_code"`
		PrimaryCode int    `json:"sqlite_primary_code"`
	}
	if err := json.Unmarshal([]byte(raw), &observation); err != nil {
		t.Fatal(err)
	}
	if observation.Message != "background_write_failed" || observation.Stage != "apply" ||
		observation.Cause != "sqlite" || observation.Code != 1 || observation.PrimaryCode != 1 {
		t.Fatalf("unexpected storage diagnostic %+v", observation)
	}
	if strings.Contains(raw, "private_missing_fixture_table") || strings.Contains(err.Error(), "private_missing_fixture_table") {
		t.Fatal("database details leaked")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = store.BackgroundWrite(ctx, func(context.Context, *sql.Tx) error { return nil })
	if !errors.As(err, &failure) || failure.Code != "overloaded" {
		t.Fatalf("ordinary cancellation should retain overload semantics without a storage failure log, got %v", err)
	}
}

type backgroundDiagnosticWriter struct {
	entered, release chan struct{}
	logs             mutationTestLog
}

func (w backgroundDiagnosticWriter) Write(b []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.logs.Write(b)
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
