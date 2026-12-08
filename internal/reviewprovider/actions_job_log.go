package reviewprovider

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Job logs are plain text that GitHub serves only whole, from a short-lived
// signed storage URL. The log is streamed once and never held in memory: the
// scan keeps a small window of recent lines and a bounded result.
const (
	JobLogLineBytes     = 400      // longer lines are cut, marked with "…"
	JobLogFirstExcerpts = 2        // earliest failure windows kept
	JobLogLastExcerpts  = 4        // latest failure windows kept
	JobLogWindowLines   = 80       // lines in one failure window
	JobLogContextBefore = 25       // lines kept before a failure line
	JobLogContextAfter  = 15       // lines kept after a failure line
	JobLogTailLines     = 40       // last lines always returned by an excerpt read
	JobLogPageBytes     = 32 << 10 // text in one paged read
	JobLogMaxMarks      = 50       // further failure-line offsets listed
	jobLogStreamLimit   = 128 << 20
	jobLogReadLimit     = 15 * time.Second
)

// ActionsJobLogLine is one log line and the byte offset where it starts.
type ActionsJobLogLine struct {
	Offset int64
	Text   string
}

// ActionsJobLog is a bounded, read-only view of one job log. An excerpt read
// (Offset < 0) returns windows around failure lines plus the tail; a paged read
// returns whole lines from Offset with the next offset to continue.
type ActionsJobLog struct {
	JobID      int64
	TotalBytes int64
	TotalLines int64
	Truncated  bool // the stream stopped at the safety limit
	Failures   int64
	Excerpts   [][]ActionsJobLogLine
	MoreMarks  []int64 // first-failure offsets of windows left out between the earliest and latest
	Tail       []ActionsJobLogLine
	Page       []ActionsJobLogLine
	NextOffset int64 // -1 when the page reached the end
}

var jobLogMarkers = [][]byte{[]byte("##[error]"), []byte("FAILURE:"), []byte("* What went wrong:"), []byte(" FAILED"), []byte("Error: "), []byte("error: ")}

func jobLogFailure(line []byte) bool {
	for _, marker := range jobLogMarkers {
		if bytes.Contains(line, marker) {
			return true
		}
	}
	return false
}

func jobLogText(line []byte) string {
	line = bytes.TrimRight(line, "\r\n")
	if len(line) > JobLogLineBytes {
		cut := JobLogLineBytes
		for cut > 0 && line[cut]&0xC0 == 0x80 { // keep UTF-8 whole
			cut--
		}
		return strings.ToValidUTF8(string(line[:cut]), "�") + "…"
	}
	return strings.ToValidUTF8(string(line), "�")
}

