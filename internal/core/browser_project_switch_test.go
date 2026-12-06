package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func browserSwitchFixture(t *testing.T) *Store {
	t.Helper()
	s, _, _ := streamFixture(t)
	for i, id := range []string{"read", "manage", "hidden", "late"} {
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, id, "Name "+id, i+2, "synthetic/"+id)
		multiConnectorExec(t, s, `INSERT INTO project_handles VALUES(?,?)`, id, "handle-"+id)
	}
	multiConnectorExec(t, s, `INSERT INTO project_handles VALUES('project','handle-project');
		INSERT INTO grants VALUES('credential','read',1,0,0),('credential','manage',1,1,1);
		INSERT INTO credentials VALUES('other','other-principal',?,0,0);
		INSERT INTO grants VALUES('other','hidden',1,1,1)`, tokenHash("synthetic-unrelated-credential-token"))
	return s
}

func browserSwitchLogin(t *testing.T, s *Store, project, id string, enabled bool) (BrowserSession, *http.Cookie) {
	t.Helper()
	r := httptest.NewRequest("POST", "http://localhost/api/v1/projects/"+project+"/browser-session", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	r.Header.Set("X-FC-Instance", s.InstanceID())
	out, cookie, err := s.CreateBrowserSessionWithOptions(r, id, true, enabled)
	if err != nil {
		t.Fatal(err)
	}
	return out, cookie
}

func browserSwitchRequest(s *Store, project, id string, cookie *http.Cookie) *http.Request {
	r := browserCoreRequest(s, id, cookie)
	r.SetPathValue("project_id", project)
	r.Method = "POST"
	r.URL.Path = "/api/v1/projects/" + project + "/browser-session/switch"
	r.Header.Set("Origin", "http://localhost")
	r.Header.Del("X-FC-Worker")
	return r
}

func browserSwitchProjects(t *testing.T, out BrowserSession, ids ...string) {
	t.Helper()
	if out.Projects == nil {
		t.Fatal("missing opt-in project list")
	}
	var actual []string
	for _, project := range *out.Projects {
		actual = append(actual, project.ID)
		if project.Name == "" || project.Handle == "" {
			t.Fatal("incomplete selectable project metadata")
		}
	}
	if !reflect.DeepEqual(actual, ids) {
		t.Fatalf("selectable projects = %v, want %v", actual, ids)
	}
}

func TestBrowserProjectSwitchOptInFrozenCredentialDiscoveryAndLegacyWire(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	legacy, legacyCookie := browserSwitchLogin(t, s, "project", id, false)
	if legacy.Projects != nil || renewalClaims(t, s, legacyCookie).ProjectGrants != "" {
		t.Fatal("legacy login acquired project switching")
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(wire)); !slices.Equal(got, []string{"allow_writes", "can_edit_presentation", "expires_at", "instance_id", "project_id", "session_id"}) {
		t.Fatalf("legacy response keys changed: %v", got)
	}
	var claimsWire map[string]any
	if err := s.browserSessionCodec().Decode(legacyCookie.Name, legacyCookie.Value, &claimsWire); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(claimsWire)); !slices.Equal(got, []string{"allow_writes", "can_edit_presentation", "credential_hash", "expires_at", "instance_id", "project_id", "session_id"}) {
		t.Fatalf("legacy encrypted keys changed: %v", got)
	}
	// Reproduce a pre-capability cookie, with all new fields absent.
	delete(claimsWire, "allow_writes")
	delete(claimsWire, "can_edit_presentation")
	old := *legacyCookie
	old.Value, err = s.browserSessionCodec().Encode(old.Name, claimsWire)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.CurrentBrowserSession(browserCoreRequest(s, id, &old))
	if err != nil || current.Projects != nil || current.AllowWrites || current.CanEditPresentation {
		t.Fatal("old cookie changed authority", err)
	}
	oldRenewed, oldNext, err := s.RenewBrowserSession(renewalCoreRequest(s, id, &old))
	if err != nil || oldRenewed.Projects != nil || oldRenewed.AllowWrites || oldRenewed.CanEditPresentation || renewalClaims(t, s, oldNext).ProjectGrants != "" {
		t.Fatal("old cookie renewal acquired switching or write authority", err)
	}
	_, next, err := s.SwitchBrowserSession(browserSwitchRequest(s, "project", id, &old), "read", strings.Repeat("b", 32))
	browserCoreCode(t, err, "forbidden")
	if next != nil {
		t.Fatal("old cookie issued switching authority")
	}
	out, cookie := browserSwitchLogin(t, s, "project", id, true)
	browserSwitchProjects(t, out, "project", "manage", "read")
	if (*out.Projects)[1].Name != "Name manage" || (*out.Projects)[1].Handle != "handle-manage" {
		t.Fatal("project metadata mismatch")
	}
	initial := renewalClaims(t, s, cookie)
	if initial.ProjectGrants == "" || strings.Contains(initial.ProjectGrants, "hidden") {
		t.Fatal("discovery used another credential's authority")
	}
	multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential','late',1,1,1);
		UPDATE projects SET name='Current name' WHERE id='read';
		UPDATE project_handles SET handle='current-read' WHERE project_id='read'`)
	current, err = s.CurrentBrowserSession(browserCoreRequest(s, id, cookie))
	if err != nil {
		t.Fatal(err)
	}
	browserSwitchProjects(t, current, "project", "manage", "read")
	if (*current.Projects)[2].Name != "Current name" || (*current.Projects)[2].Handle != "current-read" {
		t.Fatal("project metadata was frozen instead of current-authorized")
	}
	renewed, next, err := s.RenewBrowserSession(renewalCoreRequest(s, id, cookie))
	if err != nil {
		t.Fatal(err)
	}
	browserSwitchProjects(t, renewed, "project", "manage", "read")
	if renewalClaims(t, s, next).ProjectGrants != initial.ProjectGrants {
		t.Fatal("renewal widened frozen grants")
	}
	_, _, err = s.SwitchBrowserSession(browserSwitchRequest(s, "project", id, cookie), "late", strings.Repeat("c", 32))
	browserCoreCode(t, err, "forbidden")
}

func TestBrowserProjectSwitchIndependentTargetCeilingsAndProjectIsolation(t *testing.T) {
	s := browserSwitchFixture(t)
	id, newID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	out, cookie := browserSwitchLogin(t, s, "read", id, true)
	if out.AllowWrites || out.CanEditPresentation {
		t.Fatal("reader fixture widened")
	}
	claims := renewalClaims(t, s, cookie)
	claims.ExpiresAt = time.Now().Add(time.Hour).Unix()
	cookie = renewalCookie(t, s, cookie, claims)
	r := browserSwitchRequest(s, "read", id, cookie)
	before := time.Now()
	switched, targetCookie, err := s.SwitchBrowserSession(r, "manage", newID)
	after := time.Now()
	if err != nil || !switched.AllowWrites || !switched.CanEditPresentation || switched.ProjectID != "manage" || switched.ExpiresAt != time.Unix(claims.ExpiresAt, 0).UTC().Format(time.RFC3339) {
		t.Fatal("switch failed to use target's independent original ceiling", err)
	}
	browserSwitchProjects(t, switched, "read", "manage", "project")
	expiry := time.Unix(claims.ExpiresAt, 0)
	minimumAge := browserSwitchMaxAge(expiry.Sub(after))
	maximumAge := browserSwitchMaxAge(expiry.Sub(before))
	if targetCookie.Name == cookie.Name || targetCookie.MaxAge < minimumAge || targetCookie.MaxAge > maximumAge || !targetCookie.HttpOnly || targetCookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("switch replaced source, renewed lifetime or weakened cookie")
	}
	targetClaims := renewalClaims(t, s, targetCookie)
	if targetClaims.ProjectGrants != claims.ProjectGrants || targetClaims.CredentialHash != claims.CredentialHash || targetClaims.ExpiresAt != claims.ExpiresAt {
		t.Fatal("switch changed frozen credential, grants or expiry")
	}
	read := browserSwitchRequest(s, "manage", newID, targetCookie)
	read.Method, read.URL.Path = "GET", "/api/v1/projects/manage"
	scope, err := s.Scope(read, "read")
	if err != nil || scope.WorkerID != "" || !scope.readOnly || scope.sessionProject != "manage" {
		t.Fatal("target read inherited worker or native authority", err)
	}
	_, err = s.Scope(read, "write")
	browserCoreCode(t, err, "forbidden")
	read.Method, read.URL.Path = "POST", "/api/v1/projects/manage/messages"
	scope, err = s.Scope(read, "write")
	if err != nil || scope.WorkerID != "" || scope.readOnly {
		t.Fatal("target write authority unavailable", err)
	}
	forged := scope
	forged.ProjectID = "read"
	err = s.Read(context.Background(), forged, func(context.Context, *sql.Tx) error { t.Fatal("cross-project retained scope accepted"); return nil })
	browserCoreCode(t, err, "forbidden")
	// The new selector cannot make the old cookie valid for the target, and
	// neither cookie's native routes can cross its active project.
	for _, test := range []struct {
		project, selector string
		cookie            *http.Cookie
		code              string
	}{{"manage", id, cookie, "forbidden"}, {"read", newID, targetCookie, "forbidden"}, {"manage", newID, cookie, "unauthorized"}} {
		r := browserSwitchRequest(s, test.project, test.selector, test.cookie)
		r.Method = "GET"
		_, err := s.Scope(r, "read")
		browserCoreCode(t, err, test.code)
	}
	if _, err := s.CurrentBrowserSession(browserSwitchRequestAsRead(s, "read", id, cookie)); err != nil {
		t.Fatal("switch invalidated old cookie before adoption", err)
	}
	back, readCookie, err := s.SwitchBrowserSession(browserSwitchRequest(s, "manage", newID, targetCookie), "read", strings.Repeat("c", 32))
	if err != nil || back.AllowWrites || back.CanEditPresentation {
		t.Fatal("switch inherited previous project's management rights", err)
	}
	write := browserSwitchRequest(s, "read", back.SessionID, readCookie)
	write.URL.Path = "/api/v1/projects/read/messages"
	_, err = s.Scope(write, "write")
	browserCoreCode(t, err, "forbidden")
}

func browserSwitchRequestAsRead(s *Store, project, id string, cookie *http.Cookie) *http.Request {
	r := browserSwitchRequest(s, project, id, cookie)
	r.Method = "GET"
	return r
}

func TestBrowserProjectSwitchDropsSourceWorkerAndRechecksTargetCapabilities(t *testing.T) {
	for _, kind := range []string{"reader-promoted", "writer-promoted", "manager-downgraded"} {
		t.Run(kind, func(t *testing.T) {
			s := browserSwitchFixture(t)
			target := "read"
			if kind == "writer-promoted" {
				target = "project"
			}
			if kind == "manager-downgraded" {
				target = "manage"
			}
			id, nextID := strings.Repeat("a", 32), strings.Repeat("b", 32)
			_, cookie := browserSwitchLogin(t, s, "project", id, true)
			if kind == "manager-downgraded" {
				multiConnectorExec(t, s, `UPDATE grants SET can_write=0,can_manage=0 WHERE project_id=?`, target)
			} else {
				multiConnectorExec(t, s, `UPDATE grants SET can_write=1,can_manage=1 WHERE project_id=?`, target)
			}
			source := "project"
			if target == source {
				// Move to a different frozen project first, without changing pins.
				_, intermediate, err := s.SwitchBrowserSession(browserSwitchRequest(s, source, id, cookie), "manage", nextID)
				if err != nil {
					t.Fatal(err)
				}
				cookie, source, id, nextID = intermediate, "manage", nextID, strings.Repeat("c", 32)
			}
			r := browserSwitchRequest(s, source, id, cookie)
			if source == "project" {
				r.Header.Set("X-FC-Worker", "worker") // absent from every target
			}
			out, next, err := s.SwitchBrowserSession(r, target, nextID)
			if err != nil || out.AllowWrites != (kind == "writer-promoted") || out.CanEditPresentation {
				t.Fatal("switch widened initial target ceiling or ignored downgrade", err)
			}
			write := browserSwitchRequest(s, target, nextID, next)
			write.URL.Path = "/api/v1/projects/" + target + "/messages"
			_, writeErr := s.Scope(write, "write")
			if kind == "writer-promoted" {
				if writeErr != nil {
					t.Fatal("target lost original write authority", writeErr)
				}
			} else {
				browserCoreCode(t, writeErr, "forbidden")
			}
			claims := renewalClaims(t, s, next)
			if claims.AllowWrites != (kind != "reader-promoted") || claims.CanEditPresentation != (kind == "manager-downgraded") {
				t.Fatal("transient capabilities replaced original target ceiling")
			}
			r = browserSwitchRequest(s, target, nextID, next)
			r.URL.Path = "/api/v1/projects/" + target + "/browser-session/renew"
			renewed, next, err := s.RenewBrowserSession(r)
			if err != nil || renewed.AllowWrites != out.AllowWrites || renewed.CanEditPresentation {
				t.Fatal("renewal changed target ceiling", err)
			}
			if kind == "manager-downgraded" {
				multiConnectorExec(t, s, `UPDATE grants SET can_write=1,can_manage=1 WHERE project_id=?`, target)
				current, err := s.CurrentBrowserSession(browserSwitchRequestAsRead(s, target, nextID, next))
				if err != nil || !current.AllowWrites || !current.CanEditPresentation {
					t.Fatal("downgrade destroyed original ceiling", err)
				}
			}
		})
	}
}

func TestBrowserProjectSwitchRevocationAndStaleScope(t *testing.T) {
	for _, kind := range []string{"target-read", "target-grant-deleted", "target-deleted", "source-read", "credential", "principal-changed", "expired", "foreign-instance", "source-project", "source-worker"} {
		t.Run(kind, func(t *testing.T) {
			s := browserSwitchFixture(t)
			id := strings.Repeat("a", 32)
			_, cookie := browserSwitchLogin(t, s, "project", id, true)
			r := browserSwitchRequest(s, "project", id, cookie)
			code := "forbidden"
			switch kind {
			case "target-read":
				multiConnectorExec(t, s, `UPDATE grants SET can_read=0 WHERE credential_id='credential' AND project_id='read'`)
			case "target-grant-deleted":
				multiConnectorExec(t, s, `DELETE FROM grants WHERE credential_id='credential' AND project_id='read'`)
			case "target-deleted":
				multiConnectorExec(t, s, `DELETE FROM grants WHERE project_id='read';DELETE FROM project_handles WHERE project_id='read';DELETE FROM projects WHERE id='read'`)
				code = "not_found"
			case "source-read":
				multiConnectorExec(t, s, `UPDATE grants SET can_read=0 WHERE credential_id='credential' AND project_id='project'`)
			case "credential":
				multiConnectorExec(t, s, `UPDATE credentials SET revoked=1 WHERE id='credential'`)
				code = "unauthorized"
			case "principal-changed":
				// A retained source scope must also reauthenticate the exact principal.
				scope, claims, err := s.browserScope(browserSwitchRequestAsRead(s, "project", id, cookie))
				if err != nil {
					t.Fatal(err)
				}
				multiConnectorExec(t, s, `UPDATE credentials SET principal_id='replacement' WHERE id='credential'`)
				err = s.Read(t.Context(), browserTargetScope(scope, claims, browserProjectGrant{id: "read"}), func(context.Context, *sql.Tx) error { t.Fatal("stale principal accepted"); return nil })
				browserCoreCode(t, err, "unauthorized")
				return
			case "expired":
				claims := renewalClaims(t, s, cookie)
				claims.ExpiresAt = time.Now().Unix()
				r = browserSwitchRequest(s, "project", id, renewalCookie(t, s, cookie, claims))
				code = "unauthorized"
			case "foreign-instance":
				r.Header.Set("X-FC-Instance", "foreign")
				code = "instance_mismatch"
			case "source-project":
				r.SetPathValue("project_id", "manage")
			case "source-worker":
				r.Header.Set("X-FC-Worker", "foreign-worker")
				code = "not_found"
			}
			_, next, err := s.SwitchBrowserSession(r, "read", strings.Repeat("b", 32))
			browserCoreCode(t, err, code)
			if next != nil {
				t.Fatal("denied switch minted cookie")
			}
			if strings.HasPrefix(kind, "target-") {
				current, err := s.CurrentBrowserSession(browserCoreRequest(s, id, cookie))
				if err != nil {
					t.Fatal(err)
				}
				browserSwitchProjects(t, current, "project", "manage")
			}
		})
	}
}

func TestBrowserProjectSwitchBoundedAdminDiscoveryAndCookieAdmission(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(fmt.Sprint(admin), func(t *testing.T) {
			s := browserSwitchFixture(t)
			multiConnectorExec(t, s, `UPDATE credentials SET is_admin=? WHERE id='credential'`, admin)
			var source string
			for i := range 12 {
				id := fmt.Sprintf("a%010d%s", i, strings.Repeat("x", 117)) // maximum 128-byte identity
				multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, id, "Long project", i+10, "synthetic/"+id)
				if !admin {
					multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,1,1)`, id)
				}
				source = id
			}
			id := strings.Repeat("f", 32) // source loses ordinary expiry/name tie-breaking
			out, cookie := browserSwitchLogin(t, s, source, id, true)
			if out.Projects == nil || len(*out.Projects) != 8 || (*out.Projects)[0].ID != source || len(cookie.Value) > 4096 {
				t.Fatal("discovery omitted current project, exceeded limit or cookie cap")
			}
			multiConnectorExec(t, s, `INSERT INTO projects VALUES('0-new-project','Post-login project',99,'synthetic/new')`)
			multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential','0-new-project',1,1,1)`)
			current, err := s.CurrentBrowserSession(browserSwitchRequestAsRead(s, source, id, cookie))
			if err != nil || !reflect.DeepEqual(current.Projects, out.Projects) {
				t.Fatal("new project widened frozen administrator/native discovery", err)
			}
			_, _, err = s.SwitchBrowserSession(browserSwitchRequest(s, source, id, cookie), "0-new-project", strings.Repeat("c", 32))
			browserCoreCode(t, err, "forbidden")
			target := (*out.Projects)[7].ID
			r := browserSwitchRequest(s, source, id, cookie)
			for i := range 7 {
				_, extra := browserSwitchLogin(t, s, source, fmt.Sprintf("%032x", i+1), true)
				r.AddCookie(extra)
			}
			switched, next, err := s.SwitchBrowserSession(r, target, strings.Repeat("b", 32))
			if err != nil || len(*switched.Projects) != 8 {
				t.Fatal("bounded switch failed", err)
			}
			pruned, err := s.PruneBrowserSwitchSessions(r, next)
			if err != nil || len(pruned) == 0 {
				t.Fatal("switch did not enforce cookie budget", err)
			}
			removed := map[string]bool{}
			for _, expired := range pruned {
				if expired.Name == cookie.Name || expired.Name == next.Name || expired.MaxAge != -1 {
					t.Fatal("switch pruned its recovery source or target")
				}
				removed[expired.Name] = true
			}
			count, bytes := 1, len(next.Name)+len(next.Value)+1
			for _, old := range r.Cookies() {
				if !removed[old.Name] {
					count++
					bytes += len(old.Name) + len(old.Value) + 3
				}
			}
			if count > browserSessionCookieLimit || bytes > browserSessionCookieBudget {
				t.Fatal("retained switch cookies exceed caps", count, bytes)
			}
		})
	}
}

