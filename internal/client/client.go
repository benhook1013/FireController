package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/profile"
	"github.com/benhook1013/FireController/internal/strictjson"
)

const maxResponseBytes = 4 << 20
const requestTimeout = 5 * time.Second
const bootstrapTimeout = 2 * requestTimeout

// SourceRefreshBudget returns the total budget for an already validated source
// wait preference. Argument validation remains with the command or request.
func SourceRefreshBudget(waitSeconds int) time.Duration {
	return providerWaitBudget(waitSeconds)
}

type Client struct {
	identity              profile.Context
	base                  *url.URL
	token, credentialFile string
	http                  *http.Client
	transport             *http.Transport
	borrowedTransport     bool
	sessionID             string
}

func New(ctx context.Context, binding profile.Binding) (*Client, error) {
	return newClient(ctx, binding, nil)
}

func newClient(ctx context.Context, binding profile.Binding, pool *TransportPool) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, contextError(err)
	}
	base, err := url.Parse(binding.Context.ServerURL)
	identity := binding.Context
	if err != nil || !safeURL(base, binding.Context.ServerURL) || !cleanText(identity.Profile, 256) || !validID(identity.InstanceID) || !validID(identity.ProjectID) || !validID(identity.WorkerID) || binding.CredentialFile == "" {
		return nil, fail("binding_invalid", "The service profile must contain a safe URL and explicit bounded identities.", "Correct the selected private profile.", 0)
	}
	token, err := readCredential(binding.CredentialFile)
	if err != nil {
		return nil, err
	}
	var transport *http.Transport
	var sessionID string
	if pool == nil {
		transport, sessionID = newTransport(), newSessionID()
	} else {
		transport, sessionID, err = pool.borrow()
		if err != nil {
			return nil, err
		}
	}
	c := &Client{identity: identity, base: base, token: token, credentialFile: binding.CredentialFile, transport: transport, borrowedTransport: pool != nil, sessionID: sessionID, http: &http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	var instance struct {
		InstanceID string `json:"instance_id"`
	}
	if err = c.verifyInstance(ctx, &instance); err != nil {
		c.Close()
		// Only the identity read was sent, never the caller's selected write.
		var failure *Error
		if errors.As(err, &failure) {
			copy := *failure
			copy.Message = "Service identity verification failed; the requested operation was not sent. " + failure.Message
			copy.Action = failure.Action + " Then retry the original operation. For writes, retain the exact request, idempotency key and binding. This attempt sent no write; an earlier uncertain attempt may still need same-key recovery."
			if transientIdentityFailure(failure) && ctx.Err() == nil {
				copy.Message = "The service is temporarily unavailable; this attempt did not send the selected operation."
				copy.Action = "Retry the selected operation when the service is available, retaining its original request, idempotency key and binding. For any earlier uncertain write, recover that write using its exact same request body, idempotency key and binding; this failed identity check does not establish its outcome."
				if failure.Code == "connection_failed" {
					copy.Message = "The service connection failed after bounded retries; this attempt did not send the selected operation."
					copy.Action = "Check the configured service address, TLS and transport. " + copy.Action
				}
			}
			err = &copy
		}
		return nil, err
	}
	if instance.InstanceID != identity.InstanceID {
		c.Close()
		return nil, fail("instance_mismatch", "The service instance does not match the selected profile.", "Verify the service and explicitly update the private profile if its identity changed.", 409)
	}
	return c, nil
}

// newSessionID labels a client connection lifetime without identifying or
// authenticating a worker. Authorization is still evaluated per request.
func newSessionID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (c *Client) setScopeHeaders(r *http.Request) {
	r.Header.Set("X-FC-Worker", c.identity.WorkerID)
	if c.sessionID != "" {
		r.Header.Set("X-FC-Session", c.sessionID)
	}
}

// Only this bootstrap GET may be repeated. The selected operation has not been
// dispatched; every attempt retains the same credential and instance pin.
func (c *Client) verifyInstance(ctx context.Context, instance any) error {
	return c.verifyInstanceWithWait(ctx, instance, waitIdentityRetry)
}

