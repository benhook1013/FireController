package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const browserProjectLimit = 8
const browserProjectDiscoveryBudget = browserProjectLimit * 32
const browserProjectDisplayNameBudget = 4096

type BrowserSessionProject struct {
	ID     string `json:"id"`
	Handle string `json:"handle"`
	Name   string `json:"name"`
}

// Only identities and role ceilings belong in the encrypted cookie. Names and
// handles are looked up under current authorization, never retained as grants.
// The compact signed field is a comma-separated list of opaque-id:role entries;
// role 0 is read, 1 adds write, and 3 adds presentation management. v2 grants
// percent-free base64url identities allow retained IDs containing separators.
type browserProjectGrant struct {
	id           string
	writes       bool
	presentation bool
}

func browserProjectGrants(claims browserSessionClaims) ([]browserProjectGrant, bool) {
	if claims.ProjectGrants == "" {
		return nil, true
	}
	encoded, v2 := strings.CutPrefix(claims.ProjectGrants, "v2;")
	parts := strings.Split(encoded, ",")
	if len(parts) > browserProjectLimit {
		return nil, false
	}
	grants := make([]browserProjectGrant, 0, len(parts))
	seen, current := map[string]bool{}, false
	for _, part := range parts {
		id, role, ok := strings.Cut(part, ":")
		if v2 {
			decoded, err := base64.RawURLEncoding.Strict().DecodeString(id)
			if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != id {
				return nil, false
			}
			id = string(decoded)
		}
		if !ok || !ValidRetainedProjectID(id) || seen[id] || role != "0" && role != "1" && role != "3" {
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

func (s *Store) captureBrowserProjectGrants(ctx context.Context, tx *sql.Tx, scope Scope, allowWrites bool) ([]browserProjectGrant, error) {
	// The selected source is already authorized in this snapshot. Bound
	// optional discovery at the indexed raw project/grant range, before
	// filtering out disallowed or unrepresentable retained identities.
	credential, err := currentCredential(ctx, tx, scope.tokenHash)
	if err != nil {
		return nil, err
	}
	if credential.connector {
		return nil, invalidBearer()
	}
	// Bound the value before materializing it. Use the raw indexed key for the
	// LIMIT so oversized IDs still consume a discovery slot. UTF-16 can use
	// two storage bytes per ASCII byte; check the exact UTF-8 bound in Go.
	raw := `SELECT CASE WHEN octet_length(p.id) BETWEEN 1 AND 256 THEN p.id END AS id,1 AS can_read
		FROM projects p WHERE p.id<>? ORDER BY p.id LIMIT ?`
	args := []any{scope.ProjectID, browserProjectDiscoveryBudget}
	if !credential.admin {
		raw = `SELECT CASE WHEN octet_length(g.project_id) BETWEEN 1 AND 256 THEN g.project_id END AS id,g.can_read FROM grants g
			WHERE g.credential_id=? AND g.project_id<>? ORDER BY g.project_id LIMIT ?`
		args = []any{credential.id, scope.ProjectID, browserProjectDiscoveryBudget}
	}
	rows, err := tx.QueryContext(ctx, `WITH bounded AS MATERIALIZED (`+raw+`)
		SELECT p.id FROM bounded b CROSS JOIN projects p ON p.id=b.id WHERE b.can_read=1 ORDER BY b.id`, args...)
	if err != nil {
		return nil, err
	}
	ids := []string{scope.ProjectID}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !id.Valid || !ValidRetainedProjectID(id.String) {
			continue
		}
		ids = append(ids, id.String)
		if len(ids) == browserProjectLimit {
			break
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(ids) < 2 {
		return nil, nil
	}
	grants := make([]browserProjectGrant, 0, len(ids))
	for _, id := range ids {
		projectScope := scope
		projectScope.ProjectID, projectScope.WorkerID = id, ""
		if err := s.authorize(ctx, tx, projectScope, "read"); err != nil {
			return nil, err
		}
		writes, presentation, err := s.browserCapabilities(ctx, tx, projectScope, allowWrites, true)
		if err != nil {
			return nil, err
		}
		grants = append(grants, browserProjectGrant{id: id, writes: writes, presentation: presentation})
	}
	return grants, nil
}

func encodeBrowserProjectGrants(grants []browserProjectGrant) string {
	v2 := slices.ContainsFunc(grants, func(grant browserProjectGrant) bool {
		id := grant.id
		wire, _ := json.Marshal(id)
		return len(wire) != len(id)+2 || strings.ContainsAny(id, ",:") || strings.HasPrefix(id, "v2;")
	})
	entries := make([]string, 0, len(grants))
	for _, grant := range grants {
		id, role := grant.id, "0"
		if grant.writes {
			role = "1"
		}
		if grant.presentation {
			role = "3"
		}
		if v2 {
			id = base64.RawURLEncoding.EncodeToString([]byte(id))
		}
		entries = append(entries, id+":"+role)
	}
	encoded := strings.Join(entries, ",")
	if v2 {
		encoded = "v2;" + encoded
	}
	return encoded
}

// Each selected project can become a source after switching. Bound the worst
// pair, not just the initial cookie, before advertising any targets. The
// session IDs and cookie names at a given origin have fixed lengths; encoding
// actual claims accounts for JSON escaping and the secure-cookie envelope.
func (s *Store) fitBrowserProjectGrants(cookieName string, claims browserSessionClaims, grants []browserProjectGrant) string {
	if len(grants) < 2 {
		return ""
	}
	selected := append([]browserProjectGrant(nil), grants[0])
	codec := s.browserSessionCodec()
	encoded := ""
	for _, target := range grants[1:] {
		candidate := append(selected, target)
		trial := claims
		// Login resamples its signed expiry after the authorization read.
		// Size the largest possible positive Unix-second representation.
		trial.ExpiresAt = math.MaxInt64
		trial.ProjectGrants = encodeBrowserProjectGrants(candidate)
		var largest, second int
		fits := true
		for _, grant := range candidate {
			trial.ProjectID = grant.id
			trial.AllowWrites, trial.CanEditPresentation = grant.writes, grant.presentation
			value, err := codec.Encode(cookieName, trial)
			if err != nil {
				fits = false
				break
			}
			size := len(cookieName) + 1 + len(value)
			if size >= largest {
				largest, second = size, largest
			} else if size > second {
				second = size
			}
		}
		if fits && largest+second+2 <= browserSessionCookieBudget {
			selected = candidate
			encoded = trial.ProjectGrants
		}
	}
	return encoded
}

// This explicit path is used only with verified encrypted grants. It creates a
// fresh project-bound read scope, not a reusable cross-project native scope, and
// intentionally never copies the source project's worker or management ceiling.
func browserTargetScope(source Scope, claims browserSessionClaims, grant browserProjectGrant) Scope {
	return Scope{PrincipalID: source.PrincipalID, ProjectID: grant.id, tokenHash: claims.CredentialHash,
		instanceID: claims.InstanceID, readOnly: true, expiresAt: time.Unix(claims.ExpiresAt, 0),
		sessionProject: grant.id, sessionManage: grant.presentation}
}

// browserLoginProjects projects the captured grants inside the bearer
// authorization snapshot. Login has no existing cookie or signed expiry.
func (s *Store) browserLoginProjects(ctx context.Context, tx *sql.Tx, bearer Scope, claims browserSessionClaims) (*[]BrowserSessionProject, error) {
	return s.listBrowserSelectableProjects(ctx, tx, claims, func(grant browserProjectGrant) Scope {
		return Scope{PrincipalID: bearer.PrincipalID, ProjectID: grant.id, tokenHash: bearer.tokenHash, instanceID: bearer.instanceID}
	})
}

func (s *Store) browserSelectableProjects(ctx context.Context, tx *sql.Tx, source Scope, claims browserSessionClaims) (*[]BrowserSessionProject, error) {
	return s.listBrowserSelectableProjects(ctx, tx, claims, func(grant browserProjectGrant) Scope {
		return browserTargetScope(source, claims, grant)
	})
}

func (s *Store) listBrowserSelectableProjects(ctx context.Context, tx *sql.Tx, claims browserSessionClaims, readScope func(browserProjectGrant) Scope) (*[]BrowserSessionProject, error) {
	if claims.ProjectGrants == "" {
		return nil, nil
	}
	grants, valid := browserProjectGrants(claims)
	if !valid {
		return nil, Fail("unauthorized", "A valid browser session is required; connect again.", 401)
	}
	projects := make([]BrowserSessionProject, 0, len(grants))
	for _, grant := range grants {
		if err := s.authorize(ctx, tx, readScope(grant), "read"); err != nil {
			var e *Error
			if errors.As(err, &e) && (e.Code == "forbidden" || e.Code == "not_found") {
				continue
			}
			return nil, err
		}
		project := BrowserSessionProject{ID: grant.id}
		// Bound the database value before handing it to Go. SQLite can use
		// two storage bytes per UTF-8 byte, so apply the exact UTF-8 ceiling
		// only after decoding. An unusable label does not affect selection.
		var name sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(h.handle,p.id),
			CASE WHEN octet_length(p.name) BETWEEN 1 AND ? THEN p.name END
			FROM projects p LEFT JOIN project_handles h ON h.project_id=p.id WHERE p.id=?`,
			2*browserProjectDisplayNameBudget, grant.id).Scan(&project.Handle, &name); err != nil {
			return nil, err
		}
		project.Name = project.Handle
		if name.Valid && len(name.String) > 0 && len(name.String) <= browserProjectDisplayNameBudget && utf8.ValidString(name.String) {
			project.Name = name.String
		}
		projects = append(projects, project)
	}
	return &projects, nil
}

// SwitchBrowserSession mints a new independently project-bound cookie from one
// of the original frozen grants. It does not renew expiry or revoke the source;
// a lost response must leave that source available for client recovery.
func (s *Store) SwitchBrowserSession(r *http.Request, project, id string) (BrowserSession, *http.Cookie, []*http.Cookie, error) {
	return s.switchBrowserSessionWithEncoder(r, project, id, s.browserSessionCodec().Encode)
}

func (s *Store) switchBrowserSessionWithEncoder(r *http.Request, project, id string, encode func(string, any) (string, error)) (BrowserSession, *http.Cookie, []*http.Cookie, error) {
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-FC-Browser-Session")) != 1 {
		return BrowserSession{}, nil, nil, Fail("unauthorized", "Select one browser session authentication method.", 401)
	}
	if err := BrowserSessionOrigin(r, true); err != nil {
		return BrowserSession{}, nil, nil, err
	}
	if !browserSessionID.MatchString(id) || !ValidRetainedProjectID(project) {
		return BrowserSession{}, nil, nil, Fail("validation_failed", "Provide an exact project identity and a new 32-character lowercase hexadecimal session identity.", 400)
	}
	readRequest := r.Clone(r.Context())
	readRequest.Method = http.MethodGet
	source, claims, err := s.browserScope(readRequest)
	if err != nil {
		return BrowserSession{}, nil, nil, err
	}
	if id == claims.SessionID || project == claims.ProjectID {
		return BrowserSession{}, nil, nil, Fail("validation_failed", "Select a different project and a new session identity.", 400)
	}
	cookie := browserSessionCookie(r, id)
	for _, existing := range r.Cookies() {
		if existing.Name == cookie.Name {
			return BrowserSession{}, nil, nil, Fail("conflict", "Select a fresh browser session identity.", 409)
		}
	}
	grants, _ := browserProjectGrants(claims)
	var target *browserProjectGrant
	for i := range grants {
		if grants[i].id == project {
			target = &grants[i]
			break
		}
	}
	if target == nil {
		return BrowserSession{}, nil, nil, Fail("forbidden", "The browser session does not permit this project selection.", 403)
	}
	var out BrowserSession
	err = s.Read(r.Context(), source, func(ctx context.Context, tx *sql.Tx) error {
		scope := browserTargetScope(source, claims, *target)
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
		return BrowserSession{}, nil, nil, err
	}
	claims.SessionID, claims.ProjectID = id, project
	claims.AllowWrites, claims.CanEditPresentation = target.writes, target.presentation
	cookie.Value, err = encodeBrowserSessionThroughExpiry(cookie.Name, claims, encode)
	if err != nil {
		return BrowserSession{}, nil, nil, Fail("internal_error", "The browser session could not be switched.", 500)
	}
	cookie.Expires = time.Unix(claims.ExpiresAt, 0).UTC()
	// Admission must be able to retain both cookies without exceeding the cap.
	expired, err := s.pruneBrowserSwitchSessions(r, cookie, time.Now)
	if err != nil {
		return BrowserSession{}, nil, nil, err
	}
	out.SessionID, out.InstanceID, out.ProjectID = id, claims.InstanceID, project
	out.ExpiresAt = cookie.Expires.Format(time.RFC3339)
	return out, cookie, expired, nil
}

// Round the cookie transport age up to seconds without extending the signed
// expiry, which is still enforced by every browser-session authorization.
func browserSwitchMaxAge(remaining time.Duration) int {
	if remaining <= 0 {
		return 0
	}
	return int((remaining-1)/time.Second) + 1
}

// pruneBrowserSwitchSessions reserves both the new cookie and the selected
// source until the client confirms adoption.
func (s *Store) pruneBrowserSwitchSessions(r *http.Request, current *http.Cookie, sampleTime func() time.Time) ([]*http.Cookie, error) {
	if current == nil {
		return nil, Fail("validation_failed", "A target browser session cookie is required.", 400)
	}
	sourceName := browserSessionCookie(r, r.Header.Get("X-FC-Browser-Session")).Name
	type retained struct {
		cookie  *http.Cookie
		expires int64
		issued  int64
	}
	var candidates []retained
	var expired []*http.Cookie
	expireCookie := func(name string) {
		cookie := browserSessionCookie(r, "")
		cookie.Name, cookie.MaxAge, cookie.Expires = name, -1, time.Unix(1, 0).UTC()
		expired = append(expired, cookie)
	}
	count, bytes := 1, len(current.Name)+len(current.Value)+1
	sourceSeen := false
	verified := make(map[string]string)
	// Verify the envelope without sampling its age here. Its authenticated
	// timestamp and signed expiry are both checked against the final sample.
	codec := s.browserSessionCodec().MaxAge(0)
	for _, cookie := range r.Cookies() {
		if cookie.Name == current.Name {
			continue
		}
		if cookie.Name == sourceName {
			if sourceSeen {
				continue
			}
			sourceSeen = true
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
		if !strings.HasPrefix(cookie.Name, prefix) || !browserSessionID.MatchString(id) {
			continue
		}
		if err := codec.Decode(cookie.Name, cookie.Value, &claims); err != nil {
			continue
		}
		issued, err := browserSessionEnvelopeTimestamp(cookie.Value)
		if err != nil {
			continue
		}
		if claims.SessionID != id || claims.InstanceID != s.instanceID ||
			!ValidRetainedProjectID(claims.ProjectID) || !browserCredentialHash.MatchString(claims.CredentialHash) {
			continue
		}
		// An unverified value cannot hide a verified sibling. Distinct
		// verified values sharing a name cannot be pruned independently.
		if value, exists := verified[cookie.Name]; exists {
			if value != cookie.Value {
				return nil, Fail("conflict", "The browser session cookies are ambiguous; connect again.", 409)
			}
			continue
		}
		verified[cookie.Name] = cookie.Value
		candidates = append(candidates, retained{cookie: cookie, expires: claims.ExpiresAt, issued: issued})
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
	// Use the same post-decode, post-sort clock sample for the target and
	// the siblings we keep. Per-cookie samples can disagree after a wall-clock
	// correction and retain cookies outside the target's accounting snapshot.
	finalSample := sampleTime()
	age := browserSwitchMaxAge(current.Expires.Sub(finalSample))
	if !browserSessionExpiryValid(current.Expires.Unix(), finalSample) || age < 1 {
		return nil, Fail("unauthorized", "The browser session has expired; connect again.", 401)
	}
	for _, candidate := range candidates {
		// Match the codec's inclusive age boundary in Unix seconds.
		if candidate.issued < finalSample.Unix()-int64(browserSessionEnvelopeAge) || !browserSessionExpiryValid(candidate.expires, finalSample) {
			expireCookie(candidate.cookie.Name)
			continue
		}
		size := len(candidate.cookie.Name) + len(candidate.cookie.Value) + 3
		if count < browserSessionCookieLimit && bytes+size <= browserSessionCookieBudget {
			count++
			bytes += size
			continue
		}
		expireCookie(candidate.cookie.Name)
	}
	current.MaxAge = age
	return expired, nil
}