func TestBrowserProjectSwitchPrunesSignedExpiredCookieStillInHeader(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, source := browserSwitchLogin(t, s, "project", id, true)
	_, stale := browserSwitchLogin(t, s, "project", strings.Repeat("c", 32), true)
	claims := renewalClaims(t, s, stale)
	// Transport Max-Age may keep the cookie briefly beyond the signed expiry.
	claims.ExpiresAt = time.Now().Add(-time.Second).Unix()
	stale = renewalCookie(t, s, stale, claims)
	unknown := browserSessionCookie(browserSwitchRequest(s, "project", id, source), strings.Repeat("d", 32))
	unknown.Value = "not-an-instance-cookie"
	r := browserSwitchRequest(s, "project", id, source)
	r.AddCookie(stale)
	r.AddCookie(unknown)
	_, next, err := s.SwitchBrowserSession(r, "manage", strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	pruned, err := s.PruneBrowserSwitchSessions(r, next)
	if err != nil || len(pruned) != 1 || pruned[0].Name != stale.Name || pruned[0].MaxAge >= 0 || !pruned[0].Expires.Before(time.Now()) {
		t.Fatalf("switch must expire only the verified stale cookie, got %v: %v", pruned, err)
	}
}

func TestBrowserProjectSwitchPrunesVerifiedEnvelopeAfterCodecAgeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := browserSwitchFixture(t)
		_, stale := browserSwitchLogin(t, s, "project", strings.Repeat("c", 32), true)
		var signed browserSessionClaims
		if err := s.browserSessionCodec().Decode(stale.Name, stale.Value, &signed); err != nil {
			t.Fatal(err)
		}
		// The cleanup time sample may predate the normal age rejection.
		// Establish the split using this fixture's own signing key.
		signed.ExpiresAt += 5
		var err error
		stale.Value, err = s.browserSessionCodec().Encode(stale.Name, signed)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(browserSessionLifetime + 2*time.Second)
		if signed.ExpiresAt <= time.Now().Unix() {
			t.Fatal("test must distinguish age rejection from signed expiry")
		}
		var expired browserSessionClaims
		if err := s.browserSessionCodec().Decode(stale.Name, stale.Value, &expired); err == nil {
			t.Fatal("fixture did not exceed the envelope age limit")
		}
		id := strings.Repeat("a", 32)
		_, source := browserSwitchLogin(t, s, "project", id, true)
		r := browserSwitchRequest(s, "project", id, source)
		r.AddCookie(stale)
		_, next, err := s.SwitchBrowserSession(r, "manage", strings.Repeat("b", 32))
		if err != nil {
			t.Fatal(err)
		}
		pruned, err := s.PruneBrowserSwitchSessions(r, next)
		if err != nil || len(pruned) != 1 || pruned[0].Name != stale.Name || pruned[0].MaxAge >= 0 || !pruned[0].Expires.Before(time.Now()) {
			t.Fatalf("expected only the verified age-expired cookie to be cleared: %v, %v", pruned, err)
		}
	})
}

