package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteErrorRetainsRequestIDOnEncodingFailure(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("X-Request-ID", "request_existing")
	WriteError(w, &Error{Code: "test_error", Status: http.StatusBadRequest, Details: make(chan struct{})})
	var response struct {
		Error     Error  `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil ||
		w.Code != http.StatusInternalServerError || response.Error.Code != "internal_error" ||
		response.RequestID != "request_existing" || w.Result().Header.Get("X-Request-ID") != response.RequestID {
		t.Fatalf("generic error lost its original request correlation: status=%d response=%+v err=%v", w.Code, response, err)
	}
}

func TestJSONCeilingIncludesTrailingNewline(t *testing.T) {
	assert := func(t *testing.T, status, base int, call func(http.ResponseWriter, string), fallback string) {
		t.Helper()
		for _, overflow := range []int{0, 1} {
			w := httptest.NewRecorder()
			w.Header().Set("X-Request-ID", "request_boundary")
			call(w, strings.Repeat("x", MaxResponseBytes-1-base+overflow))
			if overflow == 0 {
				if w.Code != status || w.Body.Len() != MaxResponseBytes || w.Body.Bytes()[w.Body.Len()-1] != '\n' {
					t.Fatalf("body ending on the limit: status=%d bytes=%d", w.Code, w.Body.Len())
				}
			} else {
				var response struct {
					Error     Error  `json:"error"`
					RequestID string `json:"request_id"`
				}
				err := json.Unmarshal(w.Body.Bytes(), &response)
				if w.Code != http.StatusInternalServerError || w.Body.Len() >= 1024 || err != nil || response.Error.Code != fallback || response.RequestID != "request_boundary" || w.Result().Header.Get("X-Request-ID") != "request_boundary" {
					t.Fatalf("over-limit body did not use its bounded fallback: status=%d bytes=%d code=%q err=%v", w.Code, w.Body.Len(), response.Error.Code, err)
				}
				if fallback == "response_too_large" && response.Error.Message != "The response exceeds the service response ceiling." {
					t.Fatalf("shared response limit must not assume pagination: %q", response.Error.Message)
				}
			}
		}
	}
	t.Run("success", func(t *testing.T) {
		assert(t, http.StatusOK, 2, func(w http.ResponseWriter, data string) { WriteJSON(w, http.StatusOK, data) }, "response_too_large")
	})
	t.Run("error message", func(t *testing.T) {
		status := http.StatusBadRequest
		base, err := json.Marshal(struct {
			Error     *Error `json:"error"`
			RequestID string `json:"request_id"`
		}{&Error{Code: "fixture_error", Status: status}, "request_boundary"})
		if err != nil {
			t.Fatal(err)
		}
		assert(t, status, len(base), func(w http.ResponseWriter, data string) {
			WriteError(w, &Error{Code: "fixture_error", Status: status, Message: data})
		}, "internal_error")
	})
}

func TestWriteErrorPreservesBoundedStructuredDetails(t *testing.T) {
	type detail struct {
		CurrentRevision int `json:"current_revision"`
	}
	w := httptest.NewRecorder()
	w.Header().Set("X-Request-ID", "request_details")
	want := detail{CurrentRevision: 4}
	failure := &Error{
		Code: "revision_conflict", Message: "Refresh the current revision.",
		Status: http.StatusConflict, Details: want,
	}
	WriteError(w, failure)
	var response struct {
		Error struct {
			Code    string  `json:"code"`
			Message string  `json:"message"`
			Details *detail `json:"details"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != failure.Status ||
		response.Error.Code != failure.Code || response.Error.Message != failure.Message ||
		response.Error.Details == nil || *response.Error.Details != want ||
		response.RequestID != "request_details" || w.Result().Header.Get("X-Request-ID") != response.RequestID {
		t.Fatalf("bounded structured error did not survive encoding: status=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
}

func TestWriteErrorDropsOnlyOversizedDetails(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("X-Request-ID", "request_boundary")
	failure := &Error{
		Code: "idempotency_conflict", Message: "Use a different mutation key.",
		Status: http.StatusConflict, Details: strings.Repeat("x", MaxResponseBytes),
	}
	wantStatus, wantCode, wantMessage, wantDetails := failure.Status, failure.Code, failure.Message, failure.Details
	WriteError(w, failure)
	var response struct {
		Error     Error  `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != wantStatus ||
		response.Error.Code != wantCode || response.Error.Message != wantMessage ||
		response.Error.Details != nil || response.RequestID != "request_boundary" || w.Body.Len() >= 1024 {
		t.Fatalf("oversized details did not preserve the bounded error envelope: status=%d bytes=%d err=%v", w.Code, w.Body.Len(), err)
	}
	if failure.Status != wantStatus || failure.Code != wantCode || failure.Message != wantMessage || failure.Details != wantDetails {
		t.Fatal("oversized details fallback mutated the input error")
	}
}

func TestReadJSONLimitReportsEnforcedSize(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		label string
	}{{1500, "1500 bytes"}, {256 << 10, "256 KiB"}} {
		t.Run(tc.label, func(t *testing.T) {
			for _, over := range []int{0, 1} {
				// Whitespace fills the allowed body without adding decoder fields.
				body := "{}" + strings.Repeat(" ", int(tc.limit)-2+over)
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				err := ReadJSONLimit(httptest.NewRecorder(), req, &struct{}{}, tc.limit)
				if over == 0 {
					if err != nil {
						t.Fatalf("exact-size body rejected: %v", err)
					}
					continue
				}
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "validation_failed" ||
					failure.Status != http.StatusBadRequest ||
					failure.Message != "The request body is unavailable or exceeds "+tc.label+"." {
					t.Fatalf("oversized-body diagnostic: %v", err)
				}
			}
		})
	}
}
