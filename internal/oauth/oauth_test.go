package oauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const (
	origin     = "https://fc.test"
	humanToken = "synthetic-human-browser-token"
	verifier   = "synthetic-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
)

func digestHex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

type fixture struct {
	t      *testing.T
	store  *core.Store
	mux    *http.ServeMux
	cookie *http.Cookie
}

// The human manages "managed" and only reads "readable"; both have workers.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	store, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureOAuthSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO projects VALUES('managed','Managed',1,'synthetic/managed'),('readable','Readable',2,'synthetic/readable')`,
		`INSERT INTO workers VALUES('managed','agent','Agent'),('readable','agent','Agent')`,
		`INSERT INTO credentials VALUES('human','human-principal','` + digestHex(humanToken) + `',0,0)`,
		`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES('human','managed',1,1,1),('human','readable',1,0,0)`,
	} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	login := httptest.NewRequest(http.MethodPost, origin+"/api/v1/projects/managed/browser-session", nil)
	login.SetPathValue("project_id", "managed")
	login.Header.Set("Authorization", "Bearer "+humanToken)
	login.Header.Set("X-FC-Instance", store.InstanceID())
	_, cookie, err := store.CreateBrowserSessionWithProjectSwitching(login, strings.Repeat("a", 32), true)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	New(store, origin).Register(mux)
	return &fixture{t: t, store: store, mux: mux, cookie: cookie}
}

func (f *fixture) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("status %d body %q: %v", w.Code, w.Body.String(), err)
	}
	return out
}

func (f *fixture) register(body string) map[string]any {
	f.t.Helper()
	w := f.do(httptest.NewRequest(http.MethodPost, origin+"/oauth/register", strings.NewReader(body)))
	if w.Code != http.StatusCreated {
		f.t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	return decode(f.t, w)
}

func challenge() string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeQuery(client string, overrides map[string]string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://client.test/cb"},
		"code_challenge": {challenge()}, "code_challenge_method": {"S256"}, "state": {"xyz"}, "resource": {origin + "/mcp"}}
	for k, v := range overrides {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	return q.Encode()
}

func (f *fixture) decide(query, decision, projects string, withCookie bool) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"request": query, "decision": decision, "projects": json.RawMessage(projects)})
	r := httptest.NewRequest(http.MethodPost, origin+"/api/v1/oauth/authorization", strings.NewReader(string(body)))
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/json")
	if withCookie {
		r.AddCookie(f.cookie)
	}
	return f.do(r)
}

func (f *fixture) token(form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.do(r)
}

func redirectParams(t *testing.T, w *httptest.ResponseRecorder) url.Values {
	t.Helper()
	target, ok := decode(t, w)["redirect_to"].(string)
	if w.Code != 200 || !ok {
		t.Fatalf("decision: %d %s", w.Code, w.Body.String())
	}
	u, err := url.Parse(target)
	if err != nil || u.Host != "client.test" || u.Path != "/cb" {
		t.Fatalf("redirect %q", target)
	}
	return u.Query()
}

