package mergegate

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// CheckName is the stable GitHub required status context.
const CheckName = reviewprovider.MergeGateContext

const (
	githubOrigin         = "https://api.github.com"
	githubCallTimeout    = 5 * time.Second
	githubBodyLimit      = 4 << 20
	maxUnknownWrites     = 128
	githubStatusPageSize = 100
	githubStatusMaxPages = 10
)

// Check describes the desired state of an owned status on a specific Git commit.
// An empty conclusion is pending. OnlyExisting permits revocation without
// creating a status on a commit where FireController has never reported one.
type Check struct {
	SHA          string
	ExternalID   string
	Conclusion   string
	Summary      string
	OnlyExisting bool
}

type installationCredential struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	repository string
}

// GitHubApp publishes one commit status context using a GitHub App installation.
type GitHubApp struct {
	appID, installationID int64
	key                   *rsa.PrivateKey
	client                *http.Client
	now                   func() time.Time

	// The slot serializes each read and publish sequence. Unknown writes are
	// held until the owned status is read back rather than repeated blindly.
	slot          chan struct{}
	credential    installationCredential
	actor         statusCreator
	unknownWrites map[string]statusPayload
}

// NewGitHubApp accepts a GitHub App RSA private key in PKCS#1 or PKCS#8 PEM.
// The optional client supplies a transport and timeout. Requests always use
// the GitHub API origin and never follow redirects.
func NewGitHubApp(appID, installationID int64, privateKeyPEM []byte, client *http.Client) (*GitHubApp, error) {
	if appID <= 0 || installationID <= 0 {
		return nil, errors.New("GitHub App and installation IDs must be positive")
	}
	key, err := githubAppKey(privateKeyPEM)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	ownedClient := http.Client{Transport: client.Transport, Timeout: client.Timeout}
	if ownedClient.Timeout <= 0 || ownedClient.Timeout > githubCallTimeout {
		ownedClient.Timeout = githubCallTimeout
	}
	ownedClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &GitHubApp{
		appID:          appID,
		installationID: installationID,
		key:            key,
		client:         &ownedClient,
		now:            time.Now,
		slot:           make(chan struct{}, 1),
		unknownWrites:  make(map[string]statusPayload),
	}, nil
}

