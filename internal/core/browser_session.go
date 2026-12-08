package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/securecookie"
)

const (
	browserSessionLifetime       = 24 * time.Hour
	browserSessionClockTolerance = 5 * time.Second
	browserSessionEnvelopeAge    = int((browserSessionLifetime + browserSessionClockTolerance) / time.Second)
)

var browserSessionID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var browserCredentialHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
var browserRouteIdentity = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Use the retained project identity contract for cookie admission and cleanup
// without widening the grammar for unrelated worker/message route segments.
type browserProjectIdentityMatcher struct{}

func (browserProjectIdentityMatcher) MatchString(id string) bool { return ValidRetainedProjectID(id) }

var browserSessionIdentity browserProjectIdentityMatcher

type browserSessionClaims struct {
	SessionID           string `json:"session_id"`
	InstanceID          string `json:"instance_id"`
	ProjectID           string `json:"project_id"`
	CredentialHash      string `json:"credential_hash"`
	ExpiresAt           int64  `json:"expires_at"`
	AllowWrites         bool   `json:"allow_writes"`
	CanEditPresentation bool   `json:"can_edit_presentation"`
	ProjectGrants       string `json:"ps,omitempty"`
}

type BrowserSession struct {
	SessionID           string `json:"session_id"`
	InstanceID          string `json:"instance_id"`
	ProjectID           string `json:"project_id"`
	ExpiresAt           string `json:"expires_at"`
	AllowWrites         bool   `json:"allow_writes"`
	CanEditPresentation bool   `json:"can_edit_presentation"`
	// A pointer keeps legacy session values comparable, with no wire change
	// when project switching was not explicitly enabled at login.
	Projects *[]BrowserSessionProject `json:"projects,omitempty"`
}

func (s *Store) browserSessionCodec() *securecookie.SecureCookie {
	derive := func(purpose string) []byte {
		mac := hmac.New(sha256.New, s.signingKey)
		_, _ = mac.Write([]byte(purpose))
		return mac.Sum(nil)
	}
	codec := securecookie.New(derive("firecontroller/browser-session/signing/v1"), derive("firecontroller/browser-session/encryption/v1"))
	codec.SetSerializer(securecookie.JSONEncoder{})
	// Renewal may preserve an absolute expiry just past a nominal lifetime
	// after a small clock rollback. The signed expiry still caps every session.
	return codec.MaxAge(browserSessionEnvelopeAge).MaxLength(4096)
}

// Only inspect an envelope freshly returned by the encoder. Gorilla v1's wire
// prefix is the authenticated timestamp (base64url of date|value|mac). A
// separate wall-clock read inside Encode can move backwards; never install a
// cookie that its normal envelope age check will reject before signed expiry.
func encodeBrowserSessionThroughExpiry(name string, claims browserSessionClaims, encode func(string, any) (string, error)) (string, error) {
	value, err := encode(name, claims)
	if err != nil {
		return "", err
	}
	issued, err := browserSessionEnvelopeTimestamp(value)
	if err != nil || issued < claims.ExpiresAt-int64(browserSessionEnvelopeAge) {
		return "", errors.New("browser cookie envelope does not cover signed expiry")
	}
	return value, nil
}

// The pinned Gorilla v1 codec encodes base64url of date|value|mac. Callers
// may trust the timestamp only for a fresh encode or after codec authentication.
func browserSessionEnvelopeTimestamp(value string) (int64, error) {
	wire, err := base64.URLEncoding.DecodeString(value)
	if err != nil {
		return 0, err
	}
	stamp, _, hasSeparator := strings.Cut(string(wire), "|")
	if !hasSeparator {
		return 0, errors.New("browser cookie envelope has no timestamp")
	}
	return strconv.ParseInt(stamp, 10, 64)
}