func connector(f *fixture, access, project, worker string) (core.ConnectorAccess, error) {
	r := httptest.NewRequest(http.MethodPost, origin+"/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+access)
	access2, _, err := f.store.AuthenticateConnector(r)
	if err != nil {
		return access2, err
	}
	native := httptest.NewRequest(http.MethodGet, origin+"/api/v1/projects/"+project, nil)
	native.SetPathValue("project_id", project)
	native.Header.Set("Authorization", "Bearer "+access)
	native.Header.Set("X-FC-Worker", worker)
	_, err = f.store.Scope(native, "write")
	return access2, err
}

func TestMetadataAdvertisesTheMCPResourceAndPKCE(t *testing.T) {
	f := newFixture(t)
	resource := decode(t, f.do(httptest.NewRequest(http.MethodGet, origin+"/.well-known/oauth-protected-resource/mcp", nil)))
	if resource["resource"] != origin+"/mcp" || resource["authorization_servers"].([]any)[0] != origin {
		t.Fatalf("protected resource metadata %v", resource)
	}
	server := decode(t, f.do(httptest.NewRequest(http.MethodGet, origin+"/.well-known/oauth-authorization-server", nil)))
	if server["issuer"] != origin || server["code_challenge_methods_supported"].([]any)[0] != "S256" || server["registration_endpoint"] != origin+"/oauth/register" {
		t.Fatalf("authorization server metadata %v", server)
	}
	if w := f.do(httptest.NewRequest(http.MethodGet, "https://other.test/.well-known/oauth-authorization-server", nil)); w.Code != http.StatusNotFound {
		t.Fatalf("foreign host served metadata: %d", w.Code)
	}
}

func TestRegistrationRefusesUnsafeRedirects(t *testing.T) {
	f := newFixture(t)
	for _, uri := range []string{"javascript:alert(1)", "http://client.test/cb", "https://client.test/cb#frag", "https://user:pw@client.test/cb", "data:text/html,x"} {
		body, _ := json.Marshal(map[string]any{"redirect_uris": []string{uri}, "token_endpoint_auth_method": "none"})
		if w := f.do(httptest.NewRequest(http.MethodPost, origin+"/oauth/register", strings.NewReader(string(body)))); w.Code != 400 {
			t.Fatalf("%s registered: %d", uri, w.Code)
		}
	}
	for _, uri := range []string{"http://127.0.0.1:5555/callback", "http://localhost/cb", "cursor://anysphere.cursor-mcp/oauth/callback"} {
		f.register(`{"redirect_uris":["` + uri + `"],"token_endpoint_auth_method":"none"}`)
	}
	if !matchRedirect([]string{"http://127.0.0.1:5555/callback"}, "http://127.0.0.1:6000/callback") || matchRedirect([]string{"https://client.test/cb"}, "https://client.test/cb2") {
		t.Fatal("redirect matching is wrong")
	}
}

func TestAuthorizationCodeFlowIssuesAWorkerBoundConnector(t *testing.T) {
	f := newFixture(t)
	client := f.register(`{"redirect_uris":["https://client.test/cb"],"token_endpoint_auth_method":"none","client_name":"Synthetic"}`)["client_id"].(string)
	query := authorizeQuery(client, nil)

	// Consent needs the browser sign-in and lists only managed projects.
	anonymous := httptest.NewRequest(http.MethodGet, origin+"/api/v1/oauth/authorization?"+query, nil)
	if w := f.do(anonymous); w.Code != http.StatusUnauthorized {
		t.Fatalf("consent without sign-in: %d", w.Code)
	}
	describe := httptest.NewRequest(http.MethodGet, origin+"/api/v1/oauth/authorization?"+query, nil)
	describe.AddCookie(f.cookie)
	view := decode(t, f.do(describe))
	projects := view["projects"].([]any)
	if view["client_name"] != "Synthetic" || view["redirect_host"] != "client.test" || len(projects) != 1 || projects[0].(map[string]any)["id"] != "managed" {
		t.Fatalf("consent view %v", view)
	}

	selection := `[{"project_id":"managed","worker_id":"agent","access":"write"}]`
	if w := f.decide(query, "approve", selection, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("approval without sign-in: %d", w.Code)
	}
	if w := f.decide(query, "approve", `[{"project_id":"readable","worker_id":"agent","access":"read"}]`, true); w.Code != 400 {
		t.Fatalf("unmanaged project approved: %d", w.Code)
	}
	params := redirectParams(t, f.decide(query, "approve", selection, true))
	code := params.Get("code")
	if code == "" || params.Get("state") != "xyz" || params.Get("iss") != origin {
		t.Fatalf("approval redirect %v", params)
	}

	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "redirect_uri": {"https://client.test/cb"}, "code_verifier": {verifier}, "resource": {origin + "/mcp"}}
	w := f.token(form)
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body.String())
	}
	tokens := decode(t, w)
	access, refresh := tokens["access_token"].(string), tokens["refresh_token"].(string)
	if !strings.HasPrefix(access, core.OAuthAccessPrefix) || tokens["token_type"] != "Bearer" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token response %v", tokens)
	}
	if again := f.token(form); again.Code != 400 || decode(t, again)["error"] != "invalid_grant" {
		t.Fatalf("code replay: %d", again.Code)
	}

	bound, err := connector(f, access, "managed", "agent")
	if err != nil || len(bound.Bindings) != 1 || bound.Bindings[0].ProjectID != "managed" || bound.Bindings[0].WorkerID != "agent" {
		t.Fatalf("connector access %v %v", bound, err)
	}
	if _, err := connector(f, access, "readable", "agent"); err == nil {
		t.Fatal("token reached an ungranted project")
	}

	refreshed := f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	if refreshed.Code != 200 {
		t.Fatalf("refresh: %d %s", refreshed.Code, refreshed.Body.String())
	}
	next := decode(t, refreshed)
	if next["refresh_token"] == refresh {
		t.Fatal("refresh token was not rotated")
	}
	if _, err := connector(f, next["access_token"].(string), "managed", "agent"); err != nil {
		t.Fatalf("refreshed access: %v", err)
	}
	other := f.register(`{"redirect_uris":["https://client.test/cb"],"token_endpoint_auth_method":"none"}`)["client_id"].(string)
	if w := f.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {next["refresh_token"].(string)}, "client_id": {other}}); w.Code != 400 {
		t.Fatalf("another client used the refresh token: %d", w.Code)
	}

	// Revoking the refresh token ends the grant and its connector credential.
	revoke := httptest.NewRequest(http.MethodPost, origin+"/oauth/revoke", strings.NewReader(url.Values{"token": {next["refresh_token"].(string)}, "client_id": {client}}.Encode()))
	revoke.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := f.do(revoke); w.Code != 200 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if _, err := connector(f, next["access_token"].(string), "managed", "agent"); err == nil {
		t.Fatal("access survived revocation")
	}
	var revoked bool
	if err := f.store.DB().QueryRow(`SELECT c.revoked FROM credentials c JOIN oauth_grants g ON g.credential_id=c.id`).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("credential not revoked: %v", err)
	}
}

