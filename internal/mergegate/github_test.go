package mergegate

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	githubTestToken = "fixture-installation-token"
	githubTestSHA   = "1575d50c1398d00917cbddf4020f0c52c40e4ed0"
	githubTestPath  = "/repos/owner/repo"
	githubTestMint  = "/app/installations/82/access_tokens"
)

var githubTestActor = statusCreator{ID: 83, Login: "controller-gate[bot]", Type: "Bot"}

var githubTestTime = time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC)

var githubTestKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

type githubTestTransport func(*http.Request) (*http.Response, error)

func (f githubTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type githubTestFixture struct {
	app     *GitHubApp
	now     time.Time
	mints   int
	handler githubTestTransport
}

func newGitHubTestFixture(t *testing.T, handler githubTestTransport) *githubTestFixture {
	t.Helper()
	key, err := githubTestKey()
	if err != nil {
		t.Fatal(err)
	}
	fixture := &githubTestFixture{now: githubTestTime, handler: handler}
	transport := githubTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Scheme != "https" || request.URL.Host != "api.github.com" || request.URL.User != nil {
			t.Fatalf("unexpected GitHub destination %s", request.URL)
		}
		if request.Header.Get("Accept") != "application/vnd.github+json" || request.Header.Get("X-GitHub-Api-Version") == "" {
			t.Fatal("GitHub API headers missing")
		}
		if request.URL.Path == "/app" {
			if request.Method != http.MethodGet {
				t.Fatal("expected read of authenticated app")
			}
			assertGitHubTestJWT(t, request.Header.Get("Authorization"), &key.PublicKey, fixture.now)
			return githubTestResponse(t, http.StatusOK, map[string]any{"id": 81, "slug": "controller-gate"}), nil
		}
		if request.URL.Path != githubTestMint {
			if request.Header.Get("Authorization") != "Bearer "+githubTestToken {
				t.Fatal("expected installation token")
			}
			if request.URL.Path == "/users/"+githubTestActor.Login {
				if request.Method != http.MethodGet || request.URL.EscapedPath() != "/users/controller-gate%5Bbot%5D" {
					t.Fatal("expected escaped read of app's bot account")
				}
				return githubTestResponse(t, http.StatusOK, githubTestActor), nil
			}
			return fixture.handler(request)
		}
		fixture.mints++
		if request.Method != http.MethodPost {
			t.Fatalf("wrong installation token method %s", request.Method)
		}
		assertGitHubTestJWT(t, request.Header.Get("Authorization"), &key.PublicKey, fixture.now)
		var scope map[string]any
		readGitHubTestRequest(t, request, &scope)
		want := map[string]any{
			"permissions":  map[string]any{"statuses": "write"},
			"repositories": []any{"repo"},
		}
		if !reflect.DeepEqual(scope, want) {
			t.Fatalf("installation token scope = %v", scope)
		}
		return githubTestResponse(t, http.StatusCreated, installationCredential{
			Token: githubTestToken, ExpiresAt: fixture.now.Add(time.Hour),
		}), nil
	})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	fixture.app, err = NewGitHubApp(81, 82, keyPEM, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	fixture.app.now = func() time.Time { return fixture.now }
	return fixture
}

func assertGitHubTestJWT(t *testing.T, header string, key *rsa.PublicKey, now time.Time) {
	t.Helper()
	jwt, ok := strings.CutPrefix(header, "Bearer ")
	parts := strings.Split(jwt, ".")
	if !ok || len(parts) != 3 {
		t.Fatal("missing GitHub App JWT")
	}
	decode := base64.RawURLEncoding.DecodeString
	algorithm, err := decode(parts[0])
	if err != nil || string(algorithm) != `{"alg":"RS256","typ":"JWT"}` {
		t.Fatal("bad JWT header")
	}
	claims, err := decode(parts[1])
	if err != nil {
		t.Fatal("JWT claims are not base64url")
	}
	var extracted struct {
		IssuedAt  int64  `json:"iat"`
		ExpiresAt int64  `json:"exp"`
		Issuer    string `json:"iss"`
	}
	if err := json.Unmarshal(claims, &extracted); err != nil || extracted.Issuer != "81" ||
		extracted.IssuedAt != now.Add(-time.Minute).Unix() || extracted.ExpiresAt != now.Add(9*time.Minute).Unix() {
		t.Fatal("unexpected GitHub App JWT claims")
	}
	signature, err := decode(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		t.Fatal("JWT signature did not verify")
	}
}

func githubTestResponse(t *testing.T, status int, data any) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(encoded)))}
}

