package client

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MessageWaitDefaultLimit   = 20
	MessageWaitDefaultSeconds = 300
	MessageWaitMaxLimit       = 100
	MessageWaitMaxSeconds     = 900
	messageWaitFrameBytes     = 1 << 20
)

// ValidateMessageWait validates explicit wait arguments. Adapters call this
// before credentials or network access; typed-client zero defaults are normalized
// separately before applying the same strict bounds.
func ValidateMessageWait(cursor string, limit, waitSeconds int) error {
	if !validOpaqueCursor(cursor) || limit < 1 || limit > MessageWaitMaxLimit || waitSeconds < 1 || waitSeconds > MessageWaitMaxSeconds {
		return validation()
	}
	return nil
}

// MessageWaitBudget returns the total budget for validated explicit wait seconds.
func MessageWaitBudget(waitSeconds int) time.Duration {
	return time.Duration(waitSeconds)*time.Second + requestTimeout
}

var errMessageWaitExpired = errors.New("message wait expired")

// WaitForMessages owns one incoming-message stream until the first page with
// message.sent or assignment events or a quiet timeout. It never acknowledges messages and
// reconnects within the original call budget; the caller retains its cursor if any error occurs. Typed zero
// limit/waitSeconds select 20 events and 300 seconds respectively.
func (c *Client) WaitForMessages(ctx context.Context, cursor string, limit, waitSeconds int) (MessageEventPage, error) {
	return c.waitForMessages(ctx, cursor, limit, waitSeconds, false)
}

// WaitForWakeEvents is WaitForMessages that also returns job.ready: a job
// assigned to this worker became ready to start (active). Wake helpers use it
// so that assigning parked, blocked or completed work wakes nobody. It needs a
// server that accepts include_ready.
func (c *Client) WaitForWakeEvents(ctx context.Context, cursor string, limit, waitSeconds int) (MessageEventPage, error) {
	return c.waitForMessages(ctx, cursor, limit, waitSeconds, true)
}

func (c *Client) waitForMessages(ctx context.Context, cursor string, limit, waitSeconds int, includeReady bool) (MessageEventPage, error) {
	if limit == 0 {
		limit = MessageWaitDefaultLimit
	}
	if waitSeconds == 0 {
		waitSeconds = MessageWaitDefaultSeconds
	}
	query := url.Values{"limit": {strconv.Itoa(limit)}, "include_assignments": {"true"}}
	if includeReady {
		query.Set("include_ready", "true")
	}
	var previous int64
	var result MessageEventPage
	last, timedOut, err := c.waitOnStream(ctx, cursor, limit, waitSeconds, query, func(frame messageWaitFrame) (string, bool, error) {
		if frame.event != "message-events" {
			return "", false, invalidResponse()
		}
		var page MessageEventPage
		if decodeResponse([]byte(frame.data), &page) != nil || page.Items == nil || len(page.Items) > limit || !validOpaqueCursor(page.Cursor) || page.Cursor != frame.id || page.TimedOut || page.HasMore && len(page.Items) == 0 || c.hasSensitive(&page) {
			return "", false, invalidResponse()
		}
		sent := make([]MessageEvent, 0, len(page.Items))
		for _, item := range page.Items {
			if !c.validMessageEvent(item) || item.Sequence <= previous {
				return "", false, invalidResponse()
			}
			previous = item.Sequence
			if item.Type == "message.sent" || item.Type == "job.assigned" || item.Type == "job.unassigned" || includeReady && item.Type == "job.ready" {
				sent = append(sent, item)
			}
		}
		if len(sent) == 0 {
			return page.Cursor, false, nil
		}
		page.Items = sent
		result = page
		return page.Cursor, true, nil
	})
	if err != nil {
		return MessageEventPage{}, err
	}
	if timedOut {
		return MessageEventPage{Items: []MessageEvent{}, Cursor: last, TimedOut: true}, nil
	}
	return result, nil
}

// WaitForHostWake holds this machine's host wake stream (a project manager's
// bearer) until a page with enrolled Codex attention or a quiet timeout. The
// cursor comes from HostWakeAttention with an empty cursor. It shares the
// selected-worker stream's transport, reconnects and bounds.
func (c *Client) WaitForHostWake(ctx context.Context, host, cursor string, limit, waitSeconds int) (HostWakeAttentionPage, error) {
	if !wakeToken(host, 253) {
		return HostWakeAttentionPage{}, validation()
	}
	var last int64
	var result HostWakeAttentionPage
	next, timedOut, err := c.waitOnStream(ctx, cursor, limit, waitSeconds, url.Values{"host": {host}, "limit": {strconv.Itoa(limit)}}, func(frame messageWaitFrame) (string, bool, error) {
		if frame.event != "host-wake" {
			return "", false, invalidResponse()
		}
		var page HostWakeAttentionPage
		if decodeResponse([]byte(frame.data), &page) != nil || page.Items == nil || !validOpaqueCursor(page.NextCursor) || page.NextCursor != frame.id || len(page.Items) > limit || page.HasMore && len(page.Items) != limit {
			return "", false, invalidResponse()
		}
		for _, item := range page.Items {
			if !validHostWakeClaim(HostWakeClaim{WorkerID: item.WorkerID, Kind: item.Kind, Target: item.Target, ClaimGeneration: item.ClaimGeneration}) || item.Sequence <= max(last, item.ClaimGeneration) || item.EventType != "message.sent" && item.EventType != "job.ready" {
				return "", false, invalidResponse()
			}
			last = item.Sequence
		}
		if len(page.Items) == 0 {
			return page.NextCursor, false, nil
		}
		result = page
		return page.NextCursor, true, nil
	})
	if err != nil {
		return HostWakeAttentionPage{}, err
	}
	if timedOut {
		return HostWakeAttentionPage{Items: []HostWakeAttentionItem{}, NextCursor: next}, nil
	}
	return result, nil
}

