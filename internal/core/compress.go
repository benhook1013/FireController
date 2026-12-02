package core

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
)

var gzipWriters = sync.Pool{New: func() any {
	writer, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return writer
}}

// CompressJSON gzips application/json responses for clients that ask for
// gzip. Event streams and other media types are untouched. Negotiable JSON
// responses vary by Accept-Encoding even when sent without compression.
func CompressJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &jsonGzipWriter{ResponseWriter: w, head: r.Method == http.MethodHead, wantsGzip: AcceptsGzip(r.Header.Values("Accept-Encoding"))}
		defer writer.close()
		next.ServeHTTP(writer, r)
		if writer.head && !writer.decided {
			writer.WriteHeader(http.StatusOK)
		}
	})
}

type jsonGzipWriter struct {
	http.ResponseWriter
	decided   bool
	wantsGzip bool
	head      bool
	headGzip  bool
	gz        *gzip.Writer
}

func (w *jsonGzipWriter) decide(status int) {
	if w.decided {
		return
	}
	w.decided = true
	header := w.Header()
	media, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	if media != "application/json" || header.Get("Content-Encoding") != "" || status < 200 || status == http.StatusNoContent || status == http.StatusResetContent {
		return
	}
	if status == http.StatusPartialContent || header.Get("Content-Range") != "" || strings.HasPrefix(strings.TrimSpace(header.Get("ETag")), `"`) {
		return
	}
	header.Add("Vary", "Accept-Encoding")
	if status == http.StatusNotModified || !w.wantsGzip {
		return
	}
	header.Set("Content-Encoding", "gzip")
	header.Del("Content-Length")
	if w.head {
		w.headGzip = true
		return
	}
	w.gz = gzipWriters.Get().(*gzip.Writer)
	w.gz.Reset(w.ResponseWriter)
}

func (w *jsonGzipWriter) WriteHeader(status int) {
	if status < 100 || status >= 200 || status == http.StatusSwitchingProtocols {
		w.decide(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *jsonGzipWriter) Write(data []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	// Let the real server sniff and measure identity responses. It
	// suppresses HEAD bodies itself, including when content is untyped.
	if w.headGzip {
		return len(data), nil
	}
	if w.gz != nil {
		return w.gz.Write(data)
	}
	return w.ResponseWriter.Write(data)
}

func (w *jsonGzipWriter) FlushError() error {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.gz != nil {
		if err := w.gz.Flush(); err != nil {
			return err
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *jsonGzipWriter) Flush() { _ = w.FlushError() }

// Unwrap lets http.ResponseController reach deadlines on the real writer.
func (w *jsonGzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *jsonGzipWriter) close() {
	if w.gz == nil {
		return
	}
	_ = w.gz.Close()
	w.gz.Reset(io.Discard)
	gzipWriters.Put(w.gz)
	w.gz = nil
}

// AcceptsGzip reports whether an Accept-Encoding list prefers gzip at least as
// much as identity, honouring q=0 exclusions and the wildcard.
func AcceptsGzip(fields []string) bool {
	gzipQ, wildcardQ, identityQ := -1, -1, -1
	for _, field := range fields {
		for _, item := range strings.Split(field, ",") {
			parts := strings.Split(item, ";")
			var quality *int
			switch strings.ToLower(strings.TrimSpace(parts[0])) {
			case "gzip":
				quality = &gzipQ
			case "*":
				quality = &wildcardQ
			case "identity":
				quality = &identityQ
			default:
				continue
			}
			q := 1000
			if len(parts) == 2 {
				key, value, ok := strings.Cut(strings.TrimSpace(parts[1]), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
					q = 0
				} else {
					q = encodingQuality(strings.TrimSpace(value))
				}
			} else if len(parts) > 2 {
				q = 0
			}
			// Conflicting or malformed duplicates must not override an exclusion.
			if *quality < 0 || q == 0 || (*quality > 0 && q > *quality) {
				*quality = q
			}
		}
	}
	if gzipQ < 0 {
		gzipQ = wildcardQ
	}
	if identityQ < 0 {
		identityQ = 1000
		if wildcardQ == 0 {
			identityQ = 0
		}
	}
	// Preserve the existing identity fallback when gzip is unavailable.
	return gzipQ > 0 && identityQ <= gzipQ
}

// Parse the HTTP qvalue grammar, not floats (which accept NaN and exponents).
// Invalid qualities are treated as unacceptable.
func encodingQuality(value string) int {
	whole, fraction, _ := strings.Cut(value, ".")
	if (whole != "0" && whole != "1") || len(fraction) > 3 {
		return 0
	}
	q := 0
	for _, digit := range fraction {
		if digit < '0' || digit > '9' || (whole == "1" && digit != '0') {
			return 0
		}
		q = q*10 + int(digit-'0')
	}
	for i := len(fraction); i < 3; i++ {
		q *= 10
	}
	if whole == "1" {
		return 1000
	}
	return q
}