func TestBrowserScopeReportsInstanceMismatchBeforeCredentialRead(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, cookie := browserSwitchLogin(t, s, "project", id, true)
	req := browserSwitchRequest(s, "project", id, cookie)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req = req.WithContext(ctx)
	req.Header.Set("X-FC-Instance", "instance_other")
	_, _, err := s.browserScope(req)
	browserCoreCode(t, err, "instance_mismatch")
}

func TestBrowserProjectSwitchRejectsMalformedFrozenGrantsAndConnector(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, cookie := browserSwitchLogin(t, s, "project", id, true)
	for _, field := range []string{"project:1,project:1", "read:0", "project:3", "project:2", "project:1,foreign/id:0", "project:1,read:0,manage:3,a:0,b:0,c:0,d:0,e:0,f:0"} {
		claims := renewalClaims(t, s, cookie)
		claims.ProjectGrants = field
		_, err := s.CurrentBrowserSession(browserCoreRequest(s, id, renewalCookie(t, s, cookie, claims)))
		browserCoreCode(t, err, "unauthorized")
	}
	// Opt-in must not become a route around immutable connector worker bindings.
	connector, _ := multiConnectorFixture(t, 2)
	multiConnectorBind(t, connector, 0, 1)
	r := multiConnectorRequest(connector, multiConnectorProject(0), "worker")
	_, next, err := connector.CreateBrowserSessionWithProjectSwitching(r, id, true)
	browserCoreCode(t, err, "forbidden")
	if next != nil {
		t.Fatal("connector minted switchable browser cookie")
	}
}

