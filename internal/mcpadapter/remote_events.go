package mcpadapter

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Remote MCP events follow ChatGPT's MCP Events contract (draft
// experimental-ext-triggers-events): the server advertises `events`, lists one
// event, and delivers it as a Standard Webhooks signed POST to the callback
// URL given in events/subscribe. See docs/remote-mcp.md#events.

const (
	attentionEvent           = "worker.attention"
	eventDefaultTTL          = 7 * 24 * time.Hour
	eventMaxTTL              = 30 * 24 * time.Hour
	eventMinTTL              = time.Hour
	eventSubscriptionsPerKey = 8
	eventPausedRecheck       = time.Minute
	eventIdleRecheck         = 10 * time.Minute
	eventVerificationTTL     = 24 * time.Hour
	eventRotationOverlap     = 24 * time.Hour
	eventDeliveryTimeout     = 10 * time.Second
	eventPageLimit           = 100
	eventIDsInPayload        = 10
)

// Burst timing matches the local wake helper; tests shorten it.
var (
	eventSettle      = 20 * time.Second
	eventSettleCap   = 60 * time.Second
	eventMinInterval = 2 * time.Minute
)

var eventRetryDelays = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute}

// Tests deliver to a loopback TLS receiver.
var (
	allowPrivateEventCallbacks = false
	eventCallbackRoots         *x509.CertPool
)

var attentionEventDefinition = map[string]any{
	"name":        attentionEvent,
	"description": "New FireController inbox messages, or assigned jobs becoming ready to start, for one of this connector's workers. A burst arrives as one event. Read the messages with inbox_list and the jobs with jobs_assigned, passing the event's project and worker_id as as_worker.",
	"delivery":    []string{"webhook"},
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project":   map[string]any{"type": "string", "description": "Project handle or ID from connector_projects."},
			"worker_id": map[string]any{"type": "string", "description": "Worker to watch; required when the connector acts as several workers in the project."},
		},
		"required":             []string{"project"},
		"additionalProperties": false,
	},
	"payloadSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project":     map[string]any{"type": "string"},
			"project_id":  map[string]any{"type": "string"},
			"worker_id":   map[string]any{"type": "string"},
			"messages":    map[string]any{"type": "integer"},
			"jobs_ready":  map[string]any{"type": "integer"},
			"message_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"job_ids":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"summary":     map[string]any{"type": "string"},
		},
		"required":             []string{"project", "project_id", "worker_id", "messages", "jobs_ready", "message_ids", "job_ids", "summary"},
		"additionalProperties": false,
	},
}

type rpcError struct {
	code    int
	message string
	data    any
}

func (e *rpcError) Error() string { return e.message }

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, failure *rpcError) {
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	if failure != nil {
		body := map[string]any{"code": failure.code, "message": failure.message}
		if failure.data != nil {
			body["data"] = failure.data
		}
		response["error"] = body
	} else {
		response["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}

func invalidEventParams(message string) *rpcError { return &rpcError{code: -32602, message: message} }

type eventSubscribeParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Delivery  struct {
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Secret string `json:"secret"`
	} `json:"delivery"`
	Cursor json.RawMessage `json:"cursor"`
	TTLMs  json.RawMessage `json:"ttlMs"`
}

type attentionArguments struct {
	Project  string `json:"project"`
	WorkerID string `json:"worker_id"`
}

// serveEvents answers events/list, events/subscribe and events/unsubscribe.
func (d *eventDispatcher) serveEvents(w http.ResponseWriter, ctx context.Context, method string, body []byte, token string) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.ID) == 0 {
		core.WriteError(w, core.Fail("validation_failed", "Events methods are requests with an id.", http.StatusBadRequest))
		return
	}
	var result any
	var failure *rpcError
	switch method {
	case "events/list":
		result = map[string]any{"events": []any{attentionEventDefinition}}
	case "events/subscribe":
		result, failure = d.subscribe(ctx, envelope.Params, token)
	case "events/unsubscribe":
		result, failure = d.unsubscribe(ctx, envelope.Params, token)
	}
	writeRPC(w, envelope.ID, result, failure)
}