// The private wait seam keeps bounded retry/cancellation tests deterministic.
func (c *Client) verifyInstanceWithWait(ctx context.Context, instance any, wait func(context.Context, time.Duration) error) error {
	ctx, cancel := context.WithTimeout(ctx, bootstrapTimeout)
	defer cancel()
	delay := 250 * time.Millisecond
	for attempt := 0; ; attempt++ {
		// Keep the authenticated connection for the selected operation. A slow
		// first dial/TLS handshake may use the remaining bootstrap budget rather
		// than being abandoned at the ordinary operation's five-second limit.
		err := c.requestWithTimeout(ctx, http.MethodGet, []string{"api", "v1", "instance"}, nil, false, "", nil, http.StatusOK, false, instance, maxResponseBytes, decodeResponse, nil, bootstrapTimeout)
		var failure *Error
		if err == nil || !errors.As(err, &failure) || !transientIdentityFailure(failure) {
			return err
		}
		// Cancellation can arrive after a transient response was classified.
		// Preserve its cause even when this was the final allowed attempt.
		if err := ctx.Err(); err != nil {
			return contextError(err)
		}
		if attempt >= 6 {
			return err
		}
		if err := wait(ctx, delay); err != nil {
			return contextError(err)
		}
		delay = min(delay*2, 2*time.Second)
	}
}

func transientIdentityFailure(failure *Error) bool {
	if failure.Status == 401 || failure.Status == 403 || failure.Status == 404 {
		return false
	}
	switch failure.Code {
	case "unauthorized", "forbidden", "not_found", "instance_mismatch", "invalid_response", "redirect_rejected", "tls_verification_failed":
		return false
	}
	return failure.Code == "connection_failed" || failure.Code == "deadline_exceeded" || failure.Status == 502 || failure.Status == 503 || failure.Status == 504
}

// Certificate verification failures are terminal for reads, not reconnectable outages.
// Keep mutation outcome handling separate: a transport error is not proof that
// an earlier attempt of the caller's original write did not execute.
func tlsVerificationFailure(err error) bool {
	var certificate *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var roots x509.SystemRootsError
	return errors.As(err, &certificate) || errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &roots)
}

func waitIdentityRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) Close() {
	if !c.borrowedTransport {
		c.transport.CloseIdleConnections()
	}
}
func (c *Client) Identity() profile.Context { return c.identity }

func fail(code, message, action string, status int) *Error {
	return &Error{Code: code, Message: message, Action: action, Status: status}
}
func invalidResponse() *Error {
	return fail("invalid_response", "The service returned an invalid or oversized JSON response.", "Check service compatibility and retry the read after correcting the response.", 0)
}
func validation() *Error {
	return fail("validation_failed", "The read requires valid bounded identities, filters and pagination options.", "Use explicit resource IDs and a limit from 1 to 100.", 400)
}
func contextError(err error) *Error {
	if errors.Is(err, context.Canceled) {
		return fail("canceled", "The service read was canceled.", "Retry the read when needed; no mutation was requested.", 0)
	}
	return fail("deadline_exceeded", "The service read deadline expired.", "Check the service connection and retry the read when needed.", 0)
}

// Transport and enclosing-context timers can expire in either order. Keep
// timeout classification stable without waiting for another timer to fire.
func requestContextError(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	var timed net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timed) && timed.Timeout() {
		return context.DeadlineExceeded
	}
	return nil
}

func mutationContextError(err error, operation string, unknown bool) *Error {
	code := "deadline_exceeded"
	message := "The " + operation + " request deadline expired."
	if errors.Is(err, context.Canceled) {
		code = "canceled"
		message = "The " + operation + " request was canceled."
	}
	result := fail(code, message, mutationAction(), 0)
	result.OutcomeUnknown = unknown
	return result
}

func mutationAction() string {
	return "Check the service, then retry with the exact same idempotency key, request body and selected binding."
}

func unknownMutation(code, message string, status int) *Error {
	result := fail(code, message, mutationAction(), status)
	result.OutcomeUnknown = true
	return result
}