func readGitHubTestRequest(t *testing.T, request *http.Request, out any) {
	t.Helper()
	defer request.Body.Close()
	if err := json.NewDecoder(request.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func githubTestStatus(check Check) githubStatus {
	return githubStatus{statusPayload: githubStatusPayload("owner/repo", check), ID: 129, Creator: githubTestActor}
}

func githubTestInventory(t *testing.T, statuses ...githubStatus) *http.Response {
	t.Helper()
	if statuses == nil {
		statuses = []githubStatus{}
	}
	return githubTestResponse(t, http.StatusOK, statuses)
}

func assertGitHubTestList(t *testing.T, request *http.Request, sha string) {
	t.Helper()
	query := request.URL.Query()
	if request.URL.Path != githubTestPath+"/commits/"+sha+"/statuses" ||
		query.Get("per_page") != "100" || query.Get("page") == "" {
		t.Fatalf("unsafe GitHub status selector %s", request.URL.RequestURI())
	}
}

func TestGitHubAppAppendsChangedStatusAndReusesIdenticalState(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-4", Summary: "Review in progress"}
	var history []githubStatus
	var calls []string
	fixture := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		calls = append(calls, request.Method)
		switch request.Method {
		case http.MethodGet:
			assertGitHubTestList(t, request, check.SHA)
			return githubTestInventory(t, history...), nil
		case http.MethodPost:
			var payload statusPayload
			readGitHubTestRequest(t, request, &payload)
			state := check.Conclusion
			if state == "" {
				state = "pending"
			}
			prefix := "https://github.com/owner/repo/commit/" + check.SHA + "#firecontroller-"
			if request.URL.Path != githubTestPath+"/statuses/"+check.SHA || payload.State != state ||
				payload.Context != CheckName || payload.Description != check.Summary ||
				!strings.HasPrefix(payload.TargetURL, prefix) || len(payload.TargetURL) != len(prefix)+64 ||
				strings.Contains(payload.TargetURL, check.ExternalID) {
				t.Fatalf("wrong status publication: %s %+v", request.URL.Path, payload)
			}
			if len(history) != 0 && payload.TargetURL != history[0].TargetURL {
				t.Fatal("status update changed the identity")
			}
			status := githubStatus{statusPayload: payload, ID: int64(len(history) + 1), Creator: githubTestActor}
			history = append([]githubStatus{status}, history...)
			return githubTestResponse(t, http.StatusCreated, status), nil
		default:
			t.Fatalf("unexpected GitHub method %s", request.Method)
			return nil, nil
		}
	})
	ctx := context.Background()
	if err := fixture.app.Publish(ctx, "Owner/Repo", check); err != nil {
		t.Fatal(err)
	}
	check.Conclusion, check.Summary = "success", "Reviewed"
	if err := fixture.app.Publish(ctx, "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	check.Conclusion, check.Summary, check.OnlyExisting = "failure", "Review no longer eligible", true
	if err := fixture.app.Publish(ctx, "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	if err := fixture.app.Publish(ctx, "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	if fixture.mints != 1 {
		t.Fatalf("published with %d token mints", fixture.mints)
	}
	fixture.now = fixture.now.Add(59 * time.Minute)
	if err := fixture.app.Publish(ctx, "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	if want := []string{"GET", "POST", "GET", "POST", "GET", "POST", "GET", "GET"}; !reflect.DeepEqual(calls, want) || fixture.mints != 2 {
		t.Fatalf("unexpected API sequence %v with %d token mints", calls, fixture.mints)
	}
}

func TestGitHubAppOnlyExistingAndConflictingIdentity(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "failure", Summary: "Superseded", OnlyExisting: true}
	for _, fixture := range []struct {
		name    string
		handler func(*testing.T) *http.Response
		wantErr bool
	}{
		{name: "absent", handler: func(t *testing.T) *http.Response { return githubTestInventory(t) }},
		{name: "different claim", wantErr: true, handler: func(t *testing.T) *http.Response {
			otherCheck := check
			otherCheck.ExternalID = "comparison-6"
			return githubTestInventory(t, githubTestStatus(otherCheck))
		}},
		{name: "different bot", wantErr: true, handler: func(t *testing.T) *http.Response {
			status := githubTestStatus(check)
			status.Creator.ID++
			return githubTestInventory(t, status, githubTestStatus(check))
		}},
		{name: "context capitalization conflict", wantErr: true, handler: func(t *testing.T) *http.Response {
			status := githubTestStatus(check)
			status.Context = strings.ToLower(status.Context)
			return githubTestInventory(t, status)
		}},
		{name: "invalid list", wantErr: true, handler: func(t *testing.T) *http.Response {
			return githubTestResponse(t, http.StatusOK, nil)
		}},
		{name: "invalid current status", wantErr: true, handler: func(t *testing.T) *http.Response {
			status := githubTestStatus(check)
			status.State = "neutral"
			return githubTestInventory(t, status)
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet {
					t.Fatalf("sent write on %s inventory", fixture.name)
				}
				return fixture.handler(t), nil
			})
			err := client.app.Publish(context.Background(), "owner/repo", check)
			if gotErr := err != nil; gotErr != fixture.wantErr {
				t.Fatalf("Publish produced %v, wantErr %v", err, fixture.wantErr)
			}
		})
	}
}

