package core

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// Private timing metadata leaves the original error and public response intact.
// It contains no mutation key, operation/target identity, input or raw error.
type mutationOverload struct {
	err                error
	stage, cause       string
	elapsed, admission int64
}

func (e *mutationOverload) Error() string { return e.err.Error() }
func (e *mutationOverload) Unwrap() error { return e.err }

type classifiedStorageOverload struct {
	err   error
	cause string
}

func (e *classifiedStorageOverload) Error() string { return e.err.Error() }
func (e *classifiedStorageOverload) Unwrap() error { return e.err }

func classifyStorageOverload(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	var stored *classifiedStorageOverload
	if errors.As(err, &stored) {
		return stored.cause
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) && (coded.Code()&255 == 5 || coded.Code()&255 == 6) {
		return "sqlite_busy"
	}
	return "unknown"
}

var (
	mutationOverloadLogs   = make(chan string, 64)
	mutationOverloadLogger = log.New(os.Stderr, "", 0)
)

func init() {
	go func() {
		for entry := range mutationOverloadLogs {
			mutationOverloadLogger.Print(entry)
		}
	}()
}

func observeMutationOverload(err, cause error, stage string, elapsed, admission time.Duration) error {
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != 503 {
		return err
	}
	// Prefer the overload the caller actually received: cancellation can
	// supersede a raw SQLite error while the mutation is being normalized.
	class := classifyStorageOverload(err)
	if class == "unknown" {
		class = classifyStorageOverload(cause)
	}
	return &mutationOverload{err, stage, class, elapsed.Milliseconds(), admission.Milliseconds()}
}

func logMutationOverload(err error, requestID string, status int) {
	if status != http.StatusServiceUnavailable {
		return
	}
	var observation *mutationOverload
	if !errors.As(err, &observation) {
		return
	}
	// The response normally generated this identifier. Do not reflect arbitrary
	// preexisting response-header text into a structured operational log.
	hexID := strings.TrimPrefix(requestID, "request_")
	if len(hexID) != 32 || requestID != "request_"+hexID || strings.ToLower(hexID) != hexID {
		return
	}
	if _, err := hex.DecodeString(hexID); err != nil {
		return
	}
	entry := struct {
		Event       string `json:"event"`
		RequestID   string `json:"request_id"`
		Stage       string `json:"stage"`
		Cause       string `json:"cause"`
		ElapsedMS   int64  `json:"elapsed_ms"`
		AdmissionMS int64  `json:"admission_ms"`
	}{"mutation_overloaded", requestID, observation.stage, observation.cause, observation.elapsed, observation.admission}
	body, _ := json.Marshal(entry)
	// Diagnostics are best-effort; a stalled sink cannot block refusal.
	select {
	case mutationOverloadLogs <- string(body):
	default:
	}
}