func TestAuthorizationFailuresStayOnThePageOrReturnToTheClient(t *testing.T) {
	f := newFixture(t)
	client := f.register(`{"redirect_uris":["https://client.test/cb"],"token_endpoint_auth_method":"client_secret_post"}`)
	id, secret := client["client_id"].(string), client["client_secret"].(string)

	// An unregistered redirect is never followed.
	if w := f.decide(authorizeQuery(id, map[string]string{"redirect_uri": "https://evil.test/cb"}), "deny", `[]`, true); w.Code != 400 {
		t.Fatalf("foreign redirect: %d %s", w.Code, w.Body.String())
	}
	// A missing or plain PKCE challenge returns an error to the client.
	if p := redirectParams(t, f.decide(authorizeQuery(id, map[string]string{"code_challenge_method": "plain"}), "approve", `[]`, true)); p.Get("error") != "invalid_request" {
		t.Fatalf("plain PKCE: %v", p)
	}
	if p := redirectParams(t, f.decide(authorizeQuery(id, map[string]string{"resource": "https://other.test/mcp"}), "approve", `[]`, true)); p.Get("error") != "invalid_target" {
		t.Fatalf("foreign resource: %v", p)
	}
	if p := redirectParams(t, f.decide(authorizeQuery(id, nil), "deny", `[]`, true)); p.Get("error") != "access_denied" || p.Get("state") != "xyz" {
		t.Fatalf("denial: %v", p)
	}

	code := redirectParams(t, f.decide(authorizeQuery(id, nil), "approve", `[{"project_id":"managed","worker_id":"agent","access":"read"}]`, true)).Get("code")
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {id}, "redirect_uri": {"https://client.test/cb"}, "code_verifier": {verifier}}
	if w := f.token(form); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing client secret: %d", w.Code)
	}
	// Client authentication precedes the code, so the code survives that failure.
	form.Set("client_secret", secret)
	if w := f.token(form); w.Code != 200 {
		t.Fatalf("authenticated exchange: %d %s", w.Code, w.Body.String())
	}
	code = redirectParams(t, f.decide(authorizeQuery(id, nil), "approve", `[{"project_id":"managed","worker_id":"agent","access":"read"}]`, true)).Get("code")
	form.Set("code", code)
	form.Set("code_verifier", strings.Repeat("x", 43))
	if w := f.token(form); w.Code != 400 {
		t.Fatalf("wrong verifier: %d", w.Code)
	}
}