// BrowserSessionLocalHTTP permits insecure cookies only on literal loopback
// hosts. Proxy forwarding headers never influence transport security.
func BrowserSessionLocalHTTP(r *http.Request) bool {
	if r.TLS != nil {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

func browserSessionCookie(r *http.Request, id string) *http.Cookie {
	secure, prefix := true, "__Host-fc-browser-"
	if BrowserSessionLocalHTTP(r) {
		secure, prefix = false, "fc-local-browser-"
	}
	return &http.Cookie{Name: prefix + id, Path: "/", Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

// CreateBrowserSession derives an attenuated encrypted transport session from a
// current bearer credential with read-only capabilities. It
// allocates no durable mutation or user receipt.
func (s *Store) CreateBrowserSession(r *http.Request, id string) (BrowserSession, *http.Cookie, error) {
	return s.CreateBrowserSessionWithProjectSwitching(r, id, false)
}

// CreateBrowserSessionWithProjectSwitching optionally freezes a bounded set of
// currently readable projects without approving browser writes.
func (s *Store) CreateBrowserSessionWithProjectSwitching(r *http.Request, id string, switching bool) (BrowserSession, *http.Cookie, error) {
	return s.CreateBrowserSessionWithOptions(r, id, false, switching)
}

// CreateBrowserSessionWithOptions pins explicitly requested browser capabilities.
func (s *Store) CreateBrowserSessionWithOptions(r *http.Request, id string, allowWrites, switching bool) (BrowserSession, *http.Cookie, error) {
	return s.createBrowserSessionWithClock(r, id, allowWrites, switching, time.Now)
}

func (s *Store) createBrowserSessionWithClock(r *http.Request, id string, allowWrites, switching bool, clock func() time.Time) (BrowserSession, *http.Cookie, error) {
	if !browserSessionID.MatchString(id) {
		return BrowserSession{}, nil, Fail("validation_failed", "Provide a 32-character lowercase hexadecimal session identity.", 400)
	}
	if len(r.Header.Values("X-FC-Browser-Session")) != 0 || len(r.Header.Values("Authorization")) != 1 {
		return BrowserSession{}, nil, Fail("unauthorized", "A bearer credential is required to connect a browser session.", 401)
	}
	if len(r.Header.Values("X-FC-Instance")) != 1 {
		return BrowserSession{}, nil, Fail("validation_failed", "Provide one expected instance identity.", 400)
	}
	// The credential exchange accepts canonical IDs and stable handles, not
	// mutable publication aliases. Keep POST resolution while checking read scope.
	scope, err := s.Scope(r, "read")
	if err != nil {
		return BrowserSession{}, nil, err
	}
	if scope.connector {
		return BrowserSession{}, nil, Fail("forbidden", "A connector credential cannot create a browser session.", 403)
	}
	if !ValidRetainedProjectID(scope.ProjectID) {
		return BrowserSession{}, nil, Fail("validation_failed", "The project identity cannot be used for a browser session.", 400)
	}
	claims := browserSessionClaims{SessionID: id, InstanceID: s.instanceID, ProjectID: scope.ProjectID, CredentialHash: scope.tokenHash}
	var projects *[]BrowserSessionProject
	err = s.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		claims.AllowWrites, claims.CanEditPresentation, err = s.browserCapabilities(ctx, tx, scope, allowWrites, true)
		if err == nil && switching {
			var grants []browserProjectGrant
			grants, err = s.captureBrowserProjectGrants(ctx, tx, scope, allowWrites)
			if err == nil {
				claims.ProjectGrants = s.fitBrowserProjectGrants(browserSessionCookie(r, id).Name, claims, grants)
				projects, err = s.browserLoginProjects(ctx, tx, scope, claims)
			}
		}
		return err
	})
	if err != nil {
		return BrowserSession{}, nil, err
	}
	if allowWrites && !switching && !claims.AllowWrites {
		return BrowserSession{}, nil, Fail("forbidden", "Project write permission is required to enable browser changes.", 403)
	}
	// Sample expiry only after the bearer authorization transaction is
	// complete, even if a wall-clock correction occurred during login.
	expires := clock().UTC().Truncate(time.Second).Add(browserSessionLifetime)
	claims.ExpiresAt = expires.Unix()
	cookie := browserSessionCookie(r, id)
	cookie.Value, err = encodeBrowserSessionThroughExpiry(cookie.Name, claims, s.browserSessionCodec().Encode)
	// Validate again after the encoder has sampled its own clock.
	var finalNow time.Time
	if err == nil {
		finalNow = clock()
	}
	if err != nil || !browserSessionExpiryValid(claims.ExpiresAt, finalNow) {
		return BrowserSession{}, nil, Fail("internal_error", "The browser session could not be created.", 500)
	}
	cookie.MaxAge = browserSwitchMaxAge(expires.Sub(finalNow))
	cookie.Expires = expires
	return BrowserSession{SessionID: id, InstanceID: s.instanceID, ProjectID: scope.ProjectID, ExpiresAt: expires.Format(time.RFC3339), AllowWrites: claims.AllowWrites, CanEditPresentation: claims.CanEditPresentation, Projects: projects}, cookie, nil
}

// CurrentBrowserSession returns effective capabilities of the explicitly bound
// cookie only. A bearer credential cannot inspect or promote a browser session.
func (s *Store) CurrentBrowserSession(r *http.Request) (BrowserSession, error) {
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-FC-Browser-Session")) != 1 {
		return BrowserSession{}, Fail("unauthorized", "Select one browser session authentication method.", 401)
	}
	scope, claims, err := s.browserScope(r)
	if err != nil {
		return BrowserSession{}, err
	}
	out := BrowserSession{SessionID: claims.SessionID, InstanceID: claims.InstanceID, ProjectID: claims.ProjectID, ExpiresAt: time.Unix(claims.ExpiresAt, 0).UTC().Format(time.RFC3339)}
	err = s.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out.AllowWrites, out.CanEditPresentation, err = s.browserCapabilities(ctx, tx, scope, claims.AllowWrites, claims.CanEditPresentation)
		if err == nil {
			out.Projects, err = s.browserSelectableProjects(ctx, tx, scope, claims)
		}
		return err
	})
	return out, err
}

