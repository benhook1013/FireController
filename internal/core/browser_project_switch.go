package core

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

const browserProjectLimit = 8

type BrowserSessionProject struct {
	ID     string `json:"id"`
	Handle string `json:"handle"`
	Name   string `json:"name"`
}

// Only identities and role ceilings belong in the encrypted cookie. Names and
// handles are looked up under current authorization, never retained as grants.
// The compact signed field is a comma-separated list of opaque-id:role entries;
// role 0 is read, 1 adds write, and 3 adds presentation management.
type browserProjectGrant struct {
	id           string
	writes       bool
	presentation bool
}

func browserProjectGrants(claims browserSessionClaims) ([]browserProjectGrant, bool) {
	if claims.ProjectGrants == "" {
		return nil, true
	}
	parts := strings.Split(claims.ProjectGrants, ",")
	if len(parts) > browserProjectLimit {
		return nil, false
	}
	grants := make([]browserProjectGrant, 0, len(parts))
	seen, current := map[string]bool{}, false
	for _, part := range parts {
		id, role, ok := strings.Cut(part, ":")
		if !ok || !browserSessionIdentity.MatchString(id) || seen[id] || role != "0" && role != "1" && role != "3" {
			return nil, false
		}
		seen[id] = true
		grant := browserProjectGrant{id: id, writes: role != "0", presentation: role == "3"}
		if id == claims.ProjectID {
			current = true
			if grant.writes != claims.AllowWrites || grant.presentation != claims.CanEditPresentation {
				return nil, false
			}
		}
		grants = append(grants, grant)
	}
	return grants, current
}

func browserProjectGrantsValid(claims browserSessionClaims) bool {
	_, valid := browserProjectGrants(claims)
	return valid
}

func (s *Store) captureBrowserProjectGrants(ctx context.Context, tx *sql.Tx, scope Scope) (string, error) {
	grants, err := s.credentialBrowserProjectGrants(ctx, tx, scope, nil)
	if err != nil {
		return "", err
	}
	// A one-project sign-in still records its entry, so switching stays on and
	// projects the credential gains later can appear without signing in again.
	entries := make([]string, 0, len(grants))
	for _, grant := range grants {
		entries = append(entries, grant.entry())
	}
	return strings.Join(entries, ","), nil
}

// entry is the grant's saved form in a sign-in's project list.
func (g browserProjectGrant) entry() string {
	role := "0"
	if g.writes {
		role = "1"
	}
	if g.presentation {
		role = "3"
	}
	return g.id + ":" + role
}

// withBrowserProjectGrant saves a project picked up after sign-in into the
// list, with the ceiling it was opened at. Every session's project must be on
// its saved list, or the new tab's cookie is refused on first use.
func withBrowserProjectGrant(grants string, target browserProjectGrant) string {
	if grants == "" {
		return grants
	}
	for _, part := range strings.Split(grants, ",") {
		if id, _, _ := strings.Cut(part, ":"); id == target.id {
			return grants
		}
	}
	return grants + "," + target.entry()
}

