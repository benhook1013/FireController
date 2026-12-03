package core

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func TestCompressJSONPreservesRepresentationSemantics(t *testing.T) {
	for _, test := range []struct {
		name, method, tag, contentRange string
		status                          int
		compressed                      bool
	}{
		{"partial", http.MethodGet, "", "bytes 0-1/20", 206, false},
		{"range-header", http.MethodGet, "", "bytes 0-1/20", 200, false},
		{"strong", http.MethodGet, `"identity-tag"`, "", 200, false},
		{"weak", http.MethodGet, `W/"logical-tag"`, "", 200, true},
		{"head", http.MethodHead, "", "", 200, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", "2")
				if test.tag != "" {
					w.Header().Set("ETag", test.tag)
				}
				if test.contentRange != "" {
					w.Header().Set("Content-Range", test.contentRange)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, "{}")
			}))
			r := httptest.NewRequest(test.method, "/", nil)
			r.Header.Set("Accept-Encoding", "gzip")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			headers := w.Result().Header
			if (headers.Get("Content-Encoding") == "gzip") != test.compressed || (headers.Get("Vary") == "Accept-Encoding") != test.compressed || headers.Get("ETag") != test.tag || headers.Get("Content-Range") != test.contentRange {
				t.Fatal(headers)
			}
			if test.method == http.MethodHead && w.Body.Len() != 0 {
				t.Fatal("HEAD emitted a body")
			}
			if !test.compressed && (w.Body.String() != "{}" || headers.Get("Content-Length") != "2") {
				t.Fatal("identity representation changed")
			}
		})
	}
}

func TestCompressJSONConditionalResponseRetainsNegotiatedVary(t *testing.T) {
	for _, accepted := range []string{"gzip", "identity"} {
		t.Run(accepted, func(t *testing.T) {
			server := httptest.NewServer(CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const tag = `W/"logical-tag"`
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", tag)
				w.Header().Add("Vary", "Origin")
				if r.Header.Get("If-None-Match") == tag {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				_, _ = io.WriteString(w, "{}")
			})))
			defer server.Close()
			var successfulVary string
			for _, conditional := range []bool{false, true} {
				req, err := http.NewRequest(http.MethodGet, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Encoding", accepted)
				if conditional {
					req.Header.Set("If-None-Match", `W/"logical-tag"`)
				}
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				vary := strings.Join(resp.Header.Values("Vary"), ",")
				if conditional {
					if resp.StatusCode != http.StatusNotModified || vary != successfulVary || resp.Header.Get("Content-Encoding") != "" || len(data) != 0 {
						t.Fatalf("conditional response changed selection or added a body: %d %v %d bytes", resp.StatusCode, resp.Header, len(data))
					}
				} else {
					if resp.StatusCode != http.StatusOK || !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
						t.Fatalf("missing successful representation selection: %d %v", resp.StatusCode, resp.Header)
					}
					successfulVary = vary
				}
			}
		})
	}
}

func TestCompressJSONHEADPreservesOrdinaryWireHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, content, encoding, advertisedType, body, vary string
	}{
		{"sniffed HTML", "", "gzip", "text/html; charset=utf-8", "<html>ok</html>", ""},
		{"identity JSON", "application/json", "identity", "application/json", `{"ok":true}`, "Accept-Encoding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.content != "" {
					w.Header().Set("Content-Type", tc.content)
				}
				_, _ = io.WriteString(w, tc.body)
			})))
			defer server.Close()
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequestWithContext(t.Context(), method, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Encoding", tc.encoding)
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != tc.advertisedType ||
					resp.Header.Get("Vary") != tc.vary || resp.Header.Get("Content-Encoding") != "" ||
					resp.Header.Get("Content-Length") != strconv.Itoa(len(tc.body)) {
					t.Fatalf("%s lost representation headers: %v", method, resp.Header)
				}
				if method == http.MethodHead && len(body) != 0 || method == http.MethodGet && string(body) != tc.body {
					t.Fatalf("%s: unexpected body %q", method, body)
				}
			}
		})
	}
}

func TestAcceptsGzipQuality(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		want   bool
	}{
		{"identity preferred by default", []string{"gzip;q=0.500"}, false},
		{"fractional tie prefers gzip", []string{"gzip;q=0.5, identity;q=0.50"}, true},
		{"greater fractional gzip quality", []string{"gzip;q=0.51, identity;q=0.509"}, true},
		{"smaller fractional gzip quality", []string{"gzip;q=0.50, identity;q=0.509"}, false},
		{"quality above one invalid", []string{"gzip;q=1.5, identity;q=0"}, false},
		{"missing leading zero invalid", []string{"gzip;q=.5, identity;q=0"}, false},
		{"empty parameter invalid", []string{"gzip;, identity;q=0"}, false},
		{"excess fractional precision invalid", []string{"gzip;q=0.5000, identity;q=0"}, false},
		{"explicit identity exclusion", []string{"gzip, identity;q=0"}, true},
		{"first exclusion survives duplicate", []string{"gzip;q=0, gzip"}, false},
		{"later exclusion wins", []string{"gzip, gzip;q=0"}, false},
		{"malformed duplicate cannot restore gzip", []string{"gzip, gzip;q=bogus"}, false},
		{"quality improves across positive duplicates", []string{"gzip;q=0.2, GZIP;Q=0.6, identity;q=0.5"}, true},
		{"wildcard uses explicit identity", []string{"*;q=0.8, identity;q=0.2"}, true},
		{"explicit gzip overrides wildcard", []string{"*, gzip;q=0"}, false},
		{"multiple header fields", []string{"br, gzip;q=0.7", "identity;q=0.4"}, true},
		{"multiple header fields preserve exclusion", []string{"gzip;q=0", "gzip, identity;q=0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AcceptsGzip(tc.fields); got != tc.want {
				t.Errorf("AcceptsGzip(%q) = %t, want %t", tc.fields, got, tc.want)
			}
		})
	}
}
