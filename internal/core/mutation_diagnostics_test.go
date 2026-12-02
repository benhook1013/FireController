package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type mutationTestLog chan string

func (out mutationTestLog) Write(b []byte) (int, error) {
	select {
	case out <- string(b):
	default:
	}
	return len(b), nil
}

func assertMutationOverloadLog(t *testing.T, err error, stage, cause string) {
	t.Helper()
	var failure *Error
	var observation *mutationOverload
	if !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != http.StatusServiceUnavailable || !errors.As(err, &observation) {
		t.Fatal("original overload class or private metadata lost", err)
	}
	output := make(mutationTestLog, cap(mutationOverloadLogs)+2)
	prior := log.Writer()
	log.SetOutput(output)
	defer log.SetOutput(prior)
	w := httptest.NewRecorder()
	WriteError(w, fmt.Errorf("PRIVATE wrapper SQL: %w", err))
	// A normal classified error must produce the same response without a
	// second diagnostic. Drain the FIFO behind both writes to prove it.
	plain := httptest.NewRecorder()
	requestID := w.Header().Get("X-Request-ID")
	plain.Header().Set("X-Request-ID", requestID)
	WriteError(plain, failure)
	barrier := "mutation diagnostic drain " + requestID
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case mutationOverloadLogs <- barrier:
	case <-timer.C:
		t.Fatal("diagnostic drain could not be queued")
	}
	var matches []string
drain:
	for {
		select {
		case line := <-output:
			if strings.Contains(line, barrier) {
				break drain
			}
			if strings.Contains(line, requestID) {
				matches = append(matches, strings.TrimSpace(line))
			}
		case <-timer.C:
			t.Fatal("diagnostic drain did not complete")
		}
	}
	if len(matches) != 1 {
		t.Fatalf("got %d diagnostics for one wrapped refusal", len(matches))
	}
	lines := matches[0]
	var entry map[string]any
	start := strings.IndexByte(lines, '{')
	if start < 0 || json.Unmarshal([]byte(lines[start:]), &entry) != nil || len(entry) != 6 || entry["event"] != "mutation_overloaded" || entry["request_id"] != w.Header().Get("X-Request-ID") || entry["stage"] != stage || entry["cause"] != cause || strings.Contains(lines, "PRIVATE") || strings.Contains(lines, "private") {
		t.Fatal("unsafe, missing or duplicate structured overload log", lines)
	}
	elapsed, ok := entry["elapsed_ms"].(float64)
	admission, okAdmission := entry["admission_ms"].(float64)
	if !ok || !okAdmission || elapsed < 0 || admission < 0 || admission > elapsed || stage == "writer_admission" && admission < 1 {
		t.Fatal("invalid elapsed/admission timing", entry)
	}
	// The public response is byte-for-byte the original classified error. Only
	// the private wrapper produces a log, and no metadata enters JSON/headers.
	if w.Code != http.StatusServiceUnavailable || w.Code != plain.Code || w.Body.String() != plain.Body.String() || fmt.Sprint(w.Header()) != fmt.Sprint(plain.Header()) {
		t.Fatal("instrumentation changed response or logged an ordinary refusal")
	}
}