// RenewBrowserSession renews only an existing cookie-bound connection. Reading
// current authority never replaces the original encrypted capability ceiling.
func (s *Store) RenewBrowserSession(r *http.Request) (BrowserSession, *http.Cookie, error) {
	return s.renewBrowserSession(r, time.Now)
}

func (s *Store) renewBrowserSession(r *http.Request, clock func() time.Time) (BrowserSession, *http.Cookie, error) {
	return s.renewBrowserSessionWithEncoder(r, clock, s.browserSessionCodec().Encode)
}

func (s *Store) renewBrowserSessionWithEncoder(r *http.Request, clock func() time.Time, encode func(string, any) (string, error)) (BrowserSession, *http.Cookie, error) {
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-FC-Browser-Session")) != 1 {
		return BrowserSession{}, nil, Fail("unauthorized", "Select one browser session authentication method.", 401)
	}
	if err := BrowserSessionOrigin(r, true); err != nil {
		return BrowserSession{}, nil, err
	}
	// The transport is POST because it replaces a cookie, but renewal requires
	// read access even when the original connection cannot perform mutations.
	readRequest := r.Clone(r.Context())
	readRequest.Method = http.MethodGet
	scope, claims, err := s.browserScope(readRequest)
	if err != nil {
		return BrowserSession{}, nil, err
	}
	var writes, presentation bool
	var projects *[]BrowserSessionProject
	err = s.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		writes, presentation, err = s.browserCapabilities(ctx, tx, scope, claims.AllowWrites, claims.CanEditPresentation)
		if err == nil {
			projects, err = s.browserSelectableProjects(ctx, tx, scope, claims)
		}
		return err
	})
	if err != nil {
		return BrowserSession{}, nil, err
	}
	now := clock().UTC()
	if !browserSessionExpiryValid(claims.ExpiresAt, now) {
		return BrowserSession{}, nil, Fail("unauthorized", "The browser session has expired; connect again.", 401)
	}
	expires := now.Truncate(time.Second).Add(browserSessionLifetime)
	if expires.Unix() < claims.ExpiresAt {
		// A small tolerated wall-clock rollback must not shorten the
		// existing signed lifetime when its cookie is replaced.
		expires = time.Unix(claims.ExpiresAt, 0).UTC()
	}
	claims.ExpiresAt = expires.Unix()
	cookie := browserSessionCookie(r, claims.SessionID)
	cookie.Value, err = encodeBrowserSessionThroughExpiry(cookie.Name, claims, encode)
	// Validate again after the encoder has sampled its own clock.
	var finalNow time.Time
	if err == nil {
		finalNow = clock()
	}
	if err != nil || !browserSessionExpiryValid(claims.ExpiresAt, finalNow) {
		return BrowserSession{}, nil, Fail("internal_error", "The browser session could not be renewed.", 500)
	}
	cookie.MaxAge = browserSwitchMaxAge(expires.Sub(finalNow))
	cookie.Expires = expires
	return BrowserSession{SessionID: claims.SessionID, InstanceID: claims.InstanceID, ProjectID: claims.ProjectID, ExpiresAt: expires.Format(time.RFC3339), AllowWrites: writes, CanEditPresentation: presentation, Projects: projects}, cookie, nil
}