// ScanActionsJobLog reads r once. Memory stays bounded by the context window,
// the excerpt and page limits, and one buffered line.
func ScanActionsJobLog(r io.Reader, offset int64) (ActionsJobLog, error) {
	out := ActionsJobLog{NextOffset: -1}
	reader := bufio.NewReaderSize(io.LimitReader(r, jobLogStreamLimit+1), 64<<10)
	var before []ActionsJobLogLine // ring of recent lines for excerpt context
	var tail []ActionsJobLogLine
	var current []ActionsJobLogLine // the open excerpt window
	after, pageBytes := 0, 0
	var position int64
	for {
		line, size, err := readJobLogLine(reader)
		if size > 0 {
			start := position
			position += size
			out.TotalLines++
			if position > jobLogStreamLimit {
				out.Truncated = true
				break
			}
			if offset >= 0 {
				if start >= offset && out.NextOffset < 0 {
					text := jobLogText(line)
					if pageBytes > 0 && pageBytes+len(text) > JobLogPageBytes {
						out.NextOffset = start
					} else {
						out.Page = append(out.Page, ActionsJobLogLine{start, text})
						pageBytes += len(text) + 1
					}
				}
			} else {
				entry := ActionsJobLogLine{start, jobLogText(line)}
				failure := jobLogFailure(line)
				if failure {
					out.Failures++
				}
				switch {
				case current != nil:
					current = append(current, entry)
					if failure {
						after = JobLogContextAfter
					} else {
						after--
					}
				case failure:
					current = append(append([]ActionsJobLogLine{}, before...), entry)
					after = JobLogContextAfter
				}
				if current != nil && (after == 0 || len(current) >= JobLogWindowLines) {
					out.keepExcerpt(current)
					current, before = nil, nil
				} else if current == nil {
					before = append(before, entry)
					if len(before) > JobLogContextBefore {
						before = before[1:]
					}
				}
				tail = append(tail, entry)
				if len(tail) > JobLogTailLines {
					tail = tail[1:]
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return ActionsJobLog{}, err
		}
	}
	if current != nil {
		out.keepExcerpt(current)
	}
	out.TotalBytes = position
	if offset < 0 {
		out.Tail = tail
	}
	return out, nil
}

// keepExcerpt keeps the earliest windows and a ring of the latest; a window
// dropped from the middle leaves its first failure line's offset for paging.
func (out *ActionsJobLog) keepExcerpt(window []ActionsJobLogLine) {
	out.Excerpts = append(out.Excerpts, window)
	if len(out.Excerpts) <= JobLogFirstExcerpts+JobLogLastExcerpts {
		return
	}
	dropped := out.Excerpts[JobLogFirstExcerpts]
	for _, line := range dropped {
		if jobLogFailure([]byte(line.Text)) {
			if len(out.MoreMarks) < JobLogMaxMarks {
				out.MoreMarks = append(out.MoreMarks, line.Offset)
			}
			break
		}
	}
	out.Excerpts = append(out.Excerpts[:JobLogFirstExcerpts], out.Excerpts[JobLogFirstExcerpts+1:]...)
}

// readJobLogLine returns one line's kept prefix and its full length. The rest
// of an over-long line is discarded but still counted, so offsets stay exact.
func readJobLogLine(r *bufio.Reader) ([]byte, int64, error) {
	var line []byte
	var size int64
	for {
		chunk, err := r.ReadSlice('\n')
		size += int64(len(chunk))
		if keep := 2*JobLogLineBytes - len(line); keep > 0 {
			line = append(line, chunk[:min(keep, len(chunk))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, size, err
	}
}

// ReadActionsJobLog streams one job log of the bound repository. GitHub answers
// the API read with a redirect to signed storage; that second read carries no
// credential. No retry, mutation or other job's log is read.
func (g *GitHub) ReadActionsJobLog(ctx context.Context, repository string, repositoryID, jobID, offset int64) (ActionsJobLog, error) {
	if ctx == nil || !validRepositorySelector(repository) || repositoryID <= 0 || jobID <= 0 || offset < -1 {
		return ActionsJobLog{}, invalidSelector()
	}
	if g == nil || g.httpClient == nil || !validBaseURL(g.baseURL) {
		return ActionsJobLog{}, providerError("provider_unavailable", "The provider adapter is unavailable.", 0, 0, false)
	}
	ctx, cancel := context.WithTimeout(ctx, jobLogReadLimit)
	defer cancel()
	_, headers, status, err := g.requestBytes(ctx, http.MethodGet, "/repos/"+repository+"/actions/jobs/"+strconv.FormatInt(jobID, 10)+"/logs", nil, nil)
	if err != nil {
		return ActionsJobLog{}, err
	}
	if status != http.StatusFound && status != http.StatusTemporaryRedirect {
		return ActionsJobLog{}, statusError(&http.Response{StatusCode: status, Header: headers}, false)
	}
	location, err := url.Parse(headers.Get("Location"))
	if err != nil || !g.jobLogStorage(location) {
		return ActionsJobLog{}, invalidResponse(false, status)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return ActionsJobLog{}, invalidResponse(false, status)
	}
	request.Header.Set("User-Agent", "FireController")
	response, err := jobLogClient.Do(request)
	if err != nil {
		return ActionsJobLog{}, providerTransportError(ctx, err, false)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ActionsJobLog{}, statusError(response, false)
	}
	out, err := ScanActionsJobLog(response.Body, offset)
	if err != nil {
		return ActionsJobLog{}, providerTransportError(ctx, err, false)
	}
	out.JobID = jobID
	return out, nil
}

// Signed log storage is HTTPS on GitHub's result stores; a test server on the
// API host is also accepted.
func (g *GitHub) jobLogStorage(location *url.URL) bool {
	if location == nil || location.User != nil || location.Host == "" {
		return false
	}
	host := strings.ToLower(location.Hostname())
	if location.Scheme == "https" && (strings.HasSuffix(host, ".blob.core.windows.net") || strings.HasSuffix(host, ".actions.githubusercontent.com")) {
		return true
	}
	base, err := url.Parse(g.baseURL)
	return err == nil && base.Host == location.Host && base.Scheme == location.Scheme
}

var jobLogClient = &http.Client{
	Timeout: jobLogReadLimit,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}