func decodeSubscribeParams(raw json.RawMessage) (eventSubscribeParams, attentionArguments, *rpcError) {
	var params eventSubscribeParams
	if len(raw) == 0 || json.Unmarshal(raw, &params) != nil {
		return params, attentionArguments{}, invalidEventParams("Send name, arguments and delivery.")
	}
	if params.Name != attentionEvent {
		return params, attentionArguments{}, invalidEventParams("Unknown event; see events/list.")
	}
	var args attentionArguments
	decoder := json.NewDecoder(bytes.NewReader(params.Arguments))
	decoder.DisallowUnknownFields()
	if len(params.Arguments) == 0 || decoder.Decode(&args) != nil || args.Project == "" || len(args.Project) > 128 || len(args.WorkerID) > 128 {
		return params, args, invalidEventParams("Arguments take project and optional worker_id.")
	}
	if params.Delivery.Mode != "webhook" || !validCallbackURL(params.Delivery.URL) {
		return params, args, invalidEventParams("Delivery needs mode webhook and an HTTPS callback URL without credentials or fragment.")
	}
	return params, args, nil
}

func validCallbackURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == "" && !strings.Contains(raw, "#")
}

func webhookKey(secret string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return nil, false
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	return key, err == nil && len(key) >= 24 && len(key) <= 64
}

func subscriptionID(target core.ConnectorEventTarget, callback string) string {
	canonical, _ := json.Marshal(map[string]string{"project": target.ProjectID, "worker_id": target.WorkerID})
	sum := sha256.Sum256([]byte(target.CredentialID + "\x00" + callback + "\x00" + attentionEvent + "\x00" + string(canonical)))
	return "sub_" + hex.EncodeToString(sum[:16])
}

func eventTargetFailure(err error) *rpcError {
	var failure *core.Error
	if errors.As(err, &failure) && failure.Status < 500 {
		return &rpcError{code: -32602, message: failure.Message}
	}
	return &rpcError{code: -32603, message: "The subscription could not be stored; retry later."}
}

func (d *eventDispatcher) subscribe(ctx context.Context, raw json.RawMessage, token string) (any, *rpcError) {
	params, args, failure := decodeSubscribeParams(raw)
	if failure != nil {
		return nil, failure
	}
	if _, ok := webhookKey(params.Delivery.Secret); !ok {
		return nil, invalidEventParams("The delivery secret must be whsec_ followed by a base64 key of 24 to 64 bytes.")
	}
	ttl := eventDefaultTTL
	if len(params.TTLMs) != 0 {
		if string(params.TTLMs) == "null" {
			ttl = eventMaxTTL
		} else if ms, err := strconv.ParseInt(string(params.TTLMs), 10, 64); err == nil && ms > 0 {
			ttl = min(max(time.Duration(ms)*time.Millisecond, eventMinTTL), eventMaxTTL)
		} else {
			return nil, invalidEventParams("ttlMs is a positive number of milliseconds or null.")
		}
	}
	target, err := d.store.ConnectorEventTarget(ctx, token, args.Project, args.WorkerID)
	if err != nil {
		return nil, eventTargetFailure(err)
	}
	id := subscriptionID(target, params.Delivery.URL)
	existing, err := d.store.ConnectorEventSubscriptions(ctx)
	if err != nil {
		return nil, eventTargetFailure(err)
	}
	owned, present := 0, false
	for _, sub := range existing {
		if sub.CredentialID == target.CredentialID {
			owned++
		}
		present = present || sub.ID == id
	}
	if !present && owned >= eventSubscriptionsPerKey {
		return nil, invalidEventParams("This connector already has the maximum number of event subscriptions; unsubscribe one first.")
	}
	if err := d.verify(ctx, target.CredentialID, params.Delivery.URL, params.Delivery.Secret, id); err != nil {
		return nil, &rpcError{code: -32015, message: "The callback endpoint failed verification.", data: map[string]string{"reason": err.Error()}}
	}
	expires := time.Now().Add(ttl).UTC()
	saved, err := d.store.SaveConnectorEventSubscription(ctx, core.ConnectorEventSubscription{
		ID: id, CredentialID: target.CredentialID, PrincipalID: target.PrincipalID, ProjectID: target.ProjectID, WorkerID: target.WorkerID,
		Name: attentionEvent, Arguments: string(params.Arguments), CallbackURL: params.Delivery.URL, Secret: params.Delivery.Secret, ExpiresAt: expires,
	})
	if err != nil {
		return nil, eventTargetFailure(err)
	}
	d.ensure(saved.ID)
	return map[string]any{"id": saved.ID, "refreshBefore": expires.Format(time.RFC3339), "cursor": nil, "truncated": false}, nil
}

