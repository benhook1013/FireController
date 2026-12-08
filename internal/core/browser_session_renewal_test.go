package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func renewalCoreRequest(s *Store, id string, cookie *http.Cookie) *http.Request {
	return renewalProjectRequest(s, "project", id, cookie)
}

func renewalProjectRequest(s *Store, project, id string, cookie *http.Cookie) *http.Request {
	r := browserCoreRequest(s, id, cookie)
	r.Method = http.MethodPost
	r.SetPathValue("project_id", project)
	r.URL.Path = "/api/v1/projects/" + project + "/browser-session/renew"
	r.Header.Set("Origin", "http://localhost")
	return r
}
func renewalClaims(t *testing.T, s *Store, cookie *http.Cookie) browserSessionClaims {
	t.Helper()
	var claims browserSessionClaims
	if err := s.browserSessionCodec().Decode(cookie.Name, cookie.Value, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}
func renewalCookie(t *testing.T, s *Store, cookie *http.Cookie, claims browserSessionClaims) *http.Cookie {
	t.Helper()
	out := *cookie
	var err error
	out.Value, err = s.browserSessionCodec().Encode(out.Name, claims)
	if err != nil {
		t.Fatal(err)
	}
	return &out
}
func TestBrowserSessionRenewalOriginalCapabilityCeilingAndCurrentGrants(t *testing.T) {
	for _, kind := range []string{"readonly-promoted", "writer-promoted", "admin-demoted"} {
		t.Run(kind, func(t *testing.T) {
			s, _, _ := streamFixture(t)
			if kind == "readonly-promoted" {
				if _, err := s.DB().Exec(`UPDATE grants SET can_write=0 WHERE credential_id='credential'`); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "admin-demoted" {
				if _, err := s.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE id='credential'`); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest("POST", "http://localhost/api/v1/projects/project/browser-session", nil)
			r.SetPathValue("project_id", "project")
			r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
			r.Header.Set("X-FC-Instance", s.InstanceID())
			id := strings.Repeat("a", 32)
			_, cookie, err := s.CreateBrowserSessionWithOptions(r, id, kind != "readonly-promoted", false)
			if err != nil {
				t.Fatal(err)
			}
			original := renewalClaims(t, s, cookie)
			if original.AllowWrites != (kind != "readonly-promoted") || original.CanEditPresentation != (kind == "admin-demoted") {
				t.Fatal("initial capability pins do not match login authority")
			}
			original.ExpiresAt = time.Now().Add(time.Hour).Unix()
			cookie = renewalCookie(t, s, cookie, original)
			if kind == "admin-demoted" {
				_, err = s.DB().Exec(`UPDATE credentials SET is_admin=0 WHERE id='credential';UPDATE grants SET can_write=0 WHERE credential_id='credential'`)
			} else {
				_, err = s.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE id='credential';UPDATE grants SET can_write=1 WHERE credential_id='credential'`)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := time.Now().UTC().Truncate(time.Second)
			response, next, err := s.RenewBrowserSession(renewalCoreRequest(s, id, cookie))
			if err != nil {
				t.Fatal(err)
			}
			claims := renewalClaims(t, s, next)
			if response.SessionID != id || response.ProjectID != "project" || response.InstanceID != s.InstanceID() || claims.ExpiresAt < before.Add(24*time.Hour).Unix() || claims.ExpiresAt > time.Now().Add(24*time.Hour).Unix() {
				t.Fatal("renewal identity/lifetime", response)
			}
			minimumAge := browserSwitchMaxAge(time.Until(time.Unix(claims.ExpiresAt, 0)))
			if next.MaxAge < minimumAge || next.MaxAge > 86400 || next.Name != cookie.Name || next.Secure != cookie.Secure || !next.HttpOnly || next.SameSite != http.SameSiteStrictMode || next.Domain != "" || next.Path != "/" {
				t.Fatal("renewal weakened selected cookie")
			}
			claims.ExpiresAt = original.ExpiresAt
			if claims != original {
				t.Fatal("renewal changed original encrypted authority")
			}
			expectedWrite := kind == "writer-promoted"
			if response.AllowWrites != expectedWrite || response.CanEditPresentation {
				t.Fatal("renewal promoted or ignored current grants", response)
			}
			current, err := s.CurrentBrowserSession(browserCoreRequest(s, id, next))
			if err != nil || current != response {
				t.Fatal("renewed cookie cannot resume", current, err)
			}
			if kind != "admin-demoted" {
				fresh, _, err := s.CreateBrowserSessionWithOptions(r, strings.Repeat("b", 32), true, false)
				if err != nil || !fresh.AllowWrites || !fresh.CanEditPresentation {
					t.Fatal("new login did not receive promoted credential authority", fresh, err)
				}
				unchanged, err := s.CurrentBrowserSession(browserCoreRequest(s, id, next))
				if err != nil || unchanged != response {
					t.Fatal("new login promoted the existing session", unchanged, err)
				}
			}
			if kind == "admin-demoted" {
				if _, err = s.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE id='credential';UPDATE grants SET can_write=1 WHERE credential_id='credential'`); err != nil {
					t.Fatal(err)
				}
				current, err = s.CurrentBrowserSession(browserCoreRequest(s, id, next))
				if err != nil || !current.AllowWrites || !current.CanEditPresentation {
					t.Fatal("original pins were replaced with transient effective grants", err)
				}
			}
		})
	}
}
func TestBrowserSessionRenewalDeniesExpiredRevokedAndForeign(t *testing.T) {
	for _, kind := range []string{"expired", "expiry-boundary", "revoked", "read-revoked", "foreign-project", "unknown-project", "foreign-instance", "tampered", "bearer", "missing-origin"} {
		t.Run(kind, func(t *testing.T) {
			s, _, _ := streamFixture(t)
			id, cookie := browserCoreSession(t, s)
			r := renewalCoreRequest(s, id, cookie)
			code := "unauthorized"
			switch kind {
			case "expired", "expiry-boundary":
				claims := renewalClaims(t, s, cookie)
				claims.ExpiresAt = time.Now().Unix()
				if kind == "expired" {
					claims.ExpiresAt--
				}
				r = renewalCoreRequest(s, id, renewalCookie(t, s, cookie, claims))
			case "revoked":
				if _, err := s.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='credential'`); err != nil {
					t.Fatal(err)
				}
			case "read-revoked":
				if _, err := s.DB().Exec(`UPDATE grants SET can_read=0 WHERE credential_id='credential'`); err != nil {
					t.Fatal(err)
				}
				code = "forbidden"
			case "foreign-project":
				if _, err := s.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('other','Other',2,'synthetic/other')`); err != nil {
					t.Fatal(err)
				}
				r = renewalProjectRequest(s, "other", id, cookie)
				code = "forbidden"
			case "unknown-project":
				r = renewalProjectRequest(s, "missing-project", id, cookie)
				code = "forbidden"
			case "foreign-instance":
				r.Header.Set("X-FC-Instance", "instance_other")
				code = "instance_mismatch"
			case "tampered":
				r.Header.Set("Cookie", cookie.Name+"=tampered")
			case "bearer":
				r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
			case "missing-origin":
				r.Header.Del("Origin")
				code = "forbidden"
			}
			_, next, err := s.RenewBrowserSession(r)
			browserCoreCode(t, err, code)
			if next != nil {
				t.Fatal("failed renewal issued cookie")
			}
		})
	}
}
func TestBrowserSessionRenewalClockBoundaries(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		expiry int64
		valid  bool
	}{{now.Unix() - 1, false}, {now.Unix(), false}, {now.Unix() + 1, true}, {now.Add(browserSessionLifetime + 5*time.Second).Unix(), true}, {now.Add(browserSessionLifetime + 6*time.Second).Unix(), false}} {
		if got := browserSessionExpiryValid(test.expiry, now); got != test.valid {
			t.Fatal("fixed clock expiry boundary", test, got)
		}
	}
}

func TestBrowserLoginFinalizesExpiryAfterCurrentAuthorization(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	r := httptest.NewRequest("POST", "http://localhost/api/v1/projects/project/browser-session", nil)
	r.SetPathValue("project_id", "project")
	r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	r.Header.Set("X-FC-Instance", s.InstanceID())
	fixed := time.Now().UTC().Truncate(time.Second)
	s.readerPool.mu.Lock()
	s.readerPool.started = time.Time{}
	s.readerPool.mu.Unlock()
	calls := 0
	out, cookie, err := s.createBrowserSessionWithClock(r, id, true, true, func() time.Time {
		calls++
		s.readerPool.mu.Lock()
		admitted := !s.readerPool.started.IsZero()
		s.readerPool.mu.Unlock()
		if !admitted || s.db.Stats().InUse != 0 {
			t.Fatal("login sampled signed expiry before completing bearer authorization")
		}
		if calls == 2 {
			return fixed.Add(2 * time.Second)
		}
		return fixed
	})
	if err != nil || cookie == nil {
		t.Fatalf("login failed after the bearer authorization read: %v", err)
	}
	want := fixed.Add(browserSessionLifetime)
	browserSwitchProjects(t, out, "project", "manage", "read")
	if calls != 2 || out.ExpiresAt != want.Format(time.RFC3339) || !cookie.Expires.Equal(want) ||
		cookie.MaxAge != int(browserSessionLifetime/time.Second)-2 || renewalClaims(t, s, cookie).ExpiresAt != want.Unix() {
		t.Fatal("login and its signed cookie did not share the post-authorization expiry")
	}
	read := browserCoreRequest(s, id, cookie)
	read.URL.Path += "/browser-session"
	if _, err := s.CurrentBrowserSession(read); err != nil {
		t.Fatalf("new session was unusable after login: %v", err)
	}
}

func TestBrowserRenewalRefusesEnvelopeThatWouldExpireBeforePreservedExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := browserSwitchFixture(t)
		id := strings.Repeat("a", 32)
		_, original := browserSwitchLogin(t, s, "project", id, false)
		claims := renewalClaims(t, s, original)
		claims.ExpiresAt += 8
		// The trusted test encoder samples the earlier time. Three
		// seconds later the existing signed expiry is finally in range,
		// but this earlier envelope cannot cover its last three seconds.
		stale := renewalCookie(t, s, original, claims)
		time.Sleep(3 * time.Second)
		original = renewalCookie(t, s, original, claims)
		req := renewalCoreRequest(s, id, original)
		calls := 0
		_, rejected, err := s.renewBrowserSessionWithEncoder(req, time.Now, func(name string, value any) (string, error) {
			calls++
			if name != original.Name || value != claims {
				t.Fatalf("fixture must preserve the same signed claims")
			}
			return stale.Value, nil
		})
		browserCoreCode(t, err, "internal_error")
		if rejected != nil || calls != 1 {
			t.Fatal("renewal returned a replacement with inadequate envelope lifetime")
		}
		_, renewed, err := s.renewBrowserSession(req, time.Now)
		if err != nil || renewed == nil || renewed.Expires.Unix() != claims.ExpiresAt {
			t.Fatalf("fresh renewal did not preserve expiry: %v", err)
		}
		now := time.Now()
		time.Sleep(time.Unix(claims.ExpiresAt-1, 0).Sub(now))
		read := browserCoreRequest(s, id, renewed)
		read.URL.Path += "/browser-session"
		if _, err := s.CurrentBrowserSession(read); err != nil {
			t.Fatalf("replacement lost validity before preserved expiry: %v", err)
		}
	})
}

func TestBrowserRenewalChecksClockAfterCurrentAuthorization(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, cookie := browserSwitchLogin(t, s, "project", id, false)
	expiry := time.Unix(renewalClaims(t, s, cookie).ExpiresAt, 0)
	// Isolate the read-transaction admission sample from fixture setup.
	// The initial cookie lookup uses the pool directly, without this sample.
	s.readerPool.mu.Lock()
	s.readerPool.started = time.Time{}
	s.readerPool.mu.Unlock()
	calls := 0
	_, successor, err := s.renewBrowserSession(renewalCoreRequest(s, id, cookie), func() time.Time {
		calls++
		s.readerPool.mu.Lock()
		admitted := !s.readerPool.started.IsZero()
		s.readerPool.mu.Unlock()
		// A sample taken before authorization finishes must see an
		// unexpired cookie and must not satisfy this regression.
		if !admitted || s.db.Stats().InUse != 0 {
			return expiry.Add(-time.Second)
		}
		return expiry
	})
	browserCoreCode(t, err, "unauthorized")
	if calls != 1 || successor != nil {
		t.Fatalf("renewal did not refuse issuance at the final boundary: calls=%d successor=%v", calls, successor != nil)
	}
}

func TestBrowserRenewalPreservesValidExpiryAcrossClockRollback(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, cookie := browserSwitchLogin(t, s, "project", id, false)
	expiry := time.Unix(renewalClaims(t, s, cookie).ExpiresAt, 0).UTC()
	for _, offset := range []time.Duration{-3*time.Second + 250*time.Millisecond, 3*time.Second + 250*time.Millisecond} {
		now := expiry.Add(-browserSessionLifetime + offset)
		want := now.Truncate(time.Second).Add(browserSessionLifetime)
		if want.Before(expiry) {
			want = expiry
		}
		out, renewed, err := s.renewBrowserSession(renewalCoreRequest(s, id, cookie), func() time.Time { return now })
		if err != nil || renewed == nil {
			t.Fatalf("renew with offset %v: %v", offset, err)
		}
		if !renewed.Expires.Equal(want) || renewed.MaxAge != int(want.Unix()-now.Unix()) || out.ExpiresAt != want.Format(time.RFC3339) || renewalClaims(t, s, renewed).ExpiresAt != want.Unix() {
			t.Fatalf("renewal did not preserve/increase expiry for offset %v", offset)
		}
	}
}

func TestBrowserRenewedSessionHonorsPreservedExpiryPastNominalEnvelopeAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := browserSwitchFixture(t)
		id := strings.Repeat("a", 32)
		_, original := browserSwitchLogin(t, s, "project", id, false)
		claims := renewalClaims(t, s, original)
		// Simulate the already signed expiry appearing four seconds later
		// relative to the wall clock used to encode the replacement.
		claims.ExpiresAt += 4
		original = renewalCookie(t, s, original, claims)
		_, renewed, err := s.renewBrowserSession(renewalCoreRequest(s, id, original), time.Now)
		if err != nil || renewed == nil {
			t.Fatalf("renewal across tolerated clock rollback: %v", err)
		}
		time.Sleep(browserSessionLifetime + time.Second)
		read := browserCoreRequest(s, id, renewed)
		read.URL.Path += "/browser-session"
		got, err := s.CurrentBrowserSession(read)
		if err != nil || got.ExpiresAt != renewed.Expires.Format(time.RFC3339) {
			t.Fatalf("renewed session unusable before signed expiry: %+v, %v", got, err)
		}
		time.Sleep(renewed.Expires.Sub(time.Now()))
		_, err = s.CurrentBrowserSession(read)
		browserCoreCode(t, err, "unauthorized")
	})
}

func TestBrowserSessionOperationsRejectBearerOnlyAttribution(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, cookie := browserSwitchLogin(t, s, "project", id, true)
	withBearerAttribution := func(r *http.Request) *http.Request {
		r.Header.Set("X-FC-Session", strings.Repeat("c", 32))
		return r
	}
	read := browserCoreRequest(s, id, cookie)
	read.URL.Path += "/browser-session"
	_, err := s.CurrentBrowserSession(withBearerAttribution(read))
	browserCoreCode(t, err, "validation_failed")
	_, renewed, err := s.RenewBrowserSession(withBearerAttribution(renewalCoreRequest(s, id, cookie)))
	browserCoreCode(t, err, "validation_failed")
	if renewed != nil {
		t.Fatal("refused renewal issued a cookie")
	}
	_, switched, _, err := s.SwitchBrowserSession(withBearerAttribution(browserSwitchRequest(s, "project", id, cookie)), "read", strings.Repeat("b", 32))
	browserCoreCode(t, err, "validation_failed")
	if switched != nil {
		t.Fatal("refused switch issued a cookie")
	}
}

func TestBrowserRenewalValidatesFreshExpiryAfterEncoding(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, existing := browserSwitchLogin(t, s, "project", id, false)
	fixed := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name  string
		after time.Duration
	}{
		{"advance", time.Second},
		{"rollback-beyond-tolerance", -6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			samples := 0
			encoded := false
			out, renewed, err := s.renewBrowserSessionWithEncoder(renewalCoreRequest(s, id, existing),
				func() time.Time {
					samples++
					if encoded {
						return fixed.Add(tc.after)
					}
					return fixed
				},
				func(name string, value any) (string, error) {
					v, err := s.browserSessionCodec().Encode(name, value)
					encoded = err == nil
					return v, err
				})
			if !encoded || samples != 2 {
				t.Fatalf("renewal did not validate after successful encoding: samples=%d err=%v", samples, err)
			}
			if tc.after < 0 {
				browserCoreCode(t, err, "internal_error")
				if renewed != nil {
					t.Fatal("clock rollback returned a replacement cookie outside lifetime tolerance")
				}
				return
			}
			want := fixed.Add(browserSessionLifetime)
			if err != nil || renewed == nil || out.ExpiresAt != want.Format(time.RFC3339) ||
				!renewed.Expires.Equal(want) || renewalClaims(t, s, renewed).ExpiresAt != want.Unix() {
				t.Fatalf("renewal did not confirm the same signed expiry after encoding: %v", err)
			}
		})
	}
}