func TestBrowserProjectSwitchRetainsFinalFractionalSecond(t *testing.T) {
	for _, tc := range []struct {
		left time.Duration
		want int
	}{
		{-time.Millisecond, 0}, {0, 0}, {750 * time.Millisecond, 1}, {time.Second, 1}, {time.Second + time.Nanosecond, 2},
	} {
		if got := browserSwitchMaxAge(tc.left); got != tc.want {
			t.Errorf("age for %v = %d, want %d", tc.left, got, tc.want)
		}
	}
}

func TestBrowserProjectSwitchRetainsReadOnlyApproval(t *testing.T) {
	s := browserSwitchFixture(t)
	id, nextID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	r := httptest.NewRequest("POST", "http://localhost/api/v1/projects/project/browser-session", nil)
	r.SetPathValue("project_id", "project")
	r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	r.Header.Set("X-FC-Instance", s.InstanceID())
	initial, cookie, err := s.CreateBrowserSessionWithProjectSwitching(r, id, true)
	if err != nil || initial.AllowWrites || initial.CanEditPresentation {
		t.Fatalf("read-only login: %+v %v", initial, err)
	}
	selected, targetCookie, err := s.SwitchBrowserSession(browserSwitchRequest(s, "project", id, cookie), "manage", nextID)
	if err != nil || selected.AllowWrites || selected.CanEditPresentation {
		t.Fatalf("switch widened read-only session: %+v %v", selected, err)
	}
	target := renewalClaims(t, s, targetCookie)
	if target.AllowWrites || target.CanEditPresentation {
		t.Fatal("switched cookie widened read-only session")
	}
}