func (d *eventDispatcher) unsubscribe(ctx context.Context, raw json.RawMessage, token string) (any, *rpcError) {
	params, args, failure := decodeSubscribeParams(raw)
	if failure != nil {
		return nil, failure
	}
	target, err := d.store.ConnectorEventTarget(ctx, token, args.Project, args.WorkerID)
	if err != nil {
		// Without current access the subscription is already undeliverable
		// and the dispatcher drops it; unsubscribe stays idempotent.
		return map[string]any{}, nil
	}
	id := subscriptionID(target, params.Delivery.URL)
	if err := d.store.DeleteConnectorEventSubscription(ctx, target.CredentialID, id); err != nil {
		return nil, eventTargetFailure(err)
	}
	d.stop(id)
	return map[string]any{}, nil
}

// eventDispatcher owns one delivery loop per stored subscription.
type eventDispatcher struct {
	store    *core.Store
	lifetime context.Context
	client   *http.Client
	now      func() time.Time

	mu       sync.Mutex
	running  map[string]context.CancelFunc
	verified map[string]time.Time
}

func newEventDispatcher(lifetime context.Context, store *core.Store) *eventDispatcher {
	return &eventDispatcher{store: store, lifetime: lifetime, client: newCallbackClient(), now: time.Now,
		running: map[string]context.CancelFunc{}, verified: map[string]time.Time{}}
}

// start resumes delivery for every stored subscription.
func (d *eventDispatcher) start() {
	go func() {
		subs, err := d.store.ConnectorEventSubscriptions(d.lifetime)
		if err != nil {
			slog.Warn("mcp_events_load_failed", "error", err)
			return
		}
		for _, sub := range subs {
			d.ensure(sub.ID)
		}
	}()
}

func (d *eventDispatcher) ensure(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.running[id]; ok || d.lifetime.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(d.lifetime)
	d.running[id] = cancel
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.running, id)
			d.mu.Unlock()
			cancel()
		}()
		d.run(ctx, id)
	}()
}

func (d *eventDispatcher) stop(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cancel, ok := d.running[id]; ok {
		cancel()
	}
}

func sleepCtx(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// run waits for attention, coalesces a burst like the local wake helper
// (20 s of quiet, at most 60 s, deliveries at least 2 minutes apart) and
// delivers one event per burst.
func (d *eventDispatcher) run(ctx context.Context, id string) {
	sub, ok, err := d.store.ConnectorEventSubscriptionByID(ctx, id)
	if err != nil || !ok {
		return
	}
	hints, release, err := d.store.WatchConnectorWorker(sub.PrincipalID, sub.ProjectID, sub.WorkerID)
	for err != nil {
		if !sleepCtx(ctx, eventPausedRecheck) {
			return
		}
		hints, release, err = d.store.WatchConnectorWorker(sub.PrincipalID, sub.ProjectID, sub.WorkerID)
	}
	defer release()
	var first, last, lastDelivery time.Time
	for ctx.Err() == nil {
		sub, ok, err = d.store.ConnectorEventSubscriptionByID(ctx, id)
		if err != nil {
			if !sleepCtx(ctx, 30*time.Second) {
				return
			}
			continue
		}
		if !ok {
			return
		}
		if !sub.ExpiresAt.IsZero() && d.now().After(sub.ExpiresAt) {
			_ = d.store.DeleteConnectorEventSubscription(ctx, sub.CredentialID, sub.ID)
			return
		}
		items, head, paused, err := d.store.ConnectorWorkerAttention(ctx, sub, eventPageLimit)
		if errors.Is(err, core.ErrConnectorEventAccess) {
			slog.Info("mcp_events_subscription_dropped", "subscription", sub.ID, "reason", "access_revoked")
			_ = d.store.DeleteConnectorEventSubscription(ctx, sub.CredentialID, sub.ID)
			return
		}
		if err != nil {
			if !sleepCtx(ctx, 30*time.Second) {
				return
			}
			continue
		}
		pending := items[:0:0]
		for _, item := range items {
			if item.Sender != sub.WorkerID {
				pending = append(pending, item)
			}
		}
		if len(pending) == 0 {
			if head > sub.After {
				_ = d.store.AdvanceConnectorEventSubscription(ctx, sub.ID, head)
			}
			first = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-hints:
			case <-time.After(eventIdleRecheck):
			}
			continue
		}
		now := d.now()
		if first.IsZero() {
			first, last = now, now
		}
		due := last.Add(eventSettle)
		if capAt := first.Add(eventSettleCap); capAt.Before(due) {
			due = capAt
		}
		if next := lastDelivery.Add(eventMinInterval); next.After(due) {
			due = next
		}
		if paused {
			due = now.Add(eventPausedRecheck)
		}
		if wait := due.Sub(now); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-hints:
				last = d.now()
			case <-time.After(wait):
			}
			continue
		}
		if !d.deliver(ctx, sub, pending) {
			return
		}
		_ = d.store.AdvanceConnectorEventSubscription(ctx, sub.ID, head)
		first, lastDelivery = time.Time{}, d.now()
	}
}

