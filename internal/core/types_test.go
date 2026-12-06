package core

import (
	"encoding/json"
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
		response.RequestID != "request_existing" || w.Header().Get("X-Request-ID") != response.RequestID {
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
					Error Error `json:"error"`
				}
				err := json.Unmarshal(w.Body.Bytes(), &response)
				if w.Code != http.StatusInternalServerError || w.Body.Len() >= 1024 || err != nil || response.Error.Code != fallback {
					t.Fatalf("over-limit body did not use its bounded fallback: status=%d bytes=%d code=%q err=%v", w.Code, w.Body.Len(), response.Error.Code, err)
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

func TestWriteErrorDropsOnlyOversizedDetails(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("X-Request-ID", "request_boundary")
	failure := &Error{
		Code: "idempotency_conflict", Message: "Use a different mutation key.",
		Status: http.StatusConflict, Details: strings.Repeat("x", MaxResponseBytes),
	}
	WriteError(w, failure)
	var response struct {
		Error     Error  `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != failure.Status ||
		response.Error.Code != failure.Code || response.Error.Message != failure.Message ||
		response.Error.Details != nil || failure.Details == nil || response.RequestID != "request_boundary" || w.Body.Len() >= 1024 {
		t.Fatalf("oversized details did not preserve the bounded error envelope: status=%d bytes=%d err=%v", w.Code, w.Body.Len(), err)
	}
}