func TestGitHubAppLostStatusNeverRepostsOrOvertakes(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "success", Summary: "Reviewed"}
	visible := false
	writes := 0
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			if !visible {
				return githubTestInventory(t), nil
			}
			return githubTestInventory(t, githubTestStatus(check)), nil
		}
		writes++
		return nil, errors.New("test transport may contain sensitive diagnostics")
	})
	newState := check
	newState.Conclusion = "failure"
	for _, desired := range []Check{check, check, newState} {
		err := client.app.Publish(context.Background(), "owner/repo", desired)
		if err == nil || !strings.Contains(err.Error(), "unconfirmed") || strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("wrong ambiguous outcome: %v", err)
		}
	}
	visible = true
	if err := client.app.Publish(context.Background(), "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("sent %d writes for an unconfirmed publication", writes)
	}
}

func TestGitHubAppRequiresVerifiedStatusResponse(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "failure", Summary: "Review no longer eligible"}
	var writes int
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		status := githubTestStatus(check)
		status.State = "success"
		if request.Method == http.MethodGet {
			return githubTestInventory(t, status), nil
		}
		writes++
		return githubTestResponse(t, http.StatusCreated, status), nil
	})
	for range 2 {
		if err := client.app.Publish(context.Background(), "owner/repo", check); err == nil {
			t.Fatal("accepted a successful HTTP response that left the status passing")
		}
	}
	if writes != 2 {
		t.Fatalf("sent %d writes for an unverified publication", writes)
	}
}

func TestGitHubAppCanRetryUnconfirmedRevocation(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "failure", Summary: "Held after review changed", OnlyExisting: true}
	old := check
	old.Conclusion, old.Summary = "success", "Previously approved"
	current := githubTestStatus(old)
	var writes int
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			return githubTestInventory(t, current), nil
		}
		writes++
		if writes == 1 {
			return githubTestResponse(t, http.StatusBadGateway, nil), nil
		}
		current = githubTestStatus(check)
		return githubTestResponse(t, http.StatusCreated, current), nil
	})
	if err := client.app.Publish(t.Context(), "owner/repo", check); err == nil {
		t.Fatal("accepted an unproved revocation")
	}
	if err := client.app.Publish(t.Context(), "owner/repo", check); err != nil {
		t.Fatal(err)
	}
	if writes != 2 || current.State != "failure" {
		t.Fatalf("retry left the old approval: writes=%d state=%s", writes, current.State)
	}
}

func TestGitHubAppRevokedComparisonCanSupplyHeadFallback(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "failure", Summary: "Revoked"}
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Fatal("attempted to overwrite the revoked comparison")
		}
		return githubTestInventory(t, githubTestStatus(check)), nil
	})
	if err := client.app.Publish(t.Context(), "owner/repo", headCheck(5, githubTestSHA)); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubAppStatusReadFollowsBoundedPages(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "success", Summary: "Reviewed"}
	seen := 0
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Fatal("wrote to incomplete status inventory")
		}
		assertGitHubTestList(t, request, check.SHA)
		seen++
		if request.URL.Query().Get("page") == "1" {
			unrelated := githubTestStatus(check)
			unrelated.Context = "other status"
			unrelated.ID++
			response := githubTestInventory(t, unrelated)
			response.Header.Set("Link", `<https://example.invalid/statuses?page=2>; rel="next"`)
			return response, nil
		}
		return githubTestInventory(t, githubTestStatus(check)), nil
	})
	if err := client.app.Publish(context.Background(), "owner/repo", check); err != nil || seen != 2 {
		t.Fatalf("page-two ownership produced err %v after %d reads", err, seen)
	}
}

func TestGitHubAppValidatesSelectorsAndRefusesRedirects(t *testing.T) {
	check := Check{SHA: githubTestSHA, ExternalID: "comparison-5", Conclusion: "success", Summary: "Reviewed"}
	client := newGitHubTestFixture(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Fatalf("redirected a write")
		}
		response := githubTestResponse(t, http.StatusTemporaryRedirect, nil)
		response.Header.Set("Location", "https://example.invalid/capture")
		return response, nil
	})
	for _, repo := range []string{"owner/..", "owner/repo?path=", "owner/repo%2fother", "a/b/c", "owner/K"} {
		if err := client.app.Publish(context.Background(), repo, check); err == nil {
			t.Fatalf("accepted repository selector %q", repo)
		}
	}
	badSHA := check
	badSHA.SHA = strings.Repeat("a", 39) + "/"
	if err := client.app.Publish(context.Background(), "owner/repo", badSHA); err == nil || client.mints != 0 {
		t.Fatalf("bad SHA resulted in err %v and %d token mints", err, client.mints)
	}
	if err := client.app.Publish(context.Background(), "owner/repo", check); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("GitHub redirect result = %v", err)
	}
}