func githubAppKey(data []byte) (*rsa.PrivateKey, error) {
	invalid := errors.New("GitHub App requires a valid RSA private key of at least 2048 bits")
	if len(data) > 64<<10 {
		return nil, invalid
	}
	data = bytes.TrimSpace(data)
	block, rest := pem.Decode(data)
	if block == nil || !bytes.HasPrefix(data, []byte("-----BEGIN ")) || len(bytes.TrimSpace(rest)) != 0 || len(block.Headers) != 0 {
		return nil, invalid
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 || key.Validate() != nil {
		return nil, invalid
	}
	return key, nil
}

// Publish reconciles the latest commit status for a stable claim on a SHA.
// GitHub records each change as a new status. Identical states are reused.
func (a *GitHubApp) Publish(ctx context.Context, repo string, check Check) error {
	if !validGitHubRepository(repo) || !validGitHubCheck(check) {
		return errors.New("invalid GitHub merge gate publication")
	}
	repo = strings.ToLower(repo)
	select {
	case a.slot <- struct{}{}:
		defer func() { <-a.slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.installationToken(ctx, repo); err != nil {
		return err
	}
	if err := a.appActor(ctx); err != nil {
		return err
	}
	key := repo + "/" + check.SHA
	desired := githubStatusPayload(repo, check)
	endpoint := "/repos/" + repo
	current, err := a.latestStatus(ctx, endpoint, check.SHA)
	if err != nil {
		return err
	}
	if current.ID != 0 && !a.ownsStatus(current, desired) {
		// A former synthetic comparison may later appear as a PR head. Its
		// already-revoked App status supplies the same blocking fallback.
		if check.Conclusion != "success" && strings.HasPrefix(check.ExternalID, "fc-head-v1:") &&
			current.Creator == a.actor && current.Context == desired.Context && current.State == "failure" {
			return nil
		}
		return errors.New("GitHub merge gate context is owned by a different status claim")
	}
	if unknown, ok := a.unknownWrites[key]; ok {
		if current.ID == 0 || current.statusPayload != unknown {
			// Repeating a blocking state after a fresh ownership read is safe.
			// Repeating or proceeding past an unconfirmed success is not.
			if unknown.State == "success" || desired.State == "success" {
				return errors.New("GitHub merge gate status publication is still unconfirmed")
			}
		}
		delete(a.unknownWrites, key)
	}
	if current.ID == 0 && check.OnlyExisting || current.statusPayload == desired {
		return nil
	}
	if len(a.unknownWrites) >= maxUnknownWrites {
		return errors.New("too many unconfirmed GitHub merge gate status publications")
	}
	return a.postStatus(ctx, endpoint, key, check.SHA, desired)
}

func validGitHubRepository(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return false
	}
	for _, part := range [...]string{owner, name} {
		if part == "" || len(part) > 100 || part == "." || part == ".." {
			return false
		}
		for i := range len(part) {
			c := part[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validGitHubCheck(check Check) bool {
	if len(check.SHA) != 40 || len(check.ExternalID) == 0 || len(check.ExternalID) > 255 ||
		len(check.Summary) == 0 || len(check.Summary) > 64<<10 || !utf8.ValidString(check.Summary) {
		return false
	}
	for i := range len(check.SHA) {
		c := check.SHA[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	for i := range len(check.ExternalID) {
		c := check.ExternalID[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return check.Conclusion == "" || check.Conclusion == "success" || check.Conclusion == "failure"
}

func (a *GitHubApp) installationToken(ctx context.Context, repo string) error {
	now := a.now()
	if a.credential.repository == repo && a.credential.ExpiresAt.After(now.Add(time.Minute)) {
		return nil
	}
	jwt, err := a.appJWT(now)
	if err != nil {
		return err
	}
	_, name, _ := strings.Cut(repo, "/")
	input := struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{[]string{name}, map[string]string{"statuses": "write"}}
	var credential installationCredential
	path := "/app/installations/" + strconv.FormatInt(a.installationID, 10) + "/access_tokens"
	_, _, err = a.request(ctx, http.MethodPost, path, jwt, input, &credential, http.StatusCreated)
	if err != nil {
		return err
	}
	if len(credential.Token) == 0 || len(credential.Token) > 4096 || !credential.ExpiresAt.After(a.now()) || credential.ExpiresAt.After(now.Add(65*time.Minute)) {
		return errors.New("invalid GitHub installation token response")
	}
	for i := range len(credential.Token) {
		if credential.Token[i] < 0x21 || credential.Token[i] > 0x7e {
			return errors.New("invalid GitHub installation token response")
		}
	}
	credential.repository = repo
	a.credential = credential
	return nil
}

func (a *GitHubApp) appJWT(now time.Time) (string, error) {
	claims := struct {
		IssuedAt  int64  `json:"iat"`
		ExpiresAt int64  `json:"exp"`
		Issuer    string `json:"iss"`
	}{now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix(), strconv.FormatInt(a.appID, 10)}
	encodedClaims, err := json.Marshal(claims)
	if err != nil {
		return "", errors.New("cannot encode GitHub App authentication")
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(encodedClaims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(nil, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", errors.New("cannot sign GitHub App authentication")
	}
	return unsigned + "." + encode(signature), nil
}

type statusCreator struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

type statusPayload struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
}

type githubStatus struct {
	statusPayload
	ID      int64         `json:"id"`
	Creator statusCreator `json:"creator"`
}

func (a *GitHubApp) appActor(ctx context.Context) error {
	if a.actor.ID != 0 {
		return nil
	}
	jwt, err := a.appJWT(a.now())
	if err != nil {
		return err
	}
	var app struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}
	_, _, err = a.request(ctx, http.MethodGet, "/app", jwt, nil, &app, http.StatusOK)
	if err != nil {
		return err
	}
	if app.ID != a.appID || !validGitHubAppSlug(app.Slug) {
		return errors.New("GitHub merge gate App identity could not be verified")
	}
	login := app.Slug + "[bot]"
	var actor statusCreator
	_, _, err = a.appRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(login), nil, &actor, http.StatusOK)
	if err != nil {
		return err
	}
	if actor.ID <= 0 || actor.Type != "Bot" || actor.Login != login {
		return errors.New("GitHub merge gate App bot identity could not be verified")
	}
	a.actor = actor
	return nil
}

func validGitHubAppSlug(slug string) bool {
	if len(slug) == 0 || len(slug) > 100 {
		return false
	}
	for i := range len(slug) {
		c := slug[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func (a *GitHubApp) latestStatus(ctx context.Context, endpoint, sha string) (githubStatus, error) {
	// GitHub orders the history newest first, including statuses superseded
	// within the same context. The combined endpoint omits creator identity.
	seen := make(map[int64]struct{})
	for page := 1; page <= githubStatusMaxPages; page++ {
		var statuses []githubStatus
		query := "?per_page=" + strconv.Itoa(githubStatusPageSize) + "&page=" + strconv.Itoa(page)
		_, headers, err := a.appRequest(ctx, http.MethodGet, endpoint+"/commits/"+sha+"/statuses"+query, nil, &statuses, http.StatusOK)
		if err != nil {
			return githubStatus{}, err
		}
		if statuses == nil || len(statuses) > githubStatusPageSize {
			return githubStatus{}, errors.New("GitHub merge gate status inventory is invalid")
		}
		for _, status := range statuses {
			if _, repeated := seen[status.ID]; repeated || status.ID <= 0 || status.Context == "" {
				return githubStatus{}, errors.New("GitHub merge gate status inventory is invalid")
			}
			seen[status.ID] = struct{}{}
			if strings.EqualFold(CheckName, status.Context) {
				switch status.State {
				case "error", "failure", "pending", "success":
				default:
					return githubStatus{}, errors.New("GitHub merge gate status inventory is invalid")
				}
				return status, nil
			}
		}
		hasNextPage := strings.Contains(strings.Join(headers.Values("Link"), ","), `rel="next"`)
		if len(statuses) < githubStatusPageSize && !hasNextPage {
			return githubStatus{}, nil
		}
	}
	return githubStatus{}, errors.New("GitHub merge gate status inventory exceeds inspection budget")
}

func (a *GitHubApp) ownsStatus(current githubStatus, desired statusPayload) bool {
	return current.ID > 0 && current.Creator == a.actor && current.Context == desired.Context &&
		current.TargetURL == desired.TargetURL
}

func githubStatusPayload(repo string, check Check) statusPayload {
	state := check.Conclusion
	if state == "" {
		state = "pending"
	}
	identity := sha256.Sum256([]byte(check.ExternalID))
	summary := strings.Join(strings.Fields(check.Summary), " ")
	for len(summary) > 140 {
		_, size := utf8.DecodeLastRuneInString(summary)
		summary = summary[:len(summary)-size]
	}
	return statusPayload{
		Context:     CheckName,
		State:       state,
		Description: summary,
		TargetURL:   "https://github.com/" + repo + "/commit/" + check.SHA + "#firecontroller-" + hex.EncodeToString(identity[:]),
	}
}

func (a *GitHubApp) postStatus(ctx context.Context, endpoint, key, sha string, desired statusPayload) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var status githubStatus
	a.unknownWrites[key] = desired
	code, _, err := a.appRequest(ctx, http.MethodPost, endpoint+"/statuses/"+sha, desired, &status, http.StatusCreated)
	if err == nil && a.ownsStatus(status, desired) && status.statusPayload == desired {
		delete(a.unknownWrites, key)
		return nil
	}
	if code >= 400 && code < 500 && code != http.StatusRequestTimeout {
		delete(a.unknownWrites, key)
		return err
	}
	// A lost response or provider-side fault does not establish that the
	// status was rejected. Recover by reading, never by repeating the POST.
	if ctx.Err() == nil && a.credential.Token != "" {
		recovered, lookupErr := a.latestStatus(ctx, endpoint, sha)
		if lookupErr == nil && a.ownsStatus(recovered, desired) && recovered.statusPayload == desired {
			delete(a.unknownWrites, key)
			return nil
		}
	}
	return errors.New("GitHub merge gate status publication is unconfirmed")
}

func (a *GitHubApp) appRequest(ctx context.Context, method, path string, input, output any, expectedStatus int) (int, http.Header, error) {
	status, headers, err := a.request(ctx, method, path, a.credential.Token, input, output, expectedStatus)
	if status == http.StatusUnauthorized {
		a.credential = installationCredential{}
	}
	return status, headers, err
}

func (a *GitHubApp) request(ctx context.Context, method, path, bearer string, input, output any, expectedStatus int) (int, http.Header, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return 0, nil, errors.New("cannot encode GitHub merge gate request")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, githubOrigin+path, body)
	if err != nil {
		return 0, nil, errors.New("cannot build GitHub merge gate request")
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := a.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, errors.New("GitHub merge gate request did not complete")
	}
	defer response.Body.Close()
	if response.StatusCode != expectedStatus {
		return response.StatusCode, nil, fmt.Errorf("GitHub merge gate API returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, githubBodyLimit+1))
	if err != nil || len(data) > githubBodyLimit || json.Unmarshal(data, output) != nil {
		return response.StatusCode, nil, errors.New("invalid GitHub merge gate response")
	}
	return response.StatusCode, response.Header, nil
}