func TestBrowserProjectSwitchLoginWithSelectedWorkerPinsProjectCeiling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		manage bool
	}{
		{"writer", false},
		{"manager", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := browserSwitchFixture(t)
			if tc.manage {
				multiConnectorExec(t, s, `UPDATE grants SET can_manage=1 WHERE credential_id='credential' AND project_id='project'`)
			}
			id := strings.Repeat("a", 32)
			r := httptest.NewRequest("POST", "http://localhost/api/v1/projects/project/browser-session", nil)
			r.SetPathValue("project_id", "project")
			r.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
			r.Header.Set("X-FC-Instance", s.InstanceID())
			r.Header.Set("X-FC-Worker", "worker")
			out, cookie, err := s.CreateBrowserSessionWithOptions(r, id, true, true)
			if err != nil || cookie == nil || !out.AllowWrites || out.CanEditPresentation != tc.manage {
				t.Fatal("selected worker changed its project's original capability ceiling", err)
			}
			browserSwitchProjects(t, out, "project", "manage", "read")
			resumed, err := s.CurrentBrowserSession(browserCoreRequest(s, id, cookie))
			if err != nil || resumed.AllowWrites != out.AllowWrites || resumed.CanEditPresentation != out.CanEditPresentation {
				t.Fatal("selected worker's cookie did not resume with the same ceiling", err)
			}
		})
	}
}