// credentialBrowserProjectGrants lists the projects the credential can read
// now, current project first, with their current capability ceilings. Projects
// in skip are left out without being probed.
func (s *Store) credentialBrowserProjectGrants(ctx context.Context, tx *sql.Tx, scope Scope, skip map[string]bool) ([]browserProjectGrant, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id FROM projects p JOIN credentials c ON c.token_sha256=?
		WHERE c.revoked=0 AND NOT EXISTS(SELECT 1 FROM connector_credentials b WHERE b.credential_id=c.id)
		AND (c.is_admin=1 OR EXISTS(SELECT 1 FROM grants g WHERE g.credential_id=c.id AND g.project_id=p.id AND g.can_read=1))
		ORDER BY p.id<>?,p.id LIMIT ?`, scope.tokenHash, scope.ProjectID, browserProjectLimit+len(skip))
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !skip[id] {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	var grants []browserProjectGrant
	for _, id := range ids {
		projectScope := scope
		projectScope.ProjectID, projectScope.WorkerID = id, ""
		if !browserSessionIdentity.MatchString(id) {
			return nil, Fail("internal_error", "The browser project selection could not be created.", 500)
		}
		if err := s.authorize(ctx, tx, projectScope, "read"); err != nil {
			var e *Error
			if skip != nil && errors.As(err, &e) && (e.Code == "forbidden" || e.Code == "not_found") {
				continue
			}
			return nil, err
		}
		writes, presentation, err := s.browserCapabilities(ctx, tx, projectScope, true, true)
		if err != nil {
			return nil, err
		}
		grants = append(grants, browserProjectGrant{id: id, writes: writes, presentation: presentation})
	}
	return grants, nil
}

// browserCurrentGrants is the switching sign-in's project list: its saved
// grants, with their saved ceilings, followed by projects the credential came
// to read after signing in, at their current ceilings. A project the credential
// lost is dropped later by the per-project authorization.
func (s *Store) browserCurrentGrants(ctx context.Context, tx *sql.Tx, source Scope, claims browserSessionClaims) ([]browserProjectGrant, error) {
	if claims.ProjectGrants == "" {
		return nil, nil
	}
	grants, valid := browserProjectGrants(claims)
	if !valid {
		return nil, Fail("unauthorized", "A valid browser session is required; connect again.", 401)
	}
	if len(grants) >= browserProjectLimit {
		return grants, nil
	}
	saved := map[string]bool{}
	for _, grant := range grants {
		saved[grant.id] = true
	}
	probe := Scope{PrincipalID: source.PrincipalID, ProjectID: claims.ProjectID, tokenHash: claims.CredentialHash,
		instanceID: claims.InstanceID, expiresAt: time.Unix(claims.ExpiresAt, 0)}
	later, err := s.credentialBrowserProjectGrants(ctx, tx, probe, saved)
	if err != nil {
		return nil, err
	}
	if room := browserProjectLimit - len(grants); len(later) > room {
		later = later[:room]
	}
	return append(grants, later...), nil
}

// This explicit path is used only with verified encrypted grants. It creates a
// fresh project-bound read scope, not a reusable cross-project native scope, and
// intentionally never copies the source project's worker or management ceiling.
func browserTargetScope(source Scope, claims browserSessionClaims, grant browserProjectGrant) Scope {
	return Scope{PrincipalID: source.PrincipalID, ProjectID: grant.id, tokenHash: claims.CredentialHash,
		instanceID: claims.InstanceID, readOnly: true, expiresAt: time.Unix(claims.ExpiresAt, 0),
		sessionProject: grant.id, sessionManage: grant.presentation}
}

func (s *Store) browserSelectableProjects(ctx context.Context, tx *sql.Tx, source Scope, claims browserSessionClaims) (*[]BrowserSessionProject, error) {
	if claims.ProjectGrants == "" {
		return nil, nil
	}
	grants, err := s.browserCurrentGrants(ctx, tx, source, claims)
	if err != nil {
		return nil, err
	}
	projects := make([]BrowserSessionProject, 0, len(grants))
	for _, grant := range grants {
		scope := browserTargetScope(source, claims, grant)
		if err := s.authorize(ctx, tx, scope, "read"); err != nil {
			var e *Error
			if errors.As(err, &e) && (e.Code == "forbidden" || e.Code == "not_found") {
				continue
			}
			return nil, err
		}
		project := BrowserSessionProject{ID: grant.id}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(h.handle,p.id),p.name FROM projects p
			LEFT JOIN project_handles h ON h.project_id=p.id WHERE p.id=?`, grant.id).Scan(&project.Handle, &project.Name); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return &projects, nil
}

