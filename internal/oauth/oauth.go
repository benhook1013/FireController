// Package oauth serves the OAuth 2.1 authorization server that lets remote MCP
// clients connect with the operator's browser sign-in instead of a pasted
// connector token. Metadata follows RFC 8414 and RFC 9728, clients register
// with RFC 7591, codes require PKCE S256 and redirects carry RFC 9207 iss.
// Consent mints an ordinary worker-bound connector credential (see core).
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/apiroutes"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const (
	codeTTL          = 5 * time.Minute
	codeLimit        = 256
	formBytes        = 16 << 10
	registrationRate = 30 // per hour, instance-wide
	scopeName        = "mcp"
)

var (
	pkceValue    = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	customScheme = regexp.MustCompile(`^[a-z][a-z0-9+.-]{1,40}$`)
)

// Server holds pending authorization codes in memory. A restart drops them and
// the client simply starts authorization again.
type Server struct {
	store    *core.Store
	issuer   string
	resource string
	host     string

	mu            sync.Mutex
	codes         map[string]pendingCode
	registrations []time.Time
	now           func() time.Time
}

type pendingCode struct {
	clientID, redirectURI, challenge, resource string
	approver                                   core.OAuthApprover
	selections                                 []core.OAuthSelection
	expires                                    time.Time
}

// New serves OAuth for the remote MCP resource at origin + "/mcp".
func New(store *core.Store, origin string) *Server {
	return &Server{store: store, issuer: origin, resource: origin + "/mcp", host: strings.TrimPrefix(origin, "https://"), codes: map[string]pendingCode{}, now: time.Now}
}

// ResourceMetadataURL is advertised in the /mcp bearer challenge.
func (s *Server) ResourceMetadataURL() string {
	return s.issuer + "/.well-known/oauth-protected-resource/mcp"
}

// Register mounts the OAuth endpoints. The consent page itself is a browser
// route at /oauth/authorize that calls the /api/v1/oauth/authorization API.
func (s *Server) Register(mux apiroutes.Registrar) {
	private := apiroutes.Private(mux)
	private.HandleFunc("/.well-known/oauth-protected-resource", s.public(s.protectedResource))
	private.HandleFunc("/.well-known/oauth-protected-resource/mcp", s.public(s.protectedResource))
	private.HandleFunc("/.well-known/oauth-authorization-server", s.public(s.authorizationServer))
	private.HandleFunc("/.well-known/oauth-authorization-server/mcp", s.public(s.authorizationServer))
	private.HandleFunc("/oauth/register", s.public(s.registerClient))
	private.HandleFunc("/oauth/token", s.public(s.token))
	private.HandleFunc("/oauth/revoke", s.public(s.revoke))
	private.HandleFunc("GET /api/v1/oauth/authorization", s.browser(s.describe))
	private.HandleFunc("POST /api/v1/oauth/authorization", s.browser(s.decide))
	private.HandleFunc("GET /api/v1/oauth/apps", s.browser(s.apps))
	private.HandleFunc("DELETE /api/v1/oauth/apps/{grant_id}", s.browser(s.disconnect))
	private.HandleFunc("PUT /api/v1/oauth/apps/{grant_id}/projects/{project_id}/workers", s.browser(s.changeWorkers))
}

// public wraps endpoints used by MCP clients, including browser-based ones,
// with CORS and no-store. They never read cookies.
func (s *Server) public(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Protocol-Version")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if !strings.EqualFold(r.Host, s.host) {
			oauthError(w, http.StatusNotFound, "invalid_request", "This authorization server is unavailable on this host.")
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func (s *Server) browser(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !strings.EqualFold(r.Host, s.host) {
			core.WriteError(w, core.Fail("not_found", "This authorization server is unavailable on this host.", 404))
			return
		}
		next(w, r)
	}
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Server) protectedResource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Use GET.")
		return
	}
	writeJSON(w, 200, map[string]any{
		"resource":                 s.resource,
		"authorization_servers":    []string{s.issuer},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{scopeName},
		"resource_name":            "FireController",
	})
}

