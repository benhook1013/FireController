package reviewprovider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func jobLogFixture(lines int, failures map[int]string) string {
	var b strings.Builder
	for i := 0; i < lines; i++ {
		if text, ok := failures[i]; ok {
			fmt.Fprintf(&b, "%s\n", text)
		} else {
			fmt.Fprintf(&b, "2026-12-07T23:40:00Z line %d\n", i)
		}
	}
	return b.String()
}

func TestScanActionsJobLogKeepsEarliestAndLatestFailureWindowsAndTail(t *testing.T) {
	failures := map[int]string{}
	for i := 0; i < 10; i++ {
		failures[1000+i*1000] = fmt.Sprintf("##[error]failure %d", i)
	}
	failures[9500] = "> Task :service:spotlessJavaCheck FAILED " + strings.Repeat("x", 2000)
	log := jobLogFixture(12000, failures)
	got, err := ScanActionsJobLog(strings.NewReader(log), -1)
	if err != nil || got.TotalBytes != int64(len(log)) || got.TotalLines != 12000 || got.Failures != 11 || got.Truncated {
		t.Fatal(got.TotalBytes, got.TotalLines, got.Failures, err)
	}
	if len(got.Excerpts) != JobLogFirstExcerpts+JobLogLastExcerpts || len(got.MoreMarks) != 5 || len(got.Tail) != JobLogTailLines {
		t.Fatal(len(got.Excerpts), len(got.MoreMarks), len(got.Tail))
	}
	if !strings.Contains(got.Excerpts[0][JobLogContextBefore].Text, "failure 0") || !strings.Contains(got.Excerpts[5][JobLogContextBefore].Text, "failure 9") {
		t.Fatal("windows are not the earliest and latest failures")
	}
	for _, window := range got.Excerpts {
		for _, line := range window {
			if len(line.Text) > JobLogLineBytes+len("…") || !strings.HasPrefix(log[line.Offset:], strings.TrimSuffix(line.Text, "…")) {
				t.Fatal("line offset or cut is wrong", line.Offset)
			}
		}
	}
	if !strings.HasPrefix(log[got.MoreMarks[0]:], "##[error]failure 2") {
		t.Fatal("dropped window offset is not its failure line")
	}
}

func TestScanActionsJobLogPagesWholeLinesFromOffset(t *testing.T) {
	log := jobLogFixture(5000, nil)
	offset := int64(strings.Index(log, "line 100\n")) - int64(len("2026-12-07T23:40:00Z "))
	got, err := ScanActionsJobLog(strings.NewReader(log), offset)
	if err != nil || len(got.Page) == 0 || got.Page[0].Offset != offset || got.NextOffset <= offset || got.Excerpts != nil || got.Tail != nil {
		t.Fatal(got.NextOffset, err)
	}
	size := 0
	for _, line := range got.Page {
		size += len(line.Text) + 1
	}
	if size > JobLogPageBytes || !strings.HasPrefix(log[got.NextOffset:], "2026-12-07T23:40:00Z line ") {
		t.Fatal("page is not bounded whole lines", size)
	}
	end, _ := ScanActionsJobLog(strings.NewReader(log), int64(len(log))-10)
	if end.NextOffset != -1 {
		t.Fatal("last page should end the log")
	}
}

func TestReadActionsJobLogFollowsOneRedirectWithoutCredential(t *testing.T) {
	log := jobLogFixture(100, map[int]string{50: "##[error]Process completed with exit code 1."})
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/actions/jobs/77/logs":
			if r.Header.Get("Authorization") != "Bearer synthetic-secret" {
				t.Error("API read without credential")
			}
			http.Redirect(w, r, server.URL+"/storage/job-logs.txt?sig=PRIVATE", http.StatusFound)
		case "/storage/job-logs.txt":
			if r.Header.Get("Authorization") != "" {
				t.Error("credential sent to log storage")
			}
			http.ServeContent(w, r, "job-logs.txt", time.Time{}, strings.NewReader(log))
		default:
			t.Error("unexpected read", r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	got, err := testGitHub(server, "synthetic-secret").ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, -1, -1)
	if err != nil || got.JobID != 77 || got.Failures != 1 || len(got.Excerpts) != 1 || got.TotalBytes != int64(len(log)) {
		t.Fatal(got, err)
	}
	if !testGitHub(server, "x").jobLogStorage(mustURL(t, "https://productionresultssa19.blob.core.windows.net/a")) || testGitHub(server, "x").jobLogStorage(mustURL(t, "https://evil.example/a")) || testGitHub(server, "x").jobLogStorage(mustURL(t, "http://x.blob.core.windows.net/a")) {
		t.Fatal("storage host check is wrong")
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	value, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// logStorage serves a job log with byte ranges; slowHead makes any range that
// starts at byte 0 of a log bigger than the tail read hang until canceled.
func logStorage(t *testing.T, log string, slowHead bool) (*GitHub, func()) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/actions/jobs/77/logs":
			http.Redirect(w, r, server.URL+"/storage/job-logs.txt", http.StatusFound)
		case "/storage/job-logs.txt":
			if slowHead && strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(log)/2, len(log)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte(log[:1000]))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=-") {
				r.Header.Del("Range") // like Azure Blob storage: no suffix ranges
			}
			http.ServeContent(w, r, "job-logs.txt", time.Time{}, strings.NewReader(log))
		default:
			http.NotFound(w, r)
		}
	}))
	return testGitHub(server, "synthetic-secret"), server.Close
}