func unknownRequest(code, operation, reason string, status int) *Error {
	return unknownMutation(code, "The "+operation+" "+reason+"; its outcome is unknown.", status)
}

func requestOperation(method string, segments []string) string {
	if len(segments) < 5 {
		return "service mutation"
	}
	resource := segments[4:]
	if len(resource) == 1 && resource[0] == "jobs" {
		return "job creation"
	}
	if len(resource) == 2 && resource[0] == "jobs" && method == http.MethodPatch {
		return "job update"
	}
	if len(resource) == 1 && resource[0] == "messages" {
		return "message send"
	}
	if len(resource) == 3 && resource[0] == "messages" {
		if resource[2] == "seen" {
			return "message seen update"
		}
		if resource[2] == "ack" {
			return "message acknowledgment"
		}
	}
	return "service mutation"
}

func cleanText(value string, max int) bool {
	return value != "" && len(value) <= max && value == strings.TrimSpace(value) && utf8.ValidString(value)
}
func validID(value string) bool {
	if !cleanText(value, 128) || value == "." || value == ".." || strings.ContainsAny(value, "/\\%?#") {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ValidID admits a bounded resource identity without normalization. Transports
// use the same guard before loading credentials or constructing a client.
func ValidID(value string) bool { return validID(value) }
func safeURL(u *url.URL, raw string) bool {
	if u == nil || !cleanText(raw, 4096) || strings.Contains(raw, "#") || u.Hostname() == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())
}

func readCredential(path string) (string, error) {
	invalid := fail("credential_invalid", "The credential must be a private regular file containing one bounded bearer token.", "Use an owner-private credential file referenced by the selected profile.", 0)
	info, err := os.Lstat(path)
	if err != nil {
		return "", fail("credential_unreadable", "The referenced credential file is unavailable.", "Check the private credential reference and its read permissions.", 0)
	}
	if !privateFile(info) {
		return "", invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fail("credential_unreadable", "The referenced credential file could not be opened.", "Check the private credential reference and its read permissions.", 0)
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !privateFile(info) {
		return "", invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return "", invalid
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > 256 {
		return "", invalid
	}
	for _, r := range token {
		if r < 33 || r > 126 {
			return "", invalid
		}
	}
	return token, nil
}
func privateFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() <= 4096 && (runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

func (c *Client) get(ctx context.Context, segments []string, query url.Values, scoped bool, dst any) error {
	return c.request(ctx, http.MethodGet, segments, query, scoped, "", nil, http.StatusOK, false, dst)
}

func (c *Client) request(ctx context.Context, method string, segments []string, query url.Values, scoped bool, key string, body []byte, expectedStatus int, mutation bool, dst any) error {
	return c.requestBounded(ctx, method, segments, query, scoped, key, body, expectedStatus, mutation, dst, maxResponseBytes, decodeResponse)
}

func decodeResponse(data []byte, dst any) error {
	if err := strictjson.Decode(data, dst); err != nil {
		return err
	}
	if !completeShape(data, dst) {
		return strictjson.ErrSyntax
	}
	return nil
}

func (c *Client) requestBounded(ctx context.Context, method string, segments []string, query url.Values, scoped bool, key string, body []byte, expectedStatus int, mutation bool, dst any, maxBytes int, decode func([]byte, any) error) error {
	return c.requestBoundedOptions(ctx, method, segments, query, scoped, key, body, expectedStatus, mutation, dst, maxBytes, decode, nil)
}

// sourceWaitOptions is shared by explicit bounded provider waits. Each domain
// validates its own limit before transport; ordinary request budgets and shared
// transport state remain unchanged.
type sourceWaitOptions struct {
	operationWait                    bool
	queuedCause                      *string
	ciWatchChange, ciWorkflowDetails bool
	hostedObserver                   bool
	seconds                          int
	status                           *int
}

func (c *Client) requestBoundedOptions(ctx context.Context, method string, segments []string, query url.Values, scoped bool, key string, body []byte, expectedStatus int, mutation bool, dst any, maxBytes int, decode func([]byte, any) error, wait *sourceWaitOptions) error {
	return c.requestWithTimeout(ctx, method, segments, query, scoped, key, body, expectedStatus, mutation, dst, maxBytes, decode, wait, requestTimeout)
}

func (c *Client) requestWithTimeout(ctx context.Context, method string, segments []string, query url.Values, scoped bool, key string, body []byte, expectedStatus int, mutation bool, dst any, maxBytes int, decode func([]byte, any) error, wait *sourceWaitOptions, timeout time.Duration) error {
	return c.requestWithCapabilities(ctx, method, segments, query, scoped, key, body, expectedStatus, mutation, dst, maxBytes, decode, wait, timeout, false)
}

func (c *Client) requestWithCapabilities(ctx context.Context, method string, segments []string, query url.Values, scoped bool, key string, body []byte, expectedStatus int, mutation bool, dst any, maxBytes int, decode func([]byte, any) error, wait *sourceWaitOptions, timeout time.Duration, ciAssessmentFacts bool) error {
	operation := requestOperation(method, segments)
	if err := ctx.Err(); err != nil {
		if mutation {
			return mutationContextError(err, operation, false)
		}
		return contextError(err)
	}
	u := *c.base
	escaped := strings.TrimRight(u.EscapedPath(), "/")
	for _, segment := range segments {
		escaped += "/" + url.PathEscape(segment)
	}
	u.Path, _ = url.PathUnescape(escaped)
	u.RawPath = escaped
	u.RawQuery = query.Encode()
	if wait != nil {
		if parent, ok := ctx.Deadline(); mutation && ok && wait.seconds > 0 {
			// Bootstrap shares the caller budget. Leave an ordinary response
			// margin so committed work can return its original pending receipt.
			fit := int(max(0, time.Until(parent)-requestTimeout) / time.Second)
			if fit < wait.seconds {
				reduced := *wait
				reduced.seconds = fit
				wait = &reduced
			}
		}
		timeout = providerWaitBudget(wait.seconds)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return validation()
	}
	if mutation {
		// Go's transport can replay requests carrying Idempotency-Key when
		// GetBody is available. Only the caller may retry after an uncertain
		// outcome, so keep the body single-shot.
		r.GetBody = nil
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Authorization", "Bearer "+c.token)
	r.Header.Set("X-FC-Instance", c.identity.InstanceID)
	// Assessment facts are optional retained data, not a wait or watch handshake.
	if ciAssessmentFacts {
		r.Header.Set("X-FC-CI-Watch", "change-v3")
	}
	if wait != nil {
		if wait.ciWatchChange {
			r.Header.Set("X-FC-CI-Watch", "change-v3")
		}
		if wait.ciWorkflowDetails {
			r.Header.Set("X-FC-CI-Workflow-Details", "3")
		}
		if wait.operationWait {
			r.Header.Set("X-FC-Operation-Wait", "3")
			r.Header.Set("X-FC-Operation-Source-Retry", "1")
		}
		if wait.hostedObserver && method == http.MethodGet {
			r.Header.Set("X-FC-Hosted-Observer", "1")
		}
		r.Header.Set("Prefer", "wait="+strconv.Itoa(wait.seconds))
	}
	if len(body) != 0 {
		r.Header.Set("Content-Type", "application/json")
	}
	if mutation {
		r.Header.Set("Idempotency-Key", key)
	}
	if scoped {
		c.setScopeHeaders(r)
	}
	if err := ctx.Err(); err != nil {
		if mutation {
			return mutationContextError(err, operation, false)
		}
		return contextError(err)
	}
	httpClient := c.http
	if wait != nil || timeout > requestTimeout {
		ownedClient := *c.http
		ownedClient.Timeout = timeout
		if wait != nil && timeout > requestTimeout {
			ownedTransport := c.transport.Clone()
			ownedTransport.ResponseHeaderTimeout = timeout
			defer ownedTransport.CloseIdleConnections()
			ownedClient.Transport = ownedTransport
		}
		httpClient = &ownedClient
	}
	response, err := httpClient.Do(r)
	if err != nil {
		if cause := requestContextError(ctx, err); cause != nil {
			if mutation {
				return mutationContextError(cause, operation, true)
			}
			return contextError(cause)
		}
		if mutation {
			return unknownRequest("connection_failed", operation, "request connection failed", 0)
		}
		if tlsVerificationFailure(err) {
			return fail("tls_verification_failed", "The service certificate could not be verified.", "Check the configured service address, TLS and transport before retrying.", 0)
		}
		return fail("connection_failed", "The service connection failed.", "Check the configured service address and transport.", 0)
	}
	defer response.Body.Close()
	if wait != nil && wait.queuedCause != nil {
		*wait.queuedCause = ""
		if response.Header.Get("X-FC-Review-Queued") == "cli_quota_wait" {
			*wait.queuedCause = "cli_quota_wait"
		}
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		if mutation {
			return unknownRequest("redirect_rejected", operation, "request was redirected", response.StatusCode)
		}
		return fail("redirect_rejected", "The service attempted an unsupported redirect.", "Configure the final service address; credentials are not forwarded through redirects.", response.StatusCode)
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || response.Header.Get("Content-Encoding") != "" {
		if response.StatusCode >= 500 && response.StatusCode < 600 {
			if mutation {
				return unknownRequest("service_unavailable", operation, "returned a service error", response.StatusCode)
			}
			return fail("service_unavailable", "The service returned an HTTP server error.", "Check the service and retry the read when it is available.", response.StatusCode)
		}
		if mutation {
			return unknownRequest("invalid_response", operation, "response was invalid", response.StatusCode)
		}
		return invalidResponse()
	}
	responseLimit := maxBytes
	success := response.StatusCode == expectedStatus || wait != nil && response.StatusCode == http.StatusOK
	if !success && responseLimit > 64<<10 {
		responseLimit = 64 << 10
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(responseLimit)+1))
	if err != nil {
		if cause := requestContextError(ctx, err); cause != nil {
			if mutation {
				return mutationContextError(cause, operation, true)
			}
			return contextError(cause)
		}
		if mutation {
			return unknownRequest("invalid_response", operation, "response could not be read", response.StatusCode)
		}
		return invalidResponse()
	}
	if len(data) > responseLimit {
		if mutation {
			return unknownRequest("invalid_response", operation, "response was oversized", response.StatusCode)
		}
		return invalidResponse()
	}
	if !success {
		if mutation && response.StatusCode >= 400 && response.StatusCode < 600 {
			if refusal, valid := c.serviceError(data, response.StatusCode); valid {
				if wait != nil && sourceResponseOutcomeUnknown(data) {
					refusal.OutcomeUnknown = true
					refusal.Action = mutationAction()
				}
				if response.StatusCode >= 500 {
					refusal.Message = "The " + operation + " returned a service error; its outcome is unknown."
					refusal.Action = mutationAction()
					refusal.OutcomeUnknown = true
				}
				return refusal
			}
		}
		if mutation {
			return unknownRequest("unexpected_status", operation, "returned an unexpected status", response.StatusCode)
		}
		failure, _ := c.serviceError(data, response.StatusCode)
		return failure
	}
	if wait != nil {
		*wait.status = response.StatusCode
	}
	if wait != nil && wait.ciWatchChange && (len(response.Header.Values("X-FC-CI-Watch")) != 1 || response.Header.Get("X-FC-CI-Watch") != "change-v3") {
		return fail("unsupported_operation", "The service did not acknowledge CI watch change-v3.", "Use matching deployed server and client releases; deploy the backend before installing this client. Passed-result rearming is unconfirmed. No automatic retry or fallback was attempted.", response.StatusCode)
	}
	if decode(data, dst) != nil || c.hasSensitive(dst) {
		if mutation {
			return unknownRequest("invalid_response", operation, "receipt was invalid", response.StatusCode)
		}
		return invalidResponse()
	}
	return nil
}

type serviceFailure struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details any    `json:"details,omitempty"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

func (c *Client) serviceError(data []byte, status int) (*Error, bool) {
	var value serviceFailure
	if len(data) > 64<<10 || strictjson.Decode(data, &value) != nil || !completeShape(data, &value) || !safeCode(value.Error.Code) || len(value.Error.Message) > 512 || !validID(value.RequestID) {
		return invalidResponse(), false
	}
	details, err := json.Marshal(value.Error.Details)
	if err != nil || c.hasSensitive(&value) {
		return invalidResponse(), false
	}
	// Three groups of twenty 128-byte identities can exceed the ordinary
	// detail budget. Allow only the validated blocker shape in a 48 KiB
	// envelope, including worst-case six-byte JSON escapes per identity byte.
	if len(details) > 4096 && (value.Error.Code != "worker_retirement_blocked" || len(details) > 48<<10 || safeWorkerRetirementBlockers(value.Error.Details) == nil) {
		return invalidResponse(), false
	}
	result := fail(value.Error.Code, "The service refused this scoped request.", "Check the selected instance, project, worker and current access.", status)
	result.RequestID = value.RequestID
	result.Details = c.safeDetails(value.Error.Details, result.Code)
	if result.Code == "worker_retirement_blocked" {
		if blockers, ok := result.Details.(WorkerRetirementBlockers); ok {
			var actions []string
			if blockers.Jobs.Count > int64(len(blockers.Jobs.IDs)) {
				actions = append(actions, "Finish/reassign listed jobs; refresh.")
			} else if blockers.Jobs.Count > 0 {
				actions = append(actions, "Complete or reassign listed jobs.")
			}
			if blockers.Notes.Count > 0 {
				actions = append(actions, "Stabilize job ownership; refresh; clear listed notes only. If it shifts, stabilize and refresh. See docs/worker-retirement.md.")
			}
			if blockers.Messages.Count > 0 {
				actions = append(actions, "ACK as recipient: inbox_ack(message_id, idempotency_key) or inbox ack ID --key KEY. Managers keep acting worker; select via worker_id or --worker. Notice GET /api/v1/projects/{project_id}/messages/{message_id}; X-FC-Inbox-Origin: controller-v1.")
			}
			if len(actions) > 0 {
				actions = append(actions, "Refresh each batch; stop if retired, retry if can_retire.", "Lost access? Check binding/manager.")
				result.Action = strings.Join(actions, " ")
			}
		}
	}
	if result.Code == "overloaded" || result.Code == "storage_unavailable" {
		if details, ok := result.Details.(map[string]any); ok {
			switch details["reason"] {
			case "ci_watch_scope_read":
				result.Message = "The controller could not complete the CI watch's scoped authentication read."
			case "ci_watch_binding_read":
				result.Message = "The controller could not complete a fresh CI watch source-binding read."
			case "ci_watch_capacity":
				result.Message = "The controller's bounded CI watch capacity is occupied."
			case "ci_watch_observer_unavailable":
				result.Message = "The configured CI observer is unavailable."
			case "ci_watch_canceled":
				result.Message = "The CI watch request context ended at the controller; no CI result was returned."
			}
			if ciWatchRefusalReason(details["reason"]) {
				result.Action = "If still needed when the controller is available, retry this same bounded CI read with the original PR/head/base pins. This does not establish CI failure or a changed comparison. Keep request_id and reason for persistent failures."
				if details["reason"] == "ci_watch_capacity" {
					result.Action = "Let existing watches complete before starting one later bounded read with the same PR/head/base pins if still needed; avoid repeatedly rearming. No CI failure or comparison change was established."
				} else if details["reason"] == "ci_watch_canceled" {
					result.Action = "If waiting is still needed, start one new bounded CI read with the same PR/head/base pins. This does not identify who ended the request or establish CI failure."
				}
			}
		}
	}
	if result.Code == "review_busy" {
		if status != http.StatusConflict {
			result.Details = nil
		} else {
			result.Message = "Existing review work is pending; this request was not accepted."
			result.Action = "Inspect existing work with review_operations_list (CLI: reviews operations), or read its original accepted receipt. Do not replace or cancel pending work."
			if details, ok := result.Details.(map[string]any); ok {
				id := details["selection_id"].(string)
				result.Message = "A review selection in this channel is already pending; this start was not accepted."
				result.Action = "Read the existing selection with review_selection_read selection_id=" + id + " (CLI: reviews run-read --selection-id " + id + "). Optional bounded waiting follows its original operation when available. This refusal accepted no new start; do not replace or cancel pending work."
			}
		}
	}
	if result.Code == "review_inflight" && status == http.StatusConflict {
		result.Message = "This PR and channel already have a pending review request; no new request was accepted."
		result.Action = "Inspect existing work with review_operations_list (CLI: reviews operations) and retain the original request. Do not submit another key to bypass it."
		if details, ok := result.Details.(map[string]any); ok && details["operation_id"] != nil {
			result.Action = "Read and retain the operation in details.operation_id with review_operation_read (CLI: reviews operation). Cancel only with queued-only review_operation_control when cancellation is intended; issued work must follow its original recovery path. Do not submit another key to bypass it."
		}
	}
	if result.Status == http.StatusServiceUnavailable && result.Code == "overloaded" {
		if details, ok := result.Details.(map[string]any); ok && details["reason"] == "result_wait_lifetime" {
			result.Message = "The controller ended this temporary wait during shutdown."
			result.Action = "When the controller is available, reattach the same wait with the original operation ID. Preserve the original request and any key; interrupted waiting does not cancel the operation."
		}
	}
	if result.Code == "instance_mismatch" {
		result.Message = "The service instance does not match the selected profile."
		result.Action = "Verify the service and explicitly update the private profile if its identity changed."
	}
	return result, true
}

func safeCode(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for i, r := range value {
		if r >= 'a' && r <= 'z' || i > 0 && (r >= '0' && r <= '9' || r == '_') {
			continue
		}
		return false
	}
	return true
}
func (c *Client) sensitive(value string) bool {
	return strings.Contains(value, c.token) || strings.Contains(value, c.credentialFile)
}
func (c *Client) safeDetails(value any, code string) any {
	if code == "review_busy" {
		object, ok := value.(map[string]any)
		if !ok || len(object) != 3 {
			return nil
		}
		id, idOK := object["selection_id"].(string)
		channel, channelOK := object["channel"].(string)
		state, stateOK := object["state"].(string)
		if !idOK || ValidateReviewRunSelectionID(id) != nil || c.sensitive(id) || !channelOK || !oneReviewOf(channel, "cli", "hosted") || !stateOK || !oneReviewOf(state, "queued", "selecting") {
			return nil
		}
		return map[string]any{"selection_id": id, "channel": channel, "state": state}
	}

	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]any)
	if code == "credential_permissions_changed" {
		for key, item := range safeCredentialPermissionDetails(object) {
			result[key] = item
		}
	}
	if code == "worker_retirement_blocked" {
		if blocks := safeWorkerRetirementBlockers(object); blocks != nil {
			return blocks
		}
	}
	for key, item := range object {
		switch key {
		case "reason":
			if reason, ok := item.(string); ok && (code == "overloaded" && reason == "result_wait_lifetime" || (code == "overloaded" || code == "storage_unavailable") && ciWatchRefusalReason(reason)) {
				result[key] = reason
			}
		case "current_revision":
			if n, ok := item.(float64); ok && (n >= 1 || n == 0 && (code == "primary_job_revision_conflict" || code == "checklist_revision_conflict" || code == "worker_pause_revision_conflict" || code == "job_workstream_revision_conflict" || code == "project_presentation_revision_conflict")) && n == float64(int64(n)) && n < 1<<53 {
				result[key] = int64(n)
			}
		case "operation_id":
			if id, ok := item.(string); ok && code == "review_inflight" && ValidateReviewOperationID(id) == nil && !c.sensitive(id) {
				result[key] = id
			}
		case "project_id":
			if id, ok := item.(string); ok && validID(id) && !c.sensitive(id) {
				result[key] = id
			}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// Required DTO fields cannot silently become zero values. Optional cursor and
// reply fields carry omitempty tags; all JSON validation stays bounded upstream.