func (s *Server) authorizationServer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Use GET.")
		return
	}
	methods := []string{"none", "client_secret_post", "client_secret_basic"}
	writeJSON(w, 200, map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + "/oauth/authorize",
		"token_endpoint":                                 s.issuer + "/oauth/token",
		"registration_endpoint":                          s.issuer + "/oauth/register",
		"revocation_endpoint":                            s.issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          methods,
		"revocation_endpoint_auth_methods_supported":     methods,
		"scopes_supported":                               []string{scopeName},
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          false,
	})
}

// validRedirect admits HTTPS, loopback HTTP (RFC 8252, any port) and
// private-use schemes of native apps. Fragments and credentials are refused.
func validRedirect(raw string) bool {
	if len(raw) == 0 || len(raw) > 512 || !utf8.ValidString(raw) || strings.ContainsFunc(raw, unicode.IsSpace) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || strings.Contains(raw, "#") || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return u.Host != "" && u.Opaque == ""
	case "http":
		return loopback(u.Hostname()) && u.Opaque == ""
	case "javascript", "data", "file", "vbscript", "about", "blob", "ws", "wss", "ftp", "mailto", "tel", "sms":
		return false
	}
	return customScheme.MatchString(u.Scheme)
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// matchRedirect requires exact equality, except that a loopback HTTP redirect
// may use any port (RFC 8252 section 7.3).
func matchRedirect(registered []string, presented string) bool {
	p, err := url.Parse(presented)
	if err != nil {
		return false
	}
	for _, candidate := range registered {
		if candidate == presented {
			return true
		}
		c, err := url.Parse(candidate)
		if err == nil && c.Scheme == "http" && p.Scheme == "http" && loopback(c.Hostname()) && c.Hostname() == p.Hostname() && c.Path == p.Path && c.RawQuery == p.RawQuery {
			return true
		}
	}
	return false
}

func (s *Server) allowRegistration() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := s.now().Add(-time.Hour)
	kept := s.registrations[:0]
	for _, at := range s.registrations {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	s.registrations = kept
	if len(kept) >= registrationRate {
		return false
	}
	s.registrations = append(s.registrations, s.now())
	return true
}