func TestMutationOverloadAdmissionAndApplyTimingPreserveRollbackAndReplay(t *testing.T) {
	s, scope, _ := streamFixture(t)
	m := Mutation{Operation: "PRIVATE-operation", Target: "PRIVATE-target", Key: "PRIVATE-key", Request: map[string]string{"input": "PRIVATE-input"}}
	var calls int
	apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
		calls++
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('mutation-diagnostic-probe','PRIVATE-body')`); err != nil {
			return nil, err
		}
		if err := AppendEvent(ctx, tx, scope, "diagnostic.probe", "PRIVATE-resource", 1, map[string]string{"value": "PRIVATE-body"}); err != nil {
			return nil, err
		}
		return map[string]string{"outcome": "saved"}, nil
	}
	// Occupy the actual writer admission token. The callback must never start.
	s.admission <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	_, err := s.Mutate(ctx, scope, m, apply)
	cancel()
	<-s.admission
	assertMutationOverloadLog(t, err, "writer_admission", "deadline")
	if calls != 0 {
		t.Fatal("callback ran without writer admission")
	}
	ctx, cancel = context.WithCancel(t.Context())
	_, err = s.Mutate(ctx, scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
		value, err := apply(ctx, tx)
		if err != nil {
			return nil, err
		}
		cancel()
		return value, ctx.Err()
	})
	cancel()
	assertMutationOverloadLog(t, err, "apply", "canceled")
	var changes int
	if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='mutation-diagnostic-probe')+(SELECT count(*) FROM receipts)+(SELECT count(*) FROM events)`).Scan(&changes); err != nil || changes != 0 || calls != 1 {
		t.Fatal("timed-out transaction partially committed", changes, calls, err)
	}
	first, err := s.Mutate(t.Context(), scope, m, apply)
	if err != nil {
		t.Fatal("same-key recovery failed", err)
	}
	replayed, err := s.Mutate(t.Context(), scope, m, apply)
	if err != nil || !bytes.Equal(first, replayed) || calls != 2 {
		t.Fatal("exact replay changed effect or callback count", string(replayed), calls, err)
	}
	var metadata, receipts, events int
	if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='mutation-diagnostic-probe'),(SELECT count(*) FROM receipts),(SELECT count(*) FROM events)`).Scan(&metadata, &receipts, &events); err != nil || metadata != 1 || receipts != 1 || events != 1 {
		t.Fatal("recovery/replay changed committed effects", metadata, receipts, events, err)
	}
}

func TestMutationOverloadReportsReturnedCancellationOverRawBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	raw := storageTestCode(5)
	returned := mutationError(ctx, raw)
	err := observeMutationOverload(returned, raw, "apply", time.Second, 0)
	assertMutationOverloadLog(t, err, "apply", "canceled")
}

func TestMutationOverloadKeepsProvenBusyAndUnknownCauseDistinct(t *testing.T) {
	s, scope, _ := streamFixture(t)
	for _, tc := range []struct {
		name, cause string
		failure     error
	}{
		{"busy", "sqlite_busy", storageTestCode(5)},
		{"normalized-busy", "sqlite_busy", NormalizeStorageError(storageTestCode(5))},
		{"canceled", "canceled", context.Canceled},
		{"domain", "unknown", Fail("overloaded", "A bounded domain refusal.", 503)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "PRIVATE-operation", Target: "PRIVATE-target", Key: "PRIVATE-" + tc.name}, func(context.Context, *sql.Tx) (any, error) {
				return nil, tc.failure
			})
			assertMutationOverloadLog(t, err, "apply", tc.cause)
		})
	}
	for _, failure := range []error{Fail("forbidden", "Current access refused.", 403), errors.New("PRIVATE SQL token")} {
		_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "probe", Target: "probe", Key: "not-overloaded"}, func(context.Context, *sql.Tx) (any, error) { return nil, failure })
		var observation *mutationOverload
		if err != failure || errors.As(err, &observation) {
			t.Fatal("non-overload was replaced or annotated", err)
		}
	}
}

type blockedMutationLog struct{ entered, release, written chan struct{} }

func (out blockedMutationLog) Write(b []byte) (int, error) {
	select {
	case out.entered <- struct{}{}:
	default:
	}
	<-out.release
	select {
	case out.written <- struct{}{}:
	default:
	}
	return len(b), nil
}

func TestMutationOverloadResponseDoesNotWaitForLogSink(t *testing.T) {
	out := blockedMutationLog{make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 2)}
	prior := log.Writer()
	log.SetOutput(out)
	var release sync.Once
	unblock := func() { release.Do(func() { close(out.release) }) }
	defer func() { unblock(); log.SetOutput(prior) }()
	err := observeMutationOverload(Fail("overloaded", "Paused synthetic sink.", 503), context.Canceled, "apply", time.Second, 0)
	requests := make(chan int, 2)
	call := func() {
		w := httptest.NewRecorder()
		WriteError(w, err)
		requests <- w.Code
	}
	go call()
	select {
	case <-out.entered:
	case <-time.After(time.Second):
		t.Fatal("diagnostic did not reach sink")
	}
	go call()
	for range 2 {
		select {
		case status := <-requests:
			if status != http.StatusServiceUnavailable {
				t.Fatal(status)
			}
		case <-time.After(time.Second):
			t.Fatal("503 waited for the stalled diagnostic sink")
		}
	}
	unblock()
	for range 2 {
		select {
		case <-out.written:
		case <-time.After(time.Second):
			t.Fatal("queued diagnostic did not drain through this logger")
		}
	}
}
