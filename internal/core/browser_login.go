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

// A browser sign-in is shared by every tab of one browser: cookies are already
// browser-wide, and only the X-FC-Browser-Session selector is per tab. A tab
// without its own selector can therefore adopt the freshest verified session
// cookie this request carries. Adoption copies that session's frozen grants
// and expiry into a new tab selector; it never extends or widens access.

type browserCookieCandidate struct {
	id     string
	claims browserSessionClaims
}

// browserCookieCandidates decodes this instance's unexpired session cookies,
// freshest first. Cookies of other instances on the same host are ignored.
func (s *Store) browserCookieCandidates(r *http.Request) []browserCookieCandidate {
	prefix := "__Host-fc-browser-"
	if BrowserSessionLocalHTTP(r) {
		prefix = "fc-local-browser-"
	}
	codec := s.browserSessionCodec()
	now := time.Now()
	seen := map[string]bool{}
	var out []browserCookieCandidate
	for _, cookie := range r.Cookies() {
		if seen[cookie.Name] || !strings.HasPrefix(cookie.Name, prefix) || len(cookie.Value) > 4096 {
			continue
		}
		seen[cookie.Name] = true
		id := strings.TrimPrefix(cookie.Name, prefix)
		var claims browserSessionClaims
		if !browserSessionID.MatchString(id) || codec.Decode(cookie.Name, cookie.Value, &claims) != nil || claims.SessionID != id || claims.InstanceID != s.instanceID || !browserSessionExpiryValid(claims.ExpiresAt, now) {
			continue
		}
		out = append(out, browserCookieCandidate{id, claims})
		if len(out) == browserSessionCookieLimit*2 {
			break
		}
	}
	slices.SortFunc(out, func(a, b browserCookieCandidate) int {
		if a.claims.ExpiresAt != b.claims.ExpiresAt {
			if a.claims.ExpiresAt > b.claims.ExpiresAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	return out
}

// BrowserLogin is the verified browser-wide sign-in carried by this request's
// cookies: the freshest session whose credential and project are still current.
type BrowserLogin struct {
	scope  Scope
	claims browserSessionClaims
}

// PrincipalID identifies the signed-in credential's principal.
func (l BrowserLogin) PrincipalID() string { return l.scope.PrincipalID }

func (s *Store) browserLogin(r *http.Request) (BrowserLogin, error) {
	for _, candidate := range s.browserCookieCandidates(r) {
		probe := r.Clone(r.Context())
		probe.Method = http.MethodGet
		probe.Header = http.Header{"Cookie": r.Header.Values("Cookie")}
		probe.Header.Set("X-FC-Browser-Session", candidate.id)
		probe.Header.Set("X-FC-Instance", s.instanceID)
		probe.SetPathValue("project_id", candidate.claims.ProjectID)
		scope, claims, err := s.browserScope(probe)
		if err == nil {
			return BrowserLogin{scope, claims}, nil
		}
		var failure *Error
		if !errors.As(err, &failure) || failure.Status >= 500 {
			return BrowserLogin{}, err
		}
	}
	return BrowserLogin{}, Fail("unauthorized", "Sign in to FireController in this browser first.", 401)
}

// CurrentBrowserLogin verifies the browser-wide sign-in without a tab selector.
// It refuses bearer and selector authentication so neither can be confused
// with cookie authority.
func (s *Store) CurrentBrowserLogin(r *http.Request) (BrowserLogin, error) {
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("X-FC-Browser-Session")) != 0 {
		return BrowserLogin{}, Fail("unauthorized", "Use only the browser sign-in for this request.", 401)
	}
	return s.browserLogin(r)
}

// grants lists the login's current project grants (see browserCurrentGrants),
// or its one project for a session created without project switching.
func (s *Store) loginGrants(ctx context.Context, tx *sql.Tx, l BrowserLogin) ([]browserProjectGrant, error) {
	if l.claims.ProjectGrants == "" {
		return []browserProjectGrant{{id: l.claims.ProjectID, writes: l.claims.AllowWrites, presentation: l.claims.CanEditPresentation}}, nil
	}
	return s.browserCurrentGrants(ctx, tx, l.scope, l.claims)
}

// AdoptBrowserSession gives a tab without a selector its own session from the
// browser-wide sign-in. An empty project reference selects the login's project.
func (s *Store) AdoptBrowserSession(r *http.Request, projectReference, id string) (BrowserSession, *http.Cookie, error) {
	if err := BrowserSessionOrigin(r, true); err != nil {
		return BrowserSession{}, nil, err
	}
	if !browserSessionID.MatchString(id) {
		return BrowserSession{}, nil, Fail("validation_failed", "Provide a new 32-character lowercase hexadecimal session identity.", 400)
	}
	login, err := s.CurrentBrowserLogin(r)
	if err != nil {
		return BrowserSession{}, nil, err
	}
	project := login.claims.ProjectID
	if projectReference != "" {
		if project, err = s.ResolveProjectID(r.Context(), projectReference); err != nil {
			var failure *Error
			if errors.As(err, &failure) && failure.Status < 500 {
				return BrowserSession{}, nil, Fail("forbidden", "The browser sign-in does not include this project.", 403)
			}
			return BrowserSession{}, nil, err
		}
	}
	var target *browserProjectGrant
	err = s.Read(r.Context(), login.scope, func(ctx context.Context, tx *sql.Tx) error {
		grants, err := s.loginGrants(ctx, tx, login)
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
		return BrowserSession{}, nil, Fail("forbidden", "The browser sign-in does not include this project.", 403)
	}
	return s.mintBrowserProjectSession(r, login.scope, login.claims, *target, id)
}

// ExpireBrowserSessions signs this browser out everywhere: it expires every
// decodable session cookie of this instance, including expired ones.
func (s *Store) ExpireBrowserSessions(r *http.Request) []*http.Cookie {
	prefix := "__Host-fc-browser-"
	if BrowserSessionLocalHTTP(r) {
		prefix = "fc-local-browser-"
	}
	codec := s.browserSessionCodec()
	seen := map[string]bool{}
	var out []*http.Cookie
	for _, cookie := range r.Cookies() {
		if seen[cookie.Name] || !strings.HasPrefix(cookie.Name, prefix) || len(cookie.Value) > 4096 {
			continue
		}
		seen[cookie.Name] = true
		id := strings.TrimPrefix(cookie.Name, prefix)
		var claims browserSessionClaims
		// Signature validity, not expiry, proves ownership by this instance.
		if !browserSessionID.MatchString(id) || codec.MaxAge(0).Decode(cookie.Name, cookie.Value, &claims) != nil || claims.InstanceID != s.instanceID {
			continue
		}
		expired := browserSessionCookie(r, id)
		expired.MaxAge, expired.Expires = -1, time.Unix(1, 0).UTC()
		out = append(out, expired)
	}
	return out
}