// waitOnStream owns one event stream (message-events/stream with query) until
// onFrame reports a deliverable page or a quiet timeout after readiness. It
// never acknowledges anything and reconnects within the original call budget
// from the last accepted cursor; the caller retains its cursor on any error.
func (c *Client) waitOnStream(ctx context.Context, cursor string, limit, waitSeconds int, query url.Values, onFrame func(messageWaitFrame) (string, bool, error)) (string, bool, error) {
	if err := ValidateMessageWait(cursor, limit, waitSeconds); err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, contextError(err)
	}
	outer, cancelOuter := context.WithTimeout(ctx, MessageWaitBudget(waitSeconds))
	defer cancelOuter()
	stream, cancelStream := context.WithCancelCause(outer)
	defer cancelStream(context.Canceled)
	readyTimer := time.AfterFunc(requestTimeout, func() { cancelStream(context.DeadlineExceeded) })
	defer readyTimer.Stop()
	var waitTimer *time.Timer
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
	}()
	ready, attached := false, false
	lastCursor := cursor
	wireTotal := 0
	var interruption error
	// A selected timeout is a successful result only after a validated readiness
	// page. Earlier caller cancellation/deadlines always remain errors.
	interrupted := func() (string, bool, error) {
		if err := ctx.Err(); err != nil {
			return "", false, contextError(err)
		}
		if err := outer.Err(); err != nil {
			return "", false, contextError(err)
		}
		if ready && errors.Is(context.Cause(stream), errMessageWaitExpired) {
			if !attached && interruption != nil {
				return "", false, interruption
			}
			return lastCursor, true, nil
		}
		if !ready && interruption != nil && errors.Is(context.Cause(stream), context.DeadlineExceeded) {
			// Establishment expired after reconnectable failures; retain the last
			// safe cause and saved-cursor guidance. Caller/outer expiry wins above.
			return "", false, interruption
		}
		return "", false, contextError(context.Cause(stream))
	}

	// One owned transport is reused only by this call's bounded reconnects.
	ownedTransport := c.transport.Clone()
	defer ownedTransport.CloseIdleConnections()
	ownedClient := *c.http
	ownedClient.Timeout = 0
	ownedClient.Transport = ownedTransport

	readConnection := func() (string, bool, error) {
		attached = false
		u := *c.base
		escaped := strings.TrimRight(u.EscapedPath(), "/")
		for _, segment := range c.projectPath("message-events", "stream") {
			escaped += "/" + url.PathEscape(segment)
		}
		u.Path, _ = url.PathUnescape(escaped)
		u.RawPath = escaped
		q := url.Values{"cursor": {lastCursor}}
		for name, values := range query {
			q[name] = values
		}
		u.RawQuery = q.Encode()
		r, err := http.NewRequestWithContext(stream, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", false, validation()
		}
		r.Header.Set("Accept", "text/event-stream")
		r.Header.Set("X-FC-Inbox-Origin", "controller-v1")
		r.Header.Set("Authorization", "Bearer "+c.token)
		r.Header.Set("X-FC-Instance", c.identity.InstanceID)
		// A manager's ForProject client has no acting worker there.
		if c.identity.WorkerID != "" {
			r.Header.Set("X-FC-Worker", c.identity.WorkerID)
		}
		r.Header.Set("X-FC-Session", c.sessionID)
		response, err := ownedClient.Do(r)
		if err != nil {
			if stream.Err() != nil {
				return interrupted()
			}
			if tlsVerificationFailure(err) {
				return "", false, fail("tls_verification_failed", "The service certificate could not be verified.", "Check the configured service address, TLS and transport before resuming with the saved cursor; messages remain unacknowledged.", 0)
			}
			return "", false, messageWaitConnectionFailure("The service connection failed.")
		}
		defer response.Body.Close()
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			return "", false, fail("redirect_rejected", "The service attempted an unsupported redirect.", "Configure the final service address; credentials are not forwarded through redirects.", response.StatusCode)
		}
		media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if response.StatusCode >= 500 && response.StatusCode < 600 && (err != nil || media != "application/json" || response.Header.Get("Content-Encoding") != "") {
			return "", false, fail("service_unavailable", "The service returned an HTTP server error.", "Retry the wait using the saved cursor, or read the bound-worker inbox; messages remain unacknowledged.", response.StatusCode)
		}
		if err != nil || response.Header.Get("Content-Encoding") != "" {
			return "", false, invalidResponse()
		}
		if response.StatusCode != http.StatusOK {
			if media != "application/json" {
				return "", false, invalidResponse()
			}
			// Error responses consume the same call-wide wire budget as SSE
			// frames; reconnecting cannot reset either bound.
			data, err := io.ReadAll(io.LimitReader(response.Body, min((64<<10)+1, int64(maxResponseBytes-wireTotal+1))))
			wireTotal += len(data)
			if stream.Err() != nil {
				return interrupted()
			}
			if wireTotal > maxResponseBytes || len(data) > 64<<10 {
				return "", false, invalidResponse()
			}
			if err != nil {
				return "", false, invalidResponse()
			}
			failure := c.messageWaitError(data, response.StatusCode)
			return "", false, failure
		}
		if media != "text/event-stream" {
			return "", false, invalidResponse()
		}
		reader := messageWaitReader{reader: bufio.NewReader(response.Body), total: wireTotal}
		defer func() { wireTotal = reader.total }()
		for {
			frame, err := reader.next()
			if stream.Err() != nil {
				return interrupted()
			}
			if err != nil {
				var invalid *Error
				if errors.As(err, &invalid) {
					return "", false, invalidResponse()
				}
				return "", false, messageWaitConnectionFailure("The message connection was lost.")
			}
			if frame.event == "error" {
				if frame.id != "" {
					return "", false, invalidResponse()
				}
				failure := c.messageWaitError([]byte(frame.data), 0)
				return "", false, failure
			}
			next, done, err := onFrame(frame)
			if err != nil {
				return "", false, err
			}
			if stream.Err() != nil {
				return interrupted()
			}
			lastCursor = next
			attached = true
			if !ready {
				readyTimer.Stop()
				ready = true
				waitTimer = time.AfterFunc(time.Duration(waitSeconds)*time.Second, func() { cancelStream(errMessageWaitExpired) })
			}
			if done {
				return next, false, nil
			}
		}
	}
	delay := 250 * time.Millisecond
	for {
		next, timedOut, err := readConnection()
		if err == nil || !resultWaitReconnectFailure(err) {
			return next, timedOut, err
		}
		interruption = err
		attached = false
		if stream.Err() != nil {
			return interrupted()
		}
		if err := waitIdentityRetry(stream, delay); err != nil {
			return interrupted()
		}
		delay = min(delay*2, 2*time.Second)
	}
}