func (d *eventDispatcher) attentionPayload(ctx context.Context, sub core.ConnectorEventSubscription, items []core.ConnectorAttention) map[string]any {
	project, err := d.store.ProjectHandle(ctx, sub.ProjectID)
	if err != nil || project == "" {
		project = sub.ProjectID
	}
	messageIDs, jobIDs := []string{}, []string{}
	messages, jobs := 0, 0
	for _, item := range items {
		if item.Kind == "message" {
			messages++
			if len(messageIDs) < eventIDsInPayload {
				messageIDs = append(messageIDs, item.ID)
			}
		} else {
			jobs++
			if len(jobIDs) < eventIDsInPayload && !containsString(jobIDs, item.ID) {
				jobIDs = append(jobIDs, item.ID)
			}
		}
	}
	more := ""
	if len(items) == eventPageLimit {
		more = " or more"
	}
	summary := fmt.Sprintf("FireController: %d new message(s)%s and %d job(s) ready for worker %s in project %s. Read them with inbox_list and jobs_assigned (project %s, as_worker %s).", messages, more, jobs, sub.WorkerID, project, project, sub.WorkerID)
	return map[string]any{"project": project, "project_id": sub.ProjectID, "worker_id": sub.WorkerID, "messages": messages, "jobs_ready": jobs,
		"message_ids": messageIDs, "job_ids": jobIDs, "summary": summary}
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// deliver posts one event, retrying with the same eventId. It reports false
// when the subscription is gone and the loop should stop.
func (d *eventDispatcher) deliver(ctx context.Context, sub core.ConnectorEventSubscription, items []core.ConnectorAttention) bool {
	eventID := "evt_" + strings.TrimPrefix(sub.ID, "sub_") + "_" + strconv.FormatInt(items[len(items)-1].Sequence, 10)
	body, _ := json.Marshal(map[string]any{"eventId": eventID, "name": attentionEvent, "timestamp": d.now().UTC().Format(time.RFC3339),
		"data": d.attentionPayload(ctx, sub, items), "cursor": nil})
	for attempt := 0; ; attempt++ {
		status, err := d.post(ctx, sub, eventID, body)
		switch {
		case err == nil && status/100 == 2:
			slog.Info("mcp_events_delivered", "subscription", sub.ID, "event", eventID)
			return true
		case status == http.StatusGone:
			slog.Info("mcp_events_subscription_dropped", "subscription", sub.ID, "reason", "gone")
			_ = d.store.DeleteConnectorEventSubscription(ctx, sub.CredentialID, sub.ID)
			return false
		case status == http.StatusRequestEntityTooLarge || attempt >= len(eventRetryDelays):
			slog.Warn("mcp_events_delivery_failed", "subscription", sub.ID, "event", eventID, "status", status, "error", errString(err))
			return true
		}
		if !sleepCtx(ctx, eventRetryDelays[attempt]) {
			return false
		}
		if current, ok, err := d.store.ConnectorEventSubscriptionByID(ctx, sub.ID); err == nil && !ok {
			return false
		} else if err == nil {
			sub = current
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func signWebhook(secrets []string, id string, timestamp int64, body []byte) string {
	var signatures []string
	for _, secret := range secrets {
		key, ok := webhookKey(secret)
		if !ok {
			continue
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "."))
		mac.Write(body)
		signatures = append(signatures, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(signatures, " ")
}

func (d *eventDispatcher) signingSecrets(sub core.ConnectorEventSubscription) []string {
	secrets := []string{sub.Secret}
	if sub.PreviousSecret != "" && d.now().Before(sub.RotatedAt.Add(eventRotationOverlap)) {
		secrets = append(secrets, sub.PreviousSecret)
	}
	return secrets
}

func (d *eventDispatcher) post(ctx context.Context, sub core.ConnectorEventSubscription, id string, body []byte) (int, error) {
	return d.send(ctx, sub.CallbackURL, d.signingSecrets(sub), sub.ID, id, body, nil)
}

func (d *eventDispatcher) send(ctx context.Context, callback string, secrets []string, subscription, id string, body []byte, response *[]byte) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, eventDeliveryTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, callback, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	timestamp := d.now().Unix()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", id)
	request.Header.Set("webhook-timestamp", strconv.FormatInt(timestamp, 10))
	request.Header.Set("webhook-signature", signWebhook(secrets, id, timestamp, body))
	request.Header.Set("X-MCP-Subscription-Id", subscription)
	result, err := d.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer result.Body.Close()
	data, err := io.ReadAll(io.LimitReader(result.Body, 64<<10))
	if response != nil {
		*response = data
	}
	return result.StatusCode, err
}

// verify proves the callback endpoint holds the secret before any event,
// caching success per credential and callback URL.
func (d *eventDispatcher) verify(ctx context.Context, credential, callback, secret, subscription string) error {
	cacheKey := credential + "\x00" + callback
	d.mu.Lock()
	at, ok := d.verified[cacheKey]
	d.mu.Unlock()
	if ok && d.now().Before(at.Add(eventVerificationTTL)) {
		return nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return errors.New("challenge_failed")
	}
	challenge := base64.RawURLEncoding.EncodeToString(raw)
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	var response []byte
	status, err := d.send(ctx, callback, []string{secret}, subscription, "msg_verification_"+challenge[:16], body, &response)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			return errors.New("timeout")
		}
		return errors.New("unreachable")
	}
	var answer struct {
		Challenge string `json:"challenge"`
	}
	if status/100 != 2 || json.Unmarshal(response, &answer) != nil || subtle.ConstantTimeCompare([]byte(answer.Challenge), []byte(challenge)) != 1 {
		return errors.New("challenge_failed")
	}
	d.mu.Lock()
	d.verified[cacheKey] = d.now()
	d.mu.Unlock()
	return nil
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range []string{"100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "0.0.0.0/8", "240.0.0.0/4", "64:ff9b::/96", "2001:db8::/32"} {
		if netip.MustParsePrefix(prefix).Contains(ip) {
			return false
		}
	}
	return true
}

// newCallbackClient dials only public addresses it resolved itself, keeps the
// hostname for TLS and never follows redirects.
func newCallbackClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range addresses {
				if allowPrivateEventCallbacks || publicAddress(ip) {
					return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				}
			}
			return nil, errors.New("callback host has no public address")
		},
		TLSClientConfig:       &tls.Config{RootCAs: eventCallbackRoots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: eventDeliveryTimeout,
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{Transport: transport, Timeout: eventDeliveryTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// capabilityWriter buffers an initialize or server/discover response and adds
// `events: {}` to the advertised server capabilities, in a JSON or SSE body.
type capabilityWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capabilityWriter) Header() http.Header { return c.header }
func (c *capabilityWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}
func (c *capabilityWriter) Write(data []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(data)
}
func (c *capabilityWriter) Flush() {}

func addEventsCapability(message []byte) []byte {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(message, &envelope) != nil || envelope["result"] == nil {
		return message
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(envelope["result"], &result) != nil || result["capabilities"] == nil {
		return message
	}
	var capabilities map[string]json.RawMessage
	if json.Unmarshal(result["capabilities"], &capabilities) != nil {
		return message
	}
	capabilities["events"] = json.RawMessage(`{}`)
	var err error
	if result["capabilities"], err = json.Marshal(capabilities); err != nil {
		return message
	}
	if envelope["result"], err = json.Marshal(result); err != nil {
		return message
	}
	updated, err := json.Marshal(envelope)
	if err != nil {
		return message
	}
	return updated
}

func (c *capabilityWriter) finish(w http.ResponseWriter) {
	body := c.body.Bytes()
	if strings.HasPrefix(c.header.Get("Content-Type"), "text/event-stream") {
		lines := bytes.Split(body, []byte("\n"))
		for i, line := range lines {
			if data, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				lines[i] = append([]byte("data: "), addEventsCapability(data)...)
			}
		}
		body = bytes.Join(lines, []byte("\n"))
	} else {
		body = addEventsCapability(bytes.TrimSpace(body))
	}
	for name, values := range c.header {
		w.Header()[name] = values
	}
	w.Header().Del("Content-Length")
	status := c.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