func TestConnectedAppsListAndDisconnect(t *testing.T) {
	f := newFixture(t)
	client := f.register(`{"redirect_uris":["https://client.test/cb"],"token_endpoint_auth_method":"none","client_name":"Synthetic"}`)["client_id"].(string)
	code := redirectParams(t, f.decide(authorizeQuery(client, nil), "approve", `[{"project_id":"managed","worker_id":"agent","access":"write"}]`, true)).Get("code")
	tokens := decode(t, f.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "code_verifier": {verifier}}))
	access := tokens["access_token"].(string)

	list := httptest.NewRequest(http.MethodGet, origin+"/api/v1/oauth/apps", nil)
	if w := f.do(list); w.Code != http.StatusUnauthorized {
		t.Fatalf("apps without sign-in: %d", w.Code)
	}
	list.AddCookie(f.cookie)
	apps := decode(t, f.do(list))["apps"].([]any)
	app := apps[0].(map[string]any)
	if len(apps) != 1 || app["client_name"] != "Synthetic" || app["redirect_host"] != "client.test" || app["can_disconnect"] != true || app["projects"].([]any)[0].(map[string]any)["access"] != "write" {
		t.Fatalf("apps %v", apps)
	}
	remove := func(origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodDelete, "https://fc.test/api/v1/oauth/apps/"+app["id"].(string), nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.AddCookie(f.cookie)
		return f.do(r)
	}
	if w := remove(""); w.Code != http.StatusForbidden {
		t.Fatalf("disconnect without origin: %d", w.Code)
	}
	if w := remove(origin); w.Code != 200 {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body.String())
	}
	if _, err := connector(f, access, "managed", "agent"); err == nil {
		t.Fatal("access survived disconnect")
	}
	if w := f.do(list); len(decode(t, w)["apps"].([]any)) != 0 {
		t.Fatal("disconnected app still listed")
	}
}

// A project the sign-in came to manage after signing in counts at once on the
// Connected apps page, so its grants can be disconnected without signing in again.
func TestConnectedAppsUseCurrentManagementNotTheFrozenSignIn(t *testing.T) {
	f := newFixture(t)
	client := f.register(`{"redirect_uris":["https://client.test/cb"],"token_endpoint_auth_method":"none","client_name":"Synthetic"}`)["client_id"].(string)
	code := redirectParams(t, f.decide(authorizeQuery(client, nil), "approve", `[{"project_id":"managed","worker_id":"agent","access":"write"}]`, true)).Get("code")
	f.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "code_verifier": {verifier}})
	var credential string
	if err := f.store.DB().QueryRow(`SELECT credential_id FROM oauth_grants`).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES('` + credential + `','readable',1,1,0)`,
		`INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES('` + credential + `','readable','*')`,
	} {
		if _, err := f.store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	list := func() map[string]any {
		r := httptest.NewRequest(http.MethodGet, origin+"/api/v1/oauth/apps", nil)
		r.AddCookie(f.cookie)
		return decode(t, f.do(r))["apps"].([]any)[0].(map[string]any)
	}
	if app := list(); app["can_disconnect"] != false {
		t.Fatalf("grant covering an unmanaged project: %v", app)
	}
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_write=1,can_manage=1 WHERE credential_id='human' AND project_id='readable'`); err != nil {
		t.Fatal(err)
	}
	app := list()
	if app["can_disconnect"] != true {
		t.Fatalf("management gained after sign-in not honoured: %v", app)
	}
	r := httptest.NewRequest(http.MethodDelete, "https://fc.test/api/v1/oauth/apps/"+app["id"].(string), nil)
	r.Header.Set("Origin", origin)
	r.AddCookie(f.cookie)
	if w := f.do(r); w.Code != 200 {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body.String())
	}
}