func (s *Server) registerClient(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Use POST.")
		return
	}
	var body struct {
		RedirectURIs  []string `json:"redirect_uris"`
		ClientName    string   `json:"client_name"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, formBytes))
	if err != nil || json.Unmarshal(data, &body) != nil {
		oauthError(w, 400, "invalid_client_metadata", "Send one JSON client registration of at most 16 KiB.")
		return
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > 8 {
		oauthError(w, 400, "invalid_redirect_uri", "Register one to eight redirect URIs.")
		return
	}
	for _, uri := range body.RedirectURIs {
		if !validRedirect(uri) {
			oauthError(w, 400, "invalid_redirect_uri", "Redirect URIs must use HTTPS, loopback HTTP or a private-use scheme, without a fragment.")
			return
		}
	}
	for _, grant := range body.GrantTypes {
		if grant != "authorization_code" && grant != "refresh_token" {
			oauthError(w, 400, "invalid_client_metadata", "Only the authorization_code and refresh_token grants are supported.")
			return
		}
	}
	for _, response := range body.ResponseTypes {
		if response != "code" {
			oauthError(w, 400, "invalid_client_metadata", "Only the code response type is supported.")
			return
		}
	}
	method := body.AuthMethod
	if method == "" {
		method = "client_secret_basic" // RFC 7591 default
	}
	if method != "none" && method != "client_secret_post" && method != "client_secret_basic" {
		oauthError(w, 400, "invalid_client_metadata", "Use token_endpoint_auth_method none, client_secret_post or client_secret_basic.")
		return
	}
	name := strings.TrimSpace(body.ClientName)
	if name == "" {
		name = "Unnamed client"
	}
	if utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		oauthError(w, 400, "invalid_client_metadata", "Use a client_name of at most 80 printable characters.")
		return
	}
	if !s.allowRegistration() {
		w.Header().Set("Retry-After", "600")
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many client registrations; try again later.")
		return
	}
	client, secret, err := s.store.RegisterOAuthClient(r.Context(), name, method, body.RedirectURIs)
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Client registration is unavailable.")
		return
	}
	response := map[string]any{
		"client_id": client.ID, "client_id_issued_at": s.now().Unix(), "client_name": client.Name,
		"redirect_uris": client.RedirectURIs, "token_endpoint_auth_method": client.AuthMethod,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	if secret != "" {
		response["client_secret"], response["client_secret_expires_at"] = secret, 0
	}
	writeJSON(w, http.StatusCreated, response)
}

// authorizationRequest is the validated front-channel request. Until the
// client and redirect are known, failures are shown on the page; after that
// they are returned to the client's redirect.
type authorizationRequest struct {
	client      core.OAuthClient
	redirectURI string
	challenge   string
	state       string
	resource    string
}

type requestFailure struct {
	redirect    bool
	code, about string
}

func (s *Server) validResource(value string) bool {
	return value == s.resource || value == s.resource+"/"
}

func (s *Server) parseAuthorization(ctx context.Context, q url.Values) (authorizationRequest, *requestFailure) {
	for key, values := range q {
		if len(values) != 1 {
			return authorizationRequest{}, &requestFailure{false, "invalid_request", "Repeat no authorization parameter (" + key + ")."}
		}
	}
	var req authorizationRequest
	client, err := s.store.LookupOAuthClient(ctx, q.Get("client_id"))
	if err != nil {
		return req, &requestFailure{false, "invalid_client", "This app is not registered with FireController. Start the connection again from the app."}
	}
	req.client = client
	redirect := q.Get("redirect_uri")
	if redirect == "" && len(client.RedirectURIs) == 1 {
		redirect = client.RedirectURIs[0]
	}
	if !matchRedirect(client.RedirectURIs, redirect) {
		return req, &requestFailure{false, "invalid_request", "The app's return address does not match its registration."}
	}
	req.redirectURI = redirect
	req.state = q.Get("state")
	if len(req.state) > 2048 {
		return req, &requestFailure{true, "invalid_request", "The state parameter is too long."}
	}
	if q.Get("response_type") != "code" {
		return req, &requestFailure{true, "unsupported_response_type", "Only the code response type is supported."}
	}
	if q.Get("code_challenge_method") != "S256" || !pkceValue.MatchString(q.Get("code_challenge")) {
		return req, &requestFailure{true, "invalid_request", "PKCE with code_challenge_method S256 is required."}
	}
	req.challenge = q.Get("code_challenge")
	if resource := q.Get("resource"); resource != "" {
		if !s.validResource(resource) {
			return req, &requestFailure{true, "invalid_target", "The requested resource is not served here."}
		}
		req.resource = resource
	}
	if len(q.Get("scope")) > 512 {
		return req, &requestFailure{true, "invalid_scope", "The requested scope is too long."}
	}
	return req, nil
}

func (s *Server) redirectWith(req authorizationRequest, values url.Values) string {
	u, _ := url.Parse(req.redirectURI)
	q := u.Query()
	for key, value := range values {
		q[key] = value
	}
	if req.state != "" {
		q.Set("state", req.state)
	}
	q.Set("iss", s.issuer)
	u.RawQuery = q.Encode()
	return u.String()
}

func host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Host == "" {
		return u.Scheme + ":"
	}
	return u.Host
}

// describe returns what the consent page shows. It requires the browser-wide
// sign-in; without one the page asks the person to sign in first.
func (s *Server) describe(w http.ResponseWriter, r *http.Request) {
	req, failure := s.parseAuthorization(r.Context(), r.URL.Query())
	if failure != nil && !failure.redirect {
		core.WriteError(w, core.Fail("invalid_authorization_request", failure.about, 400))
		return
	}
	view := map[string]any{"client_name": req.client.Name, "redirect_host": host(req.redirectURI)}
	if failure != nil {
		view["error_redirect"] = s.redirectWith(req, url.Values{"error": {failure.code}, "error_description": {failure.about}})
		core.WriteJSON(w, 200, view)
		return
	}
	_, projects, err := s.store.OAuthConsentProjects(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if projects == nil {
		projects = []core.OAuthProject{}
	}
	view["projects"] = projects
	core.WriteJSON(w, 200, view)
}

// decide records the person's answer. Approval stores a single-use code bound
// to the PKCE challenge, redirect and consented bindings.
func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	if err := core.BrowserSessionOrigin(r, true); err != nil {
		core.WriteError(w, err)
		return
	}
	var body struct {
		Request   string `json:"request"`
		Decision  string `json:"decision"`
		Selection []struct {
			ProjectID           string   `json:"project_id"`
			WorkerID            string   `json:"worker_id"`
			AdditionalWorkerIDs []string `json:"additional_worker_ids"`
			Access              string   `json:"access"`
		} `json:"projects"`
	}
	if err := core.ReadJSON(w, r, &body); err != nil {
		core.WriteError(w, err)
		return
	}
	query, err := url.ParseQuery(body.Request)
	if err != nil || len(body.Request) > 8192 {
		core.WriteError(w, core.Fail("invalid_authorization_request", "The authorization request is malformed.", 400))
		return
	}
	req, failure := s.parseAuthorization(r.Context(), query)
	if failure != nil {
		if !failure.redirect {
			core.WriteError(w, core.Fail("invalid_authorization_request", failure.about, 400))
			return
		}
		core.WriteJSON(w, 200, map[string]string{"redirect_to": s.redirectWith(req, url.Values{"error": {failure.code}, "error_description": {failure.about}})})
		return
	}
	// The sign-in must be current for either answer, so a cross-site page
	// cannot use this endpoint to bounce a person through a denial.
	approver, projects, err := s.store.OAuthConsentProjects(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	switch body.Decision {
	case "deny":
		core.WriteJSON(w, 200, map[string]string{"redirect_to": s.redirectWith(req, url.Values{"error": {"access_denied"}, "error_description": {"The request was declined."}})})
		return
	case "approve":
	default:
		core.WriteError(w, core.Fail("validation_failed", "Decide approve or deny.", 400))
		return
	}
	selections := make([]core.OAuthSelection, 0, len(body.Selection))
	for _, choice := range body.Selection {
		if choice.Access != "read" && choice.Access != "write" {
			core.WriteError(w, core.Fail("validation_failed", "Choose read or write access for each project.", 400))
			return
		}
		selections = append(selections, core.OAuthSelection{ProjectID: choice.ProjectID, WorkerID: choice.WorkerID, AdditionalWorkerIDs: choice.AdditionalWorkerIDs, Write: choice.Access == "write"})
	}
	if err := core.CheckOAuthSelections(projects, selections); err != nil {
		core.WriteError(w, err)
		return
	}
	code, err := randomToken("fco_ac_")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if !s.storeCode(digest(code), pendingCode{clientID: req.client.ID, redirectURI: req.redirectURI, challenge: req.challenge, resource: req.resource, approver: approver, selections: selections, expires: s.now().Add(codeTTL)}) {
		core.WriteError(w, core.Fail("overloaded", "Too many pending approvals; try again shortly.", 503))
		return
	}
	core.WriteJSON(w, 200, map[string]string{"redirect_to": s.redirectWith(req, url.Values{"code": {code}})})
}

func randomToken(prefix string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", core.Fail("internal_error", "Secure randomness is unavailable.", 500)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return string(sum[:])
}

func (s *Server) storeCode(key string, code pendingCode) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, pending := range s.codes {
		if !pending.expires.After(now) {
			delete(s.codes, k)
		}
	}
	if len(s.codes) >= codeLimit {
		return false
	}
	s.codes[key] = code
	return true
}

// takeCode removes the code on first presentation, so a replay always fails.
func (s *Server) takeCode(code string) (pendingCode, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := digest(code)
	pending, ok := s.codes[key]
	delete(s.codes, key)
	return pending, ok && pending.expires.After(s.now())
}

// authenticateClient applies the client's registered token endpoint method.
func (s *Server) authenticateClient(w http.ResponseWriter, r *http.Request, form url.Values) (core.OAuthClient, bool) {
	fail := func(basic bool) (core.OAuthClient, bool) {
		if basic {
			w.Header().Set("WWW-Authenticate", `Basic realm="FireController"`)
		}
		oauthError(w, http.StatusUnauthorized, "invalid_client", "Client authentication failed.")
		return core.OAuthClient{}, false
	}
	id, secret, basic := r.BasicAuth()
	if basic {
		var err1, err2 error
		id, err1 = url.QueryUnescape(id)
		secret, err2 = url.QueryUnescape(secret)
		if err1 != nil || err2 != nil || form.Has("client_secret") || form.Has("client_id") && form.Get("client_id") != id {
			return fail(true)
		}
	} else {
		id, secret = form.Get("client_id"), form.Get("client_secret")
	}
	client, err := s.store.LookupOAuthClient(r.Context(), id)
	if err != nil {
		return fail(basic)
	}
	switch client.AuthMethod {
	case "none":
		if basic || secret != "" {
			return fail(basic)
		}
	case "client_secret_basic":
		if !basic || !client.CheckSecret(secret) {
			return fail(basic)
		}
	case "client_secret_post":
		if basic || !client.CheckSecret(secret) {
			return fail(basic)
		}
	default:
		return fail(basic)
	}
	return client, true
}

func readForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Use POST.")
		return nil, false
	}
	if mediaType := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]); !strings.EqualFold(mediaType, "application/x-www-form-urlencoded") {
		oauthError(w, 400, "invalid_request", "Send application/x-www-form-urlencoded.")
		return nil, false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, formBytes))
	if err != nil {
		oauthError(w, 400, "invalid_request", "The request body is too large.")
		return nil, false
	}
	form, err := url.ParseQuery(string(data))
	if err != nil {
		oauthError(w, 400, "invalid_request", "The request body is malformed.")
		return nil, false
	}
	for key, values := range form {
		if len(values) != 1 {
			oauthError(w, 400, "invalid_request", "Repeat no parameter ("+key+").")
			return nil, false
		}
	}
	return form, true
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	form, ok := readForm(w, r)
	if !ok {
		return
	}
	client, ok := s.authenticateClient(w, r, form)
	if !ok {
		return
	}
	if resource := form.Get("resource"); resource != "" && !s.validResource(resource) {
		oauthError(w, 400, "invalid_target", "The requested resource is not served here.")
		return
	}
	var tokens core.OAuthTokens
	var err error
	switch form.Get("grant_type") {
	case "authorization_code":
		pending, found := s.takeCode(form.Get("code"))
		verifier := form.Get("code_verifier")
		challenge := sha256.Sum256([]byte(verifier))
		if !found || pending.clientID != client.ID || pending.redirectURI != form.Get("redirect_uri") && form.Get("redirect_uri") != "" ||
			!pkceValue.MatchString(verifier) || subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(challenge[:])), []byte(pending.challenge)) != 1 {
			oauthError(w, 400, "invalid_grant", "The authorization code is invalid, expired or already used.")
			return
		}
		tokens, err = s.store.IssueOAuthGrant(r.Context(), pending.approver, client.ID, pending.selections)
	case "refresh_token":
		tokens, err = s.store.RefreshOAuthGrant(r.Context(), client.ID, form.Get("refresh_token"))
	default:
		oauthError(w, 400, "unsupported_grant_type", "Use authorization_code or refresh_token.")
		return
	}
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Status < 500 {
			oauthError(w, 400, "invalid_grant", failure.Message)
			return
		}
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Token issuance is temporarily unavailable.")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": tokens.Access, "token_type": "Bearer", "expires_in": tokens.ExpiresIn, "refresh_token": tokens.Refresh, "scope": scopeName})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	form, ok := readForm(w, r)
	if !ok {
		return
	}
	client, ok := s.authenticateClient(w, r, form)
	if !ok {
		return
	}
	if err := s.store.RevokeOAuthToken(r.Context(), client.ID, form.Get("token")); err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Revocation is temporarily unavailable.")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	apps, err := s.store.ListOAuthApps(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"apps": apps})
}

func (s *Server) changeWorkers(w http.ResponseWriter, r *http.Request) {
	var body struct {
		All       bool     `json:"all"`
		WorkerIDs []string `json:"worker_ids"`
	}
	if err := core.ReadJSON(w, r, &body); err != nil {
		core.WriteError(w, err)
		return
	}
	id, project := r.PathValue("grant_id"), r.PathValue("project_id")
	if err := s.store.ChangeOAuthAppWorkers(r, id, project, body.All, body.WorkerIDs); err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"id": id, "project_id": project, "changed": true})
}

func (s *Server) disconnect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("grant_id")
	if err := s.store.DisconnectOAuthApp(r, id); err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"id": id, "disconnected": true})
}
