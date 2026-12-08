package reviewprovider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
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
			_, _ = w.Write([]byte(log))
		default:
			t.Error("unexpected read", r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	got, err := testGitHub(server, "synthetic-secret").ReadActionsJobLog(t.Context(), "owner/repo", 20, 77, -1)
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