// SwitchBrowserSession mints a new independently project-bound cookie for one
// of the sign-in's current grants (see browserCurrentGrants). It does not renew expiry or revoke the source;
// a lost response must leave that source available for client recovery.
func (s *Store) SwitchBrowserSession(r *http.Request, project, id string) (BrowserSession, *http.Cookie, error) {
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-FC-Browser-Session")) != 1 {
		return BrowserSession{}, nil, Fail("unauthorized", "Select one browser session authentication method.", 401)
	}
	if err := BrowserSessionOrigin(r, true); err != nil {
		return BrowserSession{}, nil, err
	}
	if !browserSessionID.MatchString(id) || !browserSessionIdentity.MatchString(project) {
		return BrowserSession{}, nil, Fail("validation_failed", "Provide an exact project identity and a new 32-character lowercase hexadecimal session identity.", 400)
	}
	readRequest := r.Clone(r.Context())
	readRequest.Method = http.MethodGet
	source, claims, err := s.browserScope(readRequest)
	if err != nil {
		return BrowserSession{}, nil, err
	}
	if id == claims.SessionID || project == claims.ProjectID {
		return BrowserSession{}, nil, Fail("validation_failed", "Select a different project and a new session identity.", 400)
	}
	var target *browserProjectGrant
	err = s.Read(r.Context(), source, func(ctx context.Context, tx *sql.Tx) error {
		grants, err := s.browserCurrentGrants(ctx, tx, source, claims)
		for i := range grants {
			if grants[i].id == project {
				target = &grants[i]
				break
			}
		}
		return err
	})
	if err != nil {
		return BrowserSession{}, nil, err
	}
	if target == nil {
		return BrowserSession{}, nil, Fail("forbidden", "The browser session does not permit this project selection.", 403)
	}
	out, cookie, err := s.mintBrowserProjectSession(r, source, claims, *target, id)
	if err != nil {
		return BrowserSession{}, nil, err
	}
	// Admission must be able to retain both cookies without exceeding the cap.
	if _, err := s.PruneBrowserSwitchSessions(r, cookie); err != nil {
		return BrowserSession{}, nil, err
	}
	return out, cookie, nil
}

// mintBrowserProjectSession issues a fresh tab cookie for one frozen grant of a
// verified source. Expiry and the original ceilings are copied, never extended.
func (s *Store) mintBrowserProjectSession(r *http.Request, source Scope, claims browserSessionClaims, target browserProjectGrant, id string) (BrowserSession, *http.Cookie, error) {
	cookie := browserSessionCookie(r, id)
	for _, existing := range r.Cookies() {
		if existing.Name == cookie.Name {
			return BrowserSession{}, nil, Fail("conflict", "Select a fresh browser session identity.", 409)
		}
	}
	var out BrowserSession
	err := s.Read(r.Context(), source, func(ctx context.Context, tx *sql.Tx) error {
		scope := browserTargetScope(source, claims, target)
		if err := s.authorize(ctx, tx, scope, "read"); err != nil {
			return err
		}
		var err error
		out.AllowWrites, out.CanEditPresentation, err = s.browserCapabilities(ctx, tx, scope, target.writes, target.presentation)
		if err == nil {
			out.Projects, err = s.browserSelectableProjects(ctx, tx, source, claims)
		}
		return err
	})
	if err != nil {
		return BrowserSession{}, nil, err
	}
	claims.ProjectGrants = withBrowserProjectGrant(claims.ProjectGrants, target)
	claims.SessionID, claims.ProjectID = id, target.id
	claims.AllowWrites, claims.CanEditPresentation = target.writes, target.presentation
	cookie.Value, err = s.browserSessionCodec().Encode(cookie.Name, claims)
	if err != nil {
		return BrowserSession{}, nil, Fail("internal_error", "The browser session could not be created.", 500)
	}
	cookie.Expires = time.Unix(claims.ExpiresAt, 0).UTC()
	cookie.MaxAge = browserSwitchMaxAge(time.Until(cookie.Expires))
	if cookie.MaxAge < 1 {
		return BrowserSession{}, nil, Fail("unauthorized", "The browser session has expired; connect again.", 401)
	}
	out.SessionID, out.InstanceID, out.ProjectID = id, claims.InstanceID, target.id
	out.ExpiresAt = cookie.Expires.Format(time.RFC3339)
	return out, cookie, nil
}

