package core

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompressJSONOnlyForGzipClientsAndJSON(t *testing.T) {
	body := strings.Repeat("compressible value ", 200)
	handler := CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			WriteJSON(w, http.StatusOK, map[string]string{"body": body})
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keepalive\n\n")
			http.NewResponseController(w).Flush()
		case "/error":
			WriteError(w, Fail("not_found", "missing", http.StatusNotFound))
		}
	}))
	get := func(path, encoding string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if encoding != "" {
			request.Header.Set("Accept-Encoding", encoding)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}

	compressed := get("/json", "gzip, br")
	if compressed.Header().Get("Content-Encoding") != "gzip" || compressed.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("headers = %v", compressed.Header())
	}
	wire := compressed.Body.Len()
	reader, err := gzip.NewReader(compressed.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(decoded), body) || wire >= len(decoded) {
		t.Fatalf("decoded %d bytes from %d (%v)", len(decoded), wire, err)
	}

	for _, encoding := range []string{"", "identity", "gzip;q=0", "*;q=0"} {
		plain := get("/json", encoding)
		if plain.Result().Header.Get("Vary") != "Accept-Encoding" || plain.Header().Get("Content-Encoding") != "" || !strings.Contains(plain.Body.String(), body) {
			t.Fatalf("%q: unexpected compression %v", encoding, plain.Header())
		}
	}
	stream := get("/stream", "gzip")
	if stream.Header().Get("Vary") != "" || stream.Header().Get("Content-Encoding") != "" || stream.Body.String() != ": keepalive\n\n" || !stream.Flushed {
		t.Fatalf("stream was altered: %v %q", stream.Header(), stream.Body.String())
	}
	failure := get("/error", "gzip")
	if failure.Code != http.StatusNotFound || failure.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("error response = %d %v", failure.Code, failure.Header())
	}
}

func TestCompressJSONCommitsFinalHeaders(t *testing.T) {
	for _, step := range []string{"early hints", "flush first", "reset content"} {
		t.Run(step, func(t *testing.T) {
			const body = `{"ok":true}`
			server := httptest.NewServer(CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch step {
				case "early hints":
					w.WriteHeader(http.StatusEarlyHints)
				case "flush first":
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
						return
					}
				case "reset content":
					w.WriteHeader(http.StatusResetContent)
					return
				}
				_, _ = io.WriteString(w, body)
			})))
			defer server.Close()
			request, err := http.NewRequest(http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Accept-Encoding", "gzip")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if step == "reset content" {
				raw, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != http.StatusResetContent || len(raw) != 0 || response.Header.Get("Content-Encoding") != "" {
					t.Fatalf("reset response: status=%d headers=%v body=%q err=%v", response.StatusCode, response.Header, raw, err)
				}
				return
			}
			if response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "gzip" {
				t.Fatalf("response = %d %v", response.StatusCode, response.Header)
			}
			reader, err := gzip.NewReader(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			raw, err := io.ReadAll(reader)
			if err != nil || string(raw) != body {
				t.Fatalf("decoded JSON = %q, %v", raw, err)
			}
		})
	}
}

func TestWriteJSONRefusesResponsesOverTheServiceCeiling(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteJSON(recorder, http.StatusOK, map[string]string{"body": strings.Repeat("x", MaxResponseBytes)})
	if recorder.Code != http.StatusInternalServerError || !strings.Contains(recorder.Body.String(), `"response_too_large"`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String()[:min(200, recorder.Body.Len())])
	}
}