func (s *Store) browserCapabilities(ctx context.Context, q querier, scope Scope, requested, allowPresentation bool) (bool, bool, error) {
	if !requested {
		return false, false, nil
	}
	// Probe original authority without widening the caller's read scope. Browser
	// lifetime and project binding remain enforced by authorize.
	scope.readOnly = false
	if err := s.authorize(ctx, q, scope, "write"); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == "forbidden" {
			return false, false, nil
		}
		return false, false, err
	}
	if !allowPresentation {
		return true, false, nil
	}
	if err := s.authorize(ctx, q, scope, "admin"); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == "forbidden" {
			return true, false, nil
		}
		return false, false, err
	}
	return true, true, nil
}

// ExpireBrowserSession clears only the explicitly selected tab's cookie. It
// deliberately works after the session expires and never revokes a credential.
func ExpireBrowserSession(r *http.Request) (*http.Cookie, string, error) {
	values := r.Header.Values("X-FC-Browser-Session")
	if len(values) != 1 || !browserSessionID.MatchString(values[0]) {
		return nil, "", Fail("validation_failed", "Select one valid browser session identity.", 400)
	}
	if len(r.Header.Values("Authorization")) != 0 {
		return nil, "", Fail("unauthorized", "Select one authentication method.", 401)
	}
	cookie := browserSessionCookie(r, values[0])
	cookie.MaxAge = -1
	cookie.Expires = time.Unix(1, 0).UTC()
	return cookie, values[0], nil
}

func (s *Store) authenticateBrowserSession(r *http.Request) (Scope, error) {
	scope, _, err := s.browserScope(r)
	return scope, err
}