// Round the cookie transport age up to seconds without extending the signed
// expiry, which is still enforced by every browser-session authorization.
func browserSwitchMaxAge(remaining time.Duration) int {
	if remaining <= 0 {
		return 0
	}
	return int((remaining-1)/time.Second) + 1
}

// PruneBrowserSwitchSessions uses the ordinary count/byte caps but reserves both
// the new cookie and the selected source until the client confirms adoption.
func (s *Store) PruneBrowserSwitchSessions(r *http.Request, current *http.Cookie) ([]*http.Cookie, error) {
	if current == nil {
		return nil, Fail("validation_failed", "A target browser session cookie is required.", 400)
	}
	sourceName := browserSessionCookie(r, r.Header.Get("X-FC-Browser-Session")).Name
	type retained struct {
		cookie  *http.Cookie
		expires int64
	}
	var candidates []retained
	var expired []*http.Cookie
	expireCookie := func(name string) {
		cookie := browserSessionCookie(r, "")
		cookie.Name, cookie.MaxAge, cookie.Expires = name, -1, time.Unix(1, 0).UTC()
		expired = append(expired, cookie)
	}
	count, bytes := 1, len(current.Name)+len(current.Value)+1
	seen := map[string]bool{current.Name: true}
	now := time.Now()
	codec := s.browserSessionCodec()
	for _, cookie := range r.Cookies() {
		if seen[cookie.Name] {
			continue
		}
		seen[cookie.Name] = true
		if cookie.Name == sourceName {
			count++
			bytes += len(cookie.Name) + len(cookie.Value) + 3
			continue
		}
		prefix := "fc-local-browser-"
		if !BrowserSessionLocalHTTP(r) && strings.HasPrefix(cookie.Name, "__Host-fc-browser-") {
			prefix = "__Host-fc-browser-"
		}
		id := strings.TrimPrefix(cookie.Name, prefix)
		var claims browserSessionClaims
		if !strings.HasPrefix(cookie.Name, prefix) || !browserSessionID.MatchString(id) ||
			codec.Decode(cookie.Name, cookie.Value, &claims) != nil || claims.SessionID != id || claims.InstanceID != s.instanceID ||
			!browserSessionIdentity.MatchString(claims.ProjectID) || !browserCredentialHash.MatchString(claims.CredentialHash) {
			continue
		}
		// An authenticated cookie may remain in the browser briefly beyond its
		// signed expiry. Remove it instead of silently leaving it in the jar.
		if claims.ExpiresAt <= now.Unix() {
			expireCookie(cookie.Name)
			continue
		}
		if browserSessionExpiryValid(claims.ExpiresAt, now) {
			candidates = append(candidates, retained{cookie, claims.ExpiresAt})
		}
	}
	if bytes > browserSessionCookieBudget || count != 2 {
		return nil, Fail("conflict", "The browser session cookie budget cannot preserve this switch; connect again.", 409)
	}
	slices.SortFunc(candidates, func(a, b retained) int {
		if a.expires > b.expires {
			return -1
		}
		if a.expires < b.expires {
			return 1
		}
		return strings.Compare(a.cookie.Name, b.cookie.Name)
	})
	for _, candidate := range candidates {
		size := len(candidate.cookie.Name) + len(candidate.cookie.Value) + 3
		if count < browserSessionCookieLimit && bytes+size <= browserSessionCookieBudget {
			count++
			bytes += size
			continue
		}
		expireCookie(candidate.cookie.Name)
	}
	return expired, nil
}