func TestBrowserProjectSwitchRefusesExpiredTargetDuringFinalPrune(t *testing.T) {
	s := browserSwitchFixture(t)
	id := strings.Repeat("a", 32)
	_, source := browserSwitchLogin(t, s, "project", id, true)
	r := browserSwitchRequest(s, "project", id, source)
	_, next, err := s.SwitchBrowserSession(r, "manage", strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	// Model the boundary after the original switch computation, while the
	// transport age may still contain a previously computed positive value.
	claims := renewalClaims(t, s, next)
	claims.ExpiresAt = time.Now().Add(-time.Second).Unix()
	next = renewalCookie(t, s, next, claims)
	next.Expires = time.Unix(claims.ExpiresAt, 0).UTC()
	next.MaxAge = 1
	if expired, err := s.PruneBrowserSwitchSessions(r, next); expired != nil || err == nil {
		t.Fatalf("pruning permitted an expired target: %v %v", expired, err)
	} else {
		browserCoreCode(t, err, "unauthorized")
	}
}

func TestBrowserProjectSessionsAcceptCanonicalRetainedIdentities(t *testing.T) {
	s := browserSwitchFixture(t)
	const retained = "legacy.project,one:old"
	multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, retained, "Retained project", 91, "synthetic/legacy")
	multiConnectorExec(t, s, `INSERT INTO project_handles VALUES(?,'legacy-project')`, retained)
	multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,1,0)`, retained)
	id, target := strings.Repeat("a", 32), strings.Repeat("b", 32)
	normal, cookie := browserSwitchLogin(t, s, "legacy-project", id, false)
	if normal.ProjectID != retained {
		t.Fatalf("login lost canonical project: %+v", normal)
	}
	inspect := browserSwitchRequest(s, "legacy-project", id, cookie)
	inspect.Method = http.MethodGet
	got, err := s.CurrentBrowserSession(inspect)
	if err != nil || got.ProjectID != retained {
		t.Fatalf("valid project-bound retained session: %+v, %v", got, err)
	}
	available, primary := browserSwitchLogin(t, s, "project", id, true)
	browserSwitchProjects(t, available, "project", retained, "manage", "read")
	switched, switchedCookie, err := s.SwitchBrowserSession(browserSwitchRequest(s, "project", id, primary), retained, target)
	if err != nil || switched.ProjectID != retained {
		t.Fatalf("valid retained project switch: %+v, %v", switched, err)
	}
	inspect = browserSwitchRequest(s, "legacy-project", target, switchedCookie)
	inspect.Method = http.MethodGet
	got, err = s.CurrentBrowserSession(inspect)
	if err != nil || got.ProjectID != retained {
		t.Fatalf("switched session lost canonical binding: %+v, %v", got, err)
	}
	write := browserSwitchRequest(s, "legacy-project", target, switchedCookie)
	write.URL.Path = "/api/v1/projects/legacy-project/messages"
	scope, err := s.Scope(write, "write")
	if err != nil || scope.ProjectID != retained {
		t.Fatalf("retained handle did not authorize the ordinary write scope: %+v, %v", scope, err)
	}
}

func TestBrowserProjectLoginAdvertisesOnlyPairBudgetedRetainedProjects(t *testing.T) {
	s := browserSwitchFixture(t)
	const firstHandle = "retained-browser-1"
	var first string
	for i := 1; i <= browserProjectLimit; i++ {
		handle := fmt.Sprintf("retained-browser-%d", i)
		id := handle + "&docs-" + strings.Repeat("x", 128-len(handle)-len("&docs-"))
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, id, "Retained project", 100+i, "synthetic/"+handle)
		multiConnectorExec(t, s, `INSERT INTO project_handles VALUES(?,?)`, id, handle)
		multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,1,0)`, id)
		if i == 1 {
			first = id
		}
	}
	id := strings.Repeat("a", 32)
	login, source := browserSwitchLogin(t, s, firstHandle, id, true)
	if login.ProjectID != first || login.Projects == nil || len(*login.Projects) < 3 || len(*login.Projects) > browserProjectLimit {
		t.Fatal("login did not retain the current project and a bounded list of selectable targets")
	}
	if claims := renewalClaims(t, s, source); !strings.HasPrefix(claims.ProjectGrants, "v2;") {
		t.Fatal("JSON-escaped retained identity did not use the compact grant encoding")
	}
	for _, middle := range (*login.Projects)[1:] {
		initial := browserSwitchRequest(s, firstHandle, id, source)
		_, target, err := s.SwitchBrowserSession(initial, middle.ID, strings.Repeat("b", 32))
		if err != nil {
			t.Fatalf("advertised target cannot be selected: %v", err)
		}
		for _, next := range *login.Projects {
			if next.ID == middle.ID {
				continue
			}
			r := browserSwitchRequest(s, middle.Handle, strings.Repeat("b", 32), target)
			if _, _, err = s.SwitchBrowserSession(r, next.ID, strings.Repeat("c", 32)); err != nil {
				t.Fatalf("retained project pair did not fit the advertised budget: %v", err)
			}
		}
	}
}