func messageWaitConnectionFailure(message string) *Error {
	return fail("connection_failed", message+" This bounded wait ended; no message subscription remains active.", "Reconnect could not complete within this call. Resume using the original saved cursor when the service is available, or read the bound-worker inbox; messages remain unacknowledged.", 0)
}

func (c *Client) messageWaitError(data []byte, status int) *Error {
	failure, valid := c.serviceError(data, status)
	if valid && failure.Code == "resync_required" {
		if status == 0 {
			failure.Status = http.StatusConflict
		}
		failure.Action = "Read a fresh bound-worker inbox snapshot, then continue from its event cursor; pending messages remain unacknowledged."
	}
	return failure
}

type messageWaitFrame struct{ event, id, data string }

// Each byte, including ignored comments and framing, consumes the aggregate
// wire budget. Buffers are additionally bounded by the current frame budget.
type messageWaitReader struct {
	reader       *bufio.Reader
	total, frame int
	optionalLF   bool
}

func (r *messageWaitReader) byte() (byte, error) {
	b, err := r.reader.ReadByte()
	if err != nil {
		return 0, err
	}
	r.total++
	r.frame++
	if r.total > maxResponseBytes || r.frame > messageWaitFrameBytes {
		return 0, invalidResponse()
	}
	return b, nil
}

func (r *messageWaitReader) line() (string, error) {
	var line []byte
	for {
		b, err := r.byte()
		if err != nil {
			return "", err
		}
		if r.optionalLF {
			r.optionalLF = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' {
			r.optionalLF = true
			break
		}
		if b == '\n' {
			break
		}
		line = append(line, b)
	}
	if !utf8.Valid(line) {
		return "", invalidResponse()
	}
	return string(line), nil
}

func (r *messageWaitReader) next() (messageWaitFrame, error) {
	var frame messageWaitFrame
	var payload strings.Builder
	var event, id, data bool
	for {
		line, err := r.line()
		if err != nil {
			return messageWaitFrame{}, err
		}
		if line == "" {
			r.frame = 0
			if !event && !id && !data {
				continue
			}
			if !event || !data {
				return messageWaitFrame{}, invalidResponse()
			}
			frame.data = payload.String()
			return frame, nil
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			if event || value == "" {
				return messageWaitFrame{}, invalidResponse()
			}
			event, frame.event = true, value
		case "id":
			if id || !validOpaqueCursor(value) {
				return messageWaitFrame{}, invalidResponse()
			}
			id, frame.id = true, value
		case "data":
			if data {
				payload.WriteByte('\n')
			}
			payload.WriteString(value)
			data = true
		default:
			return messageWaitFrame{}, invalidResponse()
		}
	}
}
