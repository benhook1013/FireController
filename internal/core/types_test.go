package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
