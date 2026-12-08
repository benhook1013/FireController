package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// Exercise the response writers without exposing the checkpoint's unmounted
// renewal and switch endpoints through the production mux.
func TestBrowserSessionRenewalAndSwitchResponseCookies(t *testing.T) {
	t.Run("renew replaces selected cookie only", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			testBrowserSessionResponseCookies(t, true)
		})
	})
	t.Run("switch expires only overflow sibling", func(t *testing.T) {
		testBrowserSessionResponseCookies(t, false)
	})
}

func testBrowserSessionResponseCookies(t *testing.T, renew bool) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES ('source','Source',1,'owner/source'),('target','Target',2,'owner/target');
		INSERT INTO project_handles(project_id,handle) VALUES ('source','source'),('target','target');
	`); err != nil {
		t.Fatal(err)
	}
	a := &api{store: store}
	request := func(method, project, suffix, selector, body string, cookies ...*http.Cookie) *http.Request {
		r := httptest.NewRequest(method, "http://localhost/api/v1/projects/"+project+"/browser-session"+suffix, strings.NewReader(body))
		r.SetPathValue("project_id", project)
		r.Header.Set("Origin", "http://localhost")
		r.Header.Set("X-FC-Instance", store.InstanceID())
		if selector != "" {
			r.Header.Set("X-FC-Browser-Session", selector)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return r
	}
	serve := func(t *testing.T, handler http.HandlerFunc, r *http.Request) (*httptest.ResponseRecorder, core.BrowserSession) {
		t.Helper()
		w := httptest.NewRecorder()
		handler(w, r)
		var out core.BrowserSession
		if w.Code != http.StatusOK {
			t.Fatalf("unexpected handler response: %d %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w, out
	}
	login := func(t *testing.T, selector string, switching bool) *http.Cookie {
		t.Helper()
		body := fmt.Sprintf(`{"session_id":%q,"project_switching":%t}`, selector, switching)
		r := request(http.MethodPost, "source", "", "", body)
		r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		w, _ := serve(t, a.createBrowserSession, r)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("login issued %d cookies; want one", len(cookies))
		}
		return cookies[0]
	}
	checkCookie := func(t *testing.T, c *http.Cookie, session core.BrowserSession, selector, project string) {
		t.Helper()
		if session.SessionID != selector || session.ProjectID != project || session.InstanceID != store.InstanceID() ||
			c.Name != "fc-local-browser-"+selector || c.Value == "" || c.MaxAge <= 0 || !c.HttpOnly ||
			c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" || c.Secure ||
			c.Expires.Format(time.RFC3339) != session.ExpiresAt {
			t.Fatal("response did not install the expected live, project-bound session cookie")
		}
		_, current := serve(t, a.currentBrowserSession, request(http.MethodGet, project, "", selector, "", c))
		if current.SessionID != selector || current.ProjectID != project || current.ExpiresAt != session.ExpiresAt {
			t.Fatal("issued cookie could not resume the advertised session")
		}
	}

	sourceID := strings.Repeat("f", 32)
	targetID := strings.Repeat("e", 32)
	source := login(t, sourceID, true)
	cookies := []*http.Cookie{source}
	siblingNames := make(map[string]bool)
	for i := range 7 {
		c := login(t, fmt.Sprintf("%032x", i+1), false)
		cookies = append(cookies, c)
		siblingNames[c.Name] = true
	}
	if renew {
		// Advance past the login cookie's whole-second expiry resolution.
		time.Sleep(2 * time.Second)
		w, out := serve(t, a.renewBrowserSession, request(http.MethodPost, "source", "/renew", sourceID, `{}`, cookies...))
		got := w.Result().Cookies()
		if len(w.Header().Values("Set-Cookie")) != 1 || len(got) != 1 {
			t.Fatal("renewal did not emit exactly one replacement cookie")
		}
		if !got[0].Expires.After(source.Expires) {
			t.Fatalf("renewed cookie expires at %s, not later than login expiry %s", got[0].Expires, source.Expires)
		}
		checkCookie(t, got[0], out, sourceID, "source")
	} else {
		body := fmt.Sprintf(`{"project_id":"target","session_id":%q}`, targetID)
		r := request(http.MethodPost, "source", "/switch", sourceID, body, cookies...)
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		jar.SetCookies(r.URL, cookies)
		if got := len(jar.Cookies(r.URL)); got != len(cookies) {
			t.Fatalf("switch started with %d cookies in jar; want %d", got, len(cookies))
		}
		w, out := serve(t, a.switchBrowserSession, r)
		got := w.Result().Cookies()
		if len(w.Header().Values("Set-Cookie")) != 2 || len(got) != 2 {
			t.Fatal("switch did not emit exactly one cleanup cookie and one target cookie")
		}
		targetName := "fc-local-browser-" + targetID
		var expiredSibling string
		targetCookies := 0
		for _, c := range got {
			if c.Name == targetName {
				targetCookies++
				checkCookie(t, c, out, targetID, "target")
			} else if !siblingNames[c.Name] || c.MaxAge != -1 || c.Value != "" || !c.Expires.Before(time.Now()) {
				t.Fatal("switch cleanup did not expire a sibling while preserving the source")
			} else {
				expiredSibling = c.Name
			}
		}
		if targetCookies != 1 {
			t.Fatal("switch did not emit one target cookie")
		}
		jar.SetCookies(r.URL, got)
		retained := make(map[string]string, len(cookies))
		for _, c := range jar.Cookies(r.URL) {
			retained[c.Name] = c.Value
		}
		if len(retained) != len(cookies) || len(jar.Cookies(r.URL)) != len(cookies) ||
			retained[source.Name] != source.Value || retained[targetName] == "" {
			t.Fatal("switch did not preserve the source and retain the target within the cookie limit")
		}
		for _, previous := range cookies {
			value, present := retained[previous.Name]
			if previous.Name == expiredSibling {
				if present {
					t.Fatal("switch cleanup did not remove the overflow sibling from the cookie jar")
				}
			} else if !present || value != previous.Value {
				t.Fatalf("switch changed a retained cookie: %s", previous.Name)
			}
		}
		sourceRequest := request(http.MethodGet, "source", "", sourceID, "")
		for _, c := range jar.Cookies(sourceRequest.URL) {
			sourceRequest.AddCookie(c)
		}
		_, current := serve(t, a.currentBrowserSession, sourceRequest)
		if current.SessionID != sourceID || current.ProjectID != "source" {
			t.Fatal("switch invalidated the source session")
		}
	}
}