func TestReadActionsJobLogScansTheEndFirstAndJoinsTheStartExactly(t *testing.T) {
	failures := map[int]string{100: "##[error]early failure", 30000: "FAILURE: Build failed with an exception."}
	log := jobLogFixture(30100, failures) // about 1.1 MiB: start and end ranges both read
	big := strings.Repeat("2026-12-07T23:40:00Z padding line for a big log\n", 60000)
	log = log[:len(log)/2] + big + log[len(log)/2:]
	g, stop := logStorage(t, log, false)
	defer stop()
	got, err := g.ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, -1, -1)
	if err != nil || got.ResumeOffset != -1 || got.TotalBytes != int64(len(log)) || got.ScannedBytes != int64(len(log)) || got.Failures != 2 || len(got.Excerpts) != 2 {
		t.Fatal(got.ResumeOffset, got.TotalBytes, got.ScannedBytes, got.Failures, len(got.Excerpts), err)
	}
	if !strings.Contains(got.Excerpts[0][JobLogContextBefore].Text, "early failure") || !strings.Contains(got.Excerpts[1][JobLogContextBefore].Text, "Build failed") || !strings.HasSuffix(log, got.Tail[len(got.Tail)-1].Text+"\n") {
		t.Fatal("excerpts or tail are wrong")
	}
	for _, window := range got.Excerpts {
		for _, line := range window {
			if !strings.HasPrefix(log[line.Offset:], line.Text) {
				t.Fatal("offset drift at", line.Offset)
			}
		}
	}
}

func TestReadActionsJobLogReturnsTheEndAndAResumeOffsetWhenTheStartIsSlow(t *testing.T) {
	jobLogReadLimit, jobLogTailLimit = time.Second, 500*time.Millisecond
	defer func() { jobLogReadLimit, jobLogTailLimit = 14*time.Second, 6*time.Second }()
	log := strings.Repeat("2026-12-07T23:40:00Z early line\n", 100000) + "##[error]Process completed with exit code 1.\n"
	g, stop := logStorage(t, log, true)
	defer stop()
	got, err := g.ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, -1, -1)
	if err != nil || got.Failures != 1 || len(got.Excerpts) != 1 || got.ResumeOffset < 0 || got.ResumeOffset > 1000 || got.TotalBytes != int64(len(log)) {
		t.Fatal(got.Failures, len(got.Excerpts), got.ResumeOffset, got.TotalBytes, err)
	}
	// Resuming scans the unscanned middle for failures from that offset.
	middle := strings.Index(log, "early line\n") + len("early line\n")
	resumed, err := g.ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, -1, int64(middle))
	if err != nil || resumed.ResumeOffset != -1 || resumed.Failures != 1 || resumed.TotalBytes != int64(len(log)) || resumed.ScannedBytes != int64(len(log)-middle) {
		t.Fatal(resumed.ResumeOffset, resumed.Failures, resumed.ScannedBytes, err)
	}
}

func TestReadActionsJobLogPagesWithARangeFromAnyOffset(t *testing.T) {
	log := jobLogFixture(200000, nil) // about 7 MiB
	g, stop := logStorage(t, log, false)
	defer stop()
	offset := int64(strings.Index(log, "line 150000\n")) - int64(len("2026-12-07T23:40:00Z "))
	got, err := g.ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, offset, -1)
	if err != nil || len(got.Page) == 0 || got.Page[0].Offset != offset || got.NextOffset <= offset || got.TotalBytes != int64(len(log)) {
		t.Fatal(got.NextOffset, got.TotalBytes, err)
	}
	if !strings.HasPrefix(log[got.NextOffset:], "2026-12-07T23:40:00Z line ") {
		t.Fatal("next offset is not a line start")
	}
	end, err := g.ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, int64(len(log)), -1)
	if err != nil || len(end.Page) != 0 || end.NextOffset != -1 {
		t.Fatal("reading past the end should be an empty last page", end.NextOffset, err)
	}
}