func (s *Store) browserScope(r *http.Request) (Scope, browserSessionClaims, error) {
	if len(r.Header.Values("X-FC-Session")) != 0 {
		return Scope{}, browserSessionClaims{}, Fail("validation_failed", "Client connection attribution requires bearer authentication.", 400)
	}
	bad := Fail("unauthorized", "A valid browser session is required; connect again.", 401)
	values := r.Header.Values("X-FC-Browser-Session")
	if len(values) != 1 || !browserSessionID.MatchString(values[0]) {
		return Scope{}, browserSessionClaims{}, bad
	}
	cookie := browserSessionCookie(r, values[0])
	matches := 0
	value := ""
	for _, c := range r.Cookies() {
		if c.Name == cookie.Name {
			matches++
			value = c.Value
		}
	}
	if matches != 1 || len(value) > 4096 {
		return Scope{}, browserSessionClaims{}, bad
	}
	var claims browserSessionClaims
	if s.browserSessionCodec().Decode(cookie.Name, value, &claims) != nil || claims.SessionID != values[0] || claims.InstanceID != s.instanceID || !browserRouteIdentity.MatchString(claims.InstanceID) || !browserSessionIdentity.MatchString(claims.ProjectID) || !browserCredentialHash.MatchString(claims.CredentialHash) || !browserSessionExpiryValid(claims.ExpiresAt, time.Now()) {
		return Scope{}, browserSessionClaims{}, bad
	}
	if !browserProjectGrantsValid(claims) {
		return Scope{}, browserSessionClaims{}, bad
	}
	worker := r.Header.Get("X-FC-Worker")
	if len(r.Header.Values("X-FC-Worker")) > 1 || len(worker) > 128 {
		return Scope{}, browserSessionClaims{}, Fail("validation_failed", "Select at most one valid worker identity.", 400)
	}
	if len(r.Header.Values("X-FC-Instance")) != 1 {
		return Scope{}, browserSessionClaims{}, Fail("validation_failed", "Provide one expected instance identity.", 400)
	}
	if err := s.checkExpectedInstance(r); err != nil {
		return Scope{}, browserSessionClaims{}, err
	}
	var principal string
	err := s.db.QueryRowContext(r.Context(), `SELECT principal_id FROM credentials WHERE token_sha256=? AND revoked=0 AND NOT EXISTS (SELECT 1 FROM connector_credentials WHERE credential_id=credentials.id)`, claims.CredentialHash).Scan(&principal)
	if errors.Is(err, sql.ErrNoRows) {
		return Scope{}, browserSessionClaims{}, bad
	}
	if err != nil {
		return Scope{}, browserSessionClaims{}, storageError(err)
	}
	projectReference := r.PathValue("project_id")
	project := projectReference
	if project == "" {
		if r.URL.Path != "/api/v1/instance" {
			return Scope{}, browserSessionClaims{}, Fail("forbidden", "The browser session permits only its project reads.", 403)
		}
		project = claims.ProjectID
	} else if resolved, resolveErr := s.resolveRequestProjectID(r, project); resolveErr != nil {
		return Scope{}, browserSessionClaims{}, resolveErr
	} else {
		project = resolved
	}
	if project != claims.ProjectID {
		return Scope{}, browserSessionClaims{}, Fail("forbidden", "The browser session permits only its project reads.", 403)
	}
	scope := Scope{PrincipalID: principal, ProjectID: project, WorkerID: worker, tokenHash: claims.CredentialHash, instanceID: s.instanceID, readOnly: true, expiresAt: time.Unix(claims.ExpiresAt, 0), sessionProject: claims.ProjectID, sessionManage: claims.CanEditPresentation}
	// Every read remains attenuated, including /instance and administrator
	// credentials. Only these explicit mutation routes can widen to write.
	permission := "read"
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !claims.AllowWrites || !browserMutationAllowed(r, projectReference) || r.Method == http.MethodPut && !claims.CanEditPresentation {
			return Scope{}, browserSessionClaims{}, Fail("forbidden", "The browser session does not permit this operation.", 403)
		}
		if err = BrowserSessionOrigin(r, true); err != nil {
			return Scope{}, browserSessionClaims{}, err
		}
		scope.readOnly = false
		permission = "write"
	}
	if err = s.authorize(r.Context(), s.db, scope, permission); err != nil {
		return Scope{}, browserSessionClaims{}, err
	}
	return scope, claims, nil
}

func browserSessionExpiryValid(expiresAt int64, now time.Time) bool {
	return expiresAt > now.Unix() && expiresAt <= now.Add(browserSessionLifetime+browserSessionClockTolerance).Unix()
}
