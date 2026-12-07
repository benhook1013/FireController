package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

func assertMutationOverloadLog(t *testing.T, err, expected error, stage, cause string) {
	t.Helper()
	var failure *Error
	var observation *mutationOverload
	if !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != http.StatusServiceUnavailable || !errors.As(err, &observation) {
		t.Fatal("original overload class or private metadata lost", err)
	}
	output := make(mutationTestLog, cap(mutationOverloadLogs)+2)
	prior := mutationOverloadLogger.Writer()
	mutationOverloadLogger.SetOutput(output)
	defer mutationOverloadLogger.SetOutput(prior)
	drain := func(marker string) []string {
		t.Helper()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case mutationOverloadLogs <- marker:
		case <-timer.C:
			t.Fatal("diagnostic drain could not be queued")
		}
		var lines []string
		for {
			select {
			case line := <-output:
				line = strings.TrimSpace(line)
				if line == marker {
					return lines
				}
				lines = append(lines, line)
			case <-timer.C:
				t.Fatal("diagnostic drain did not complete")
			}
		}
	}
	barrier := "mutation diagnostic drain " + NewID("test")
	drain(barrier + " before")
	w := httptest.NewRecorder()
	WriteError(w, fmt.Errorf("PRIVATE wrapper SQL: %w", err))
	// A normal classified error must produce the same response without a
	// second diagnostic. Read every line queued between both markers.
	plain := httptest.NewRecorder()
	plain.Header().Set("X-Request-ID", w.Header().Get("X-Request-ID"))
	WriteError(plain, expected)
	// An overload that fails response encoding must use the actual final
	// status rather than enqueue a diagnostic for its original 503 status.
	invalid := *failure
	invalid.Details = make(chan struct{})
	refusal := observeMutationOverload(&invalid, expected, stage, 0, 0)
	fallback := httptest.NewRecorder()
	fallback.Header().Set("X-Request-ID", w.Header().Get("X-Request-ID"))
	WriteError(fallback, fmt.Errorf("wrapped overload with unencodable details: %w", refusal))
	matches := drain(barrier + " after")
	var encodedFallback struct {
		Error     Error  `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(fallback.Body.Bytes(), &encodedFallback); err != nil ||
		fallback.Code != http.StatusInternalServerError || encodedFallback.Error.Code != "internal_error" ||
		encodedFallback.RequestID != w.Header().Get("X-Request-ID") {
		t.Fatalf("failed encoding did not use the correlated 500 fallback: status=%d body=%s err=%v", fallback.Code, fallback.Body.String(), err)
	}
	if len(matches) != 1 {
		t.Fatalf("got %d diagnostics for one wrapped refusal", len(matches))
	}
	lines := matches[0]
	var entry map[string]any
	if json.Unmarshal([]byte(lines), &entry) != nil || len(entry) != 6 || entry["event"] != "mutation_overloaded" || entry["request_id"] != w.Header().Get("X-Request-ID") || entry["stage"] != stage || entry["cause"] != cause || strings.Contains(lines, "PRIVATE") || strings.Contains(lines, "private") {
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
	// Fake time cannot advance while Mutate is still runnable. Wait for it
	// to block behind the occupied writer token before expiring its deadline.
	var admissionErr error
	synctest.Test(t, func(t *testing.T) {
		// Both select channels must belong to the bubble for the wait to be durable.
		original := s.admission
		s.admission = make(chan struct{}, cap(original))
		s.admission <- struct{}{}
		defer func() { s.admission = original }()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := s.Mutate(ctx, scope, m, apply)
			done <- err
		}()
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		admissionErr = <-done
	})
	assertMutationOverloadLog(t, admissionErr, NormalizeStorageError(context.DeadlineExceeded), "writer_admission", "deadline")
	if calls != 0 {
		t.Fatal("callback ran without writer admission")
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, err := s.Mutate(ctx, scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
		value, err := apply(ctx, tx)
		if err != nil {
			return nil, err
		}
		cancel()
		return value, ctx.Err()
	})
	cancel()
	assertMutationOverloadLog(t, err, NormalizeStorageError(context.Canceled), "apply", "canceled")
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
	assertMutationOverloadLog(t, err, NormalizeStorageError(context.Canceled), "apply", "canceled")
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
			assertMutationOverloadLog(t, err, NormalizeStorageError(tc.failure), "apply", tc.cause)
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

type requestBoundMutationLog struct {
	entered, written chan string
	release          chan struct{}
	expected         map[string]bool
}

func (out requestBoundMutationLog) Write(b []byte) (int, error) {
	var entry struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(b, &entry) != nil || !out.expected[entry.RequestID] {
		return len(b), nil
	}
	select {
	case out.entered <- entry.RequestID:
	default:
	}
	<-out.release
	select {
	case out.written <- entry.RequestID:
	default:
	}
	return len(b), nil
}

func TestMutationOverloadResponseDoesNotWaitForLogSink(t *testing.T) {
	firstID, secondID, drainID := NewID("request"), NewID("request"), NewID("request")
	out := requestBoundMutationLog{
		entered: make(chan string, 2), written: make(chan string, 2),
		release: make(chan struct{}), expected: map[string]bool{firstID: true, secondID: true, drainID: true},
	}
	prior := mutationOverloadLogger.Writer()
	mutationOverloadLogger.SetOutput(out)
	var release sync.Once
	unblock := func() { release.Do(func() { close(out.release) }) }
	defer func() { unblock(); mutationOverloadLogger.SetOutput(prior) }()
	err := observeMutationOverload(Fail("overloaded", "Paused synthetic sink.", 503), context.Canceled, "apply", time.Second, 0)
	requests := make(chan int, 2)
	call := func(id string) {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", id)
		WriteError(w, err)
		requests <- w.Code
	}
	go call(firstID)
	select {
	case id := <-out.entered:
		if id != firstID {
			t.Fatal("unexpected diagnostic reached sink", id)
		}
	case <-time.After(time.Second):
		t.Fatal("first request diagnostic did not reach sink")
	}
	// The first log entry is already dequeued and holds the sink. Fill
	// every available slot before exercising one more HTTP error response.
	for range cap(mutationOverloadLogs) {
		select {
		case mutationOverloadLogs <- "synthetic diagnostic queue fill":
		default:
			t.Fatal("diagnostic queue was not initially empty")
		}
	}
	go call(secondID)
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
	barrier, errJSON := json.Marshal(map[string]string{"request_id": drainID})
	if errJSON != nil {
		t.Fatal(errJSON)
	}
	select {
	case mutationOverloadLogs <- string(barrier):
	case <-time.After(time.Second):
		t.Fatal("diagnostic queue did not drain")
	}
	pending := map[string]bool{firstID: true, drainID: true}
	for len(pending) > 0 {
		select {
		case id := <-out.written:
			if !pending[id] {
				t.Fatal("duplicate diagnostic drained through test sink", id)
			}
			delete(pending, id)
		case <-time.After(time.Second):
			t.Fatal("request diagnostics did not drain through test sink", pending)
		}
	}
}
