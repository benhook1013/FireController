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
	jobLogTailBytes     = 2 << 20   // bytes read from the end of the log
	jobLogPageRead      = 256 << 10 // bytes fetched for one page
)

var (
	jobLogReadLimit = 14 * time.Second // whole read, inside the 20 s diagnostic budget
	jobLogTailLimit = 6 * time.Second  // the end of the log is read first
)

// ActionsJobLogLine is one log line and the byte offset where it starts.
type ActionsJobLogLine struct {
	Offset int64
	Text   string
}

// ActionsJobLog is a bounded, read-only view of one job log. An excerpt read
// returns windows around failure lines plus the tail (from a scan start, when
// resuming); a paged read returns whole lines from an offset with the next
// offset to continue.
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
	// An excerpt read scans the end of the log first, then as much of the start
	// as time allows. ResumeOffset is the first unscanned byte (-1 when every
	// byte was scanned); page from it to read the rest.
	ResumeOffset int64
	ScannedBytes int64
	scanFrom     int64 // start of the first whole line scanned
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

// ScanActionsJobLog reads all of r once. Memory stays bounded by the context
// window, the excerpt and page limits, and one buffered line.
func ScanActionsJobLog(r io.Reader, offset int64) (ActionsJobLog, error) {
	out, _, err := scanJobLog(r, 0, offset, false, false)
	return out, err
}