func TestBrowserProjectSwitchBoundsPairsThatExcludeLoginProject(t *testing.T) {
	s, _, _ := streamFixture(t)
	session := strings.Repeat("a", 32)
	_, first := browserSwitchLogin(t, s, "project", session, false)
	claims := renewalClaims(t, s, first)
	var selected []browserProjectGrant
	for fillerSize := 32; fillerSize <= 128 && selected == nil; fillerSize++ {
		grants := []browserProjectGrant{{id: "project", writes: true}}
		for n := range browserProjectLimit - 3 {
			name := fmt.Sprintf("a%d", n)
			grants = append(grants, browserProjectGrant{id: name + strings.Repeat("x", fillerSize-len(name)), writes: true})
		}
		for _, prefix := range []string{"yx", "zx"} {
			grants = append(grants, browserProjectGrant{id: prefix + strings.Repeat("&", 126), writes: true})
		}
		trial := claims
		trial.ProjectGrants = encodeBrowserProjectGrants(grants)
		var sizes []int
		for _, grant := range grants {
			trial.ProjectID = grant.id
			value, err := s.browserSessionCodec().Encode(first.Name, trial)
			if err != nil {
				t.Fatal(err)
			}
			sizes = append(sizes, len(first.Name)+1+len(value))
		}
		maxLoginPair := sizes[0] + slices.Max(sizes[1:]) + 2
		if maxLoginPair <= browserSessionCookieBudget &&
			sizes[len(sizes)-2]+sizes[len(sizes)-1]+2 > browserSessionCookieBudget {
			selected = grants
		}
	}
	if selected == nil {
		t.Fatal("invalid fixture: need fitting login pairs and an overflowing target pair")
	}
	firstHandle := "short-login"
	multiConnectorExec(t, s, `INSERT INTO project_handles VALUES('project',?)`, firstHandle)
	for i, grant := range selected[1:] {
		handle := fmt.Sprintf("cookie-target-%d", i)
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, grant.id, handle, 210+i, "synthetic/"+handle)
		multiConnectorExec(t, s, `INSERT INTO project_handles VALUES(?,?)`, grant.id, handle)
		multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,1,0)`, grant.id)
	}
	login, source := browserSwitchLogin(t, s, firstHandle, session, true)
	if login.Projects == nil || len(*login.Projects) != browserProjectLimit-1 {
		t.Fatalf("did not withhold the overflowing target pair: %+v", login.Projects)
	}
	for _, middle := range (*login.Projects)[1:] {
		r := browserSwitchRequest(s, firstHandle, session, source)
		_, target, err := s.SwitchBrowserSession(r, middle.ID, strings.Repeat("b", 32))
		if err != nil {
			t.Fatal(err)
		}
		for _, next := range *login.Projects {
			if next.ID == middle.ID {
				continue
			}
			r := browserSwitchRequest(s, middle.Handle, strings.Repeat("b", 32), target)
			if _, _, err = s.SwitchBrowserSession(r, next.ID, strings.Repeat("c", 32)); err != nil {
				t.Fatalf("advertised pair cannot switch: %v", err)
			}
		}
	}
}

func TestBrowserSwitchLoginSkipsUnrepresentableInactiveTargets(t *testing.T) {
	s := browserSwitchFixture(t)
	for i := 0; i < browserProjectLimit; i++ {
		legacy := fmt.Sprintf("archive/%02d", i)
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, legacy, "Old project", 500+i, fmt.Sprintf("synthetic/archived-%d", i))
		multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,0,0)`, legacy)
	}
	login, _ := browserSwitchLogin(t, s, "project", strings.Repeat("a", 32), true)
	browserSwitchProjects(t, login, "project", "manage", "read")
}