// scanJobLog scans one byte range of a log that starts at base. skipFirst drops
// a leading partial line; cutLast drops a trailing line with no newline because
// the range ended inside it. It returns what it scanned even when the read
// fails, with end as the first byte not covered by a whole scanned line.
func scanJobLog(r io.Reader, base, offset int64, skipFirst, cutLast bool) (ActionsJobLog, int64, error) {
	out := ActionsJobLog{NextOffset: -1, ResumeOffset: -1}
	reader := bufio.NewReaderSize(io.LimitReader(r, jobLogStreamLimit+1), 64<<10)
	var before []ActionsJobLogLine // ring of recent lines for excerpt context
	var tail []ActionsJobLogLine
	var current []ActionsJobLogLine // the open excerpt window
	after, pageBytes := 0, 0
	position := base
	var failure error
	for {
		line, size, err := readJobLogLine(reader)
		whole := err == nil || err == io.EOF && !cutLast
		if size > 0 && skipFirst {
			skipFirst = false
			if whole {
				position += size
				size = 0
			}
		}
		if out.TotalLines == 0 {
			out.scanFrom = position
		}
		if size > 0 && whole {
			start := position
			position += size
			out.TotalLines++
			if position-base > jobLogStreamLimit {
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
			failure = err
			break
		}
	}
	if current != nil {
		out.keepExcerpt(current)
	}
	out.TotalBytes, out.ScannedBytes = position, position-out.scanFrom
	if offset < 0 {
		out.Tail = tail
	}
	return out, position, failure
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

// ReadActionsJobLog reads one job log of the bound repository. GitHub answers
// the API read with a redirect to signed storage; those reads carry no
// credential and use byte ranges. An excerpt read scans the last 2 MiB first,
// then the start for the remaining time, so a slow or huge log still returns
// its final failures and a resume offset instead of nothing. No retry,
// mutation or other job's log is read.
func (g *GitHub) ReadActionsJobLog(ctx context.Context, repository string, repositoryID, jobID, offset, scanFrom int64) (ActionsJobLog, error) {
	if ctx == nil || !validRepositorySelector(repository) || repositoryID <= 0 || jobID <= 0 || offset < -1 || scanFrom < -1 || offset >= 0 && scanFrom >= 0 {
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
	var out ActionsJobLog
	if offset >= 0 {
		out, err = readJobLogPage(ctx, location, offset)
	} else if scanFrom >= 0 {
		out, err = readJobLogExcerptFrom(ctx, location, scanFrom)
	} else {
		out, err = readJobLogExcerpt(ctx, location)
	}
	if err != nil {
		return ActionsJobLog{}, err
	}
	out.JobID = jobID
	return out, nil
}

// jobLogRange reads one byte range. It reports the range start and the whole
// log size; a server without range support answers 200 with the whole log.
func jobLogRange(ctx context.Context, location *url.URL, spec string) (*http.Response, int64, int64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return nil, 0, 0, invalidResponse(false, 0)
	}
	request.Header.Set("User-Agent", "FireController")
	request.Header.Set("Range", spec)
	response, err := jobLogClient.Do(request)
	if err != nil {
		return nil, 0, 0, providerTransportError(ctx, err, false)
	}
	switch response.StatusCode {
	case http.StatusOK:
		return response, 0, response.ContentLength, nil
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		start, total, ok := contentRange(response.Header.Get("Content-Range"))
		if ok {
			return response, start, total, nil
		}
		response.Body.Close()
		return nil, 0, 0, invalidResponse(false, response.StatusCode)
	}
	response.Body.Close()
	return nil, 0, 0, statusError(response, false)
}

// contentRange parses "bytes a-b/total" and "bytes */total".
func contentRange(value string) (int64, int64, bool) {
	spec, ok := strings.CutPrefix(value, "bytes ")
	if !ok {
		return 0, 0, false
	}
	span, size, ok := strings.Cut(spec, "/")
	total, err := strconv.ParseInt(size, 10, 64)
	if !ok || err != nil || total < 0 {
		return 0, 0, false
	}
	if span == "*" {
		return total, total, true
	}
	first, _, ok := strings.Cut(span, "-")
	start, err := strconv.ParseInt(first, 10, 64)
	if !ok || err != nil || start < 0 || start > total {
		return 0, 0, false
	}
	return start, total, true
}

func readJobLogPage(ctx context.Context, location *url.URL, offset int64) (ActionsJobLog, error) {
	response, start, total, err := jobLogRange(ctx, location, "bytes="+strconv.FormatInt(offset, 10)+"-"+strconv.FormatInt(offset+jobLogPageRead-1, 10))
	if err != nil {
		return ActionsJobLog{}, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return ActionsJobLog{TotalBytes: total, NextOffset: -1, ResumeOffset: -1}, nil
	}
	ranged := response.StatusCode == http.StatusPartialContent
	out, end, err := scanJobLog(response.Body, start, offset, false, ranged && start+jobLogPageRead < total)
	if err != nil && len(out.Page) == 0 {
		return ActionsJobLog{}, providerTransportError(ctx, err, false)
	}
	if out.NextOffset < 0 && end < total {
		out.NextOffset = end // the fetched range or the deadline ended first
	}
	if ranged {
		out.TotalBytes = total
	}
	out.ResumeOffset = -1
	return out, nil
}

func readJobLogExcerpt(ctx context.Context, location *url.URL) (ActionsJobLog, error) {
	tailCtx, cancel := context.WithTimeout(ctx, jobLogTailLimit)
	defer cancel()
	response, start, total, err := jobLogRange(tailCtx, location, "bytes=-"+strconv.Itoa(jobLogTailBytes))
	if err != nil {
		return ActionsJobLog{}, err
	}
	if response.StatusCode == http.StatusRequestedRangeNotSatisfiable { // an empty log
		response.Body.Close()
		return ActionsJobLog{NextOffset: -1, ResumeOffset: -1}, nil
	}
	if response.StatusCode == http.StatusOK && response.ContentLength > jobLogTailBytes {
		// Azure Blob storage ignores suffix ranges and sends the whole log; ask
		// again for the explicit last bytes now that the size is known.
		response.Body.Close()
		response, start, total, err = jobLogRange(tailCtx, location, "bytes="+strconv.FormatInt(total-jobLogTailBytes, 10)+"-")
		if err != nil {
			return ActionsJobLog{}, err
		}
	}
	if response.StatusCode == http.StatusOK {
		start = 0
	}
	tail, tailEnd, err := scanJobLog(response.Body, start, -1, start > 0, false)
	response.Body.Close()
	if err != nil && tail.ScannedBytes == 0 {
		return ActionsJobLog{}, providerTransportError(tailCtx, err, false)
	}
	if response.StatusCode == http.StatusOK {
		total = max(total, tailEnd)
	}
	out := tail
	out.TotalBytes, out.ResumeOffset = total, -1
	if start == 0 && err == nil {
		return out, nil
	}
	if err != nil {
		// The end itself could not be read in time: page on from where it stopped.
		out.ResumeOffset = tailEnd
		return out, nil
	}
	// Scan the start of the log, up to the tail's first whole line, with the
	// time that is left; whatever it reaches is kept.
	head := ActionsJobLog{}
	headEnd := int64(0)
	if ctx.Err() == nil && tail.scanFrom > 0 {
		response, _, _, rangeErr := jobLogRange(ctx, location, "bytes=0-"+strconv.FormatInt(tail.scanFrom-1, 10))
		if rangeErr == nil {
			head, headEnd, _ = scanJobLog(response.Body, 0, -1, false, true)
			response.Body.Close()
		}
	}
	if headEnd < tail.scanFrom {
		out.ResumeOffset = headEnd
	}
	out.TotalLines += head.TotalLines
	out.Failures += head.Failures
	out.ScannedBytes += head.ScannedBytes
	// Keep the earliest windows from the start and the latest from the end.
	first := head.Excerpts[:min(JobLogFirstExcerpts, len(head.Excerpts))]
	marks := append([]int64{}, head.MoreMarks...)
	for _, window := range head.Excerpts[len(first):] {
		marks = append(marks, firstFailure(window))
	}
	last := tail.Excerpts
	for len(first)+len(last) > JobLogFirstExcerpts+JobLogLastExcerpts {
		marks = append(marks, firstFailure(last[0]))
		last = last[1:]
	}
	out.Excerpts = append(append([][]ActionsJobLogLine{}, first...), last...)
	out.MoreMarks = append(marks, tail.MoreMarks...)
	if len(out.MoreMarks) > JobLogMaxMarks {
		out.MoreMarks = out.MoreMarks[:JobLogMaxMarks]
	}
	return out, nil
}

// readJobLogExcerptFrom continues an excerpt scan from a resume offset to the
// end of the log, again stopping with a resume offset when time runs out.
func readJobLogExcerptFrom(ctx context.Context, location *url.URL, from int64) (ActionsJobLog, error) {
	response, start, total, err := jobLogRange(ctx, location, "bytes="+strconv.FormatInt(from, 10)+"-")
	if err != nil {
		return ActionsJobLog{}, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return ActionsJobLog{TotalBytes: total, NextOffset: -1, ResumeOffset: -1}, nil
	}
	if response.StatusCode == http.StatusOK {
		start = 0 // no range support: scan from the start, keeping exact offsets
	}
	out, end, err := scanJobLog(response.Body, start, -1, false, false)
	if err != nil && out.ScannedBytes == 0 {
		return ActionsJobLog{}, providerTransportError(ctx, err, false)
	}
	out.ResumeOffset = -1
	if response.StatusCode == http.StatusPartialContent {
		out.TotalBytes = total
	}
	if err != nil {
		out.ResumeOffset = end
	}
	return out, nil
}

func firstFailure(window []ActionsJobLogLine) int64 {
	for _, line := range window {
		if jobLogFailure([]byte(line.Text)) {
			return line.Offset
		}
	}
	return window[0].Offset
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

// The caller's context bounds each read; there is no separate client timeout.
var jobLogClient = &http.Client{
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}