func TestBrowserProjectSwitchLimitCountsOnlyCanonicalIDs(t *testing.T) {
	s, _, _ := streamFixture(t)
	multiConnectorExec(t, s, `INSERT INTO project_handles VALUES('project','handle-project')`)
	for i := range browserProjectLimit * 8 {
		id := fmt.Sprintf("retained id %03d", i)
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, id, id, i+100, fmt.Sprintf("synthetic/p%d", i))
		multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,1,0,0)`, id)
	}
	multiConnectorExec(t, s, `INSERT INTO projects VALUES('z-target','Target',500,'synthetic/target');
		INSERT INTO project_handles VALUES('z-target','z-target');
		INSERT INTO grants VALUES('credential','z-target',1,0,0)`)
	out, _ := browserSwitchLogin(t, s, "project", strings.Repeat("b", 32), true)
	browserSwitchProjects(t, out, "project", "z-target")
}

func TestOptionalBrowserDiscoveryStopsAtRawGrantBudget(t *testing.T) {
	s, _, _ := streamFixture(t)
	multiConnectorExec(t, s, `INSERT INTO project_handles VALUES('project','project')`)
	for i := range browserProjectDiscoveryBudget {
		id := fmt.Sprintf("archive-project-%03d", i)
		multiConnectorExec(t, s, `INSERT INTO projects VALUES(?,?,?,?)`, id, id, 100+i, "synthetic/"+id)
		multiConnectorExec(t, s, `INSERT INTO project_handles VALUES(?,?)`, id, id)
		multiConnectorExec(t, s, `INSERT INTO grants VALUES('credential',?,0,0,0)`, id)
	}
	multiConnectorExec(t, s, `INSERT INTO projects VALUES('z-target','Target',5000,'synthetic/target');
		INSERT INTO project_handles VALUES('z-target','z-target');
		INSERT INTO grants VALUES('credential','z-target',1,1,0)`)
	selected, _ := browserSwitchLogin(t, s, "project", strings.Repeat("a", 32), true)
	if selected.ProjectID != "project" || selected.Projects != nil {
		t.Fatalf("optional discovery expanded beyond its budget or refused the selected project: %+v", selected)
	}
	other, _ := browserSwitchLogin(t, s, "z-target", strings.Repeat("b", 32), false)
	if other.ProjectID != "z-target" {
		t.Fatalf("the undiscovered project remains directly selectable: %+v", other)
	}
}
