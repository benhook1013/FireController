package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// OAuth for remote MCP issues ordinary worker-bound connector credentials. A
// consented grant owns one connector credential whose raw secret is never
// revealed; short-lived access tokens resolve to that credential, so every
// existing connector check, `fc credentials revoke` and audit event applies.

const (
	OAuthAccessPrefix  = "fco_at_"
	OAuthRefreshPrefix = "fco_rt_"
	OAuthAccessTTL     = time.Hour
	OAuthRefreshTTL    = 90 * 24 * time.Hour
	// A refresh retried after a lost response may reuse its predecessor briefly.
	oauthRefreshGrace = 2 * time.Minute
	oauthClientLimit  = 200
	oauthHashMarker   = "oauth:"
)

func OAuthSchemaSQL() []string {
	return []string{
		`CREATE TABLE oauth_clients(client_id TEXT PRIMARY KEY,secret_sha256 TEXT NOT NULL,auth_method TEXT NOT NULL CHECK(auth_method IN('none','client_secret_post','client_secret_basic')),client_name TEXT NOT NULL,redirect_uris_json TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE oauth_grants(id TEXT PRIMARY KEY,client_id TEXT NOT NULL REFERENCES oauth_clients(client_id),credential_id TEXT NOT NULL UNIQUE REFERENCES credentials(id),refresh_sha256 TEXT NOT NULL UNIQUE,previous_refresh_sha256 TEXT NOT NULL,rotated_at TEXT NOT NULL,refresh_expires_at TEXT NOT NULL,created_at TEXT NOT NULL,last_used_at TEXT NOT NULL,revoked INTEGER NOT NULL CHECK(revoked IN(0,1)))`,
		`CREATE INDEX oauth_grants_previous ON oauth_grants(previous_refresh_sha256)`,
		`CREATE TABLE oauth_access_tokens(token_sha256 TEXT PRIMARY KEY,grant_id TEXT NOT NULL REFERENCES oauth_grants(id),expires_at TEXT NOT NULL)`,
		`CREATE INDEX oauth_access_expiry ON oauth_access_tokens(expires_at)`,
	}
}

// EnsureOAuthSchema installs the OAuth tables used by remote MCP sign-in.
func (s *Store) EnsureOAuthSchema(ctx context.Context) error {
	return s.EnsureSchema(ctx, "oauth", OAuthSchemaSQL())
}

// bearerHash keeps static credentials on their unchanged digest lookup and
// marks OAuth access tokens so only they consult the OAuth tables.
func bearerHash(token string) string {
	if strings.HasPrefix(token, OAuthAccessPrefix) {
		return oauthHashMarker + tokenHash(token)
	}
	return tokenHash(token)
}

// credentialMatch selects the credential row c for a bearer digest.
func credentialMatch(hash string) (string, []any) {
	if digest, ok := strings.CutPrefix(hash, oauthHashMarker); ok {
		return `c.id=(SELECT g.credential_id FROM oauth_access_tokens a JOIN oauth_grants g ON g.id=a.grant_id
			WHERE a.token_sha256=? AND a.expires_at>? AND g.revoked=0)`, []any{digest, ReceiptTimestamp(time.Now())}
	}
	return "c.token_sha256=?", []any{hash}
}

func oauthSecret(prefix string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", Fail("internal_error", "Secure randomness is unavailable.", 500)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// OAuthClient is a dynamically registered client. Its name is self-asserted.
type OAuthClient struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"client_name"`
	AuthMethod   string   `json:"token_endpoint_auth_method"`
	RedirectURIs []string `json:"redirect_uris"`
	CreatedAt    string   `json:"-"`
	secretHash   string
}

// RegisterOAuthClient stores an already validated registration. When the
// bounded table is full, it drops the oldest clients that hold no grant.
func (s *Store) RegisterOAuthClient(ctx context.Context, name, method string, redirects []string) (OAuthClient, string, error) {
	id, err := oauthSecret("fcoc_")
	if err != nil {
		return OAuthClient{}, "", err
	}
	secret, digest := "", ""
	if method != "none" {
		if secret, err = oauthSecret("fco_cs_"); err != nil {
			return OAuthClient{}, "", err
		}
		digest = tokenHash(secret)
	}
	uris, err := json.Marshal(redirects)
	if err != nil {
		return OAuthClient{}, "", err
	}
	now := ReceiptTimestamp(time.Now())
	err = s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&count); err != nil {
			return err
		}
		if count >= oauthClientLimit {
			if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE client_id IN(SELECT c.client_id FROM oauth_clients c
				WHERE NOT EXISTS(SELECT 1 FROM oauth_grants g WHERE g.client_id=c.client_id) ORDER BY c.created_at LIMIT ?)`, count-oauthClientLimit+1); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&count); err != nil {
				return err
			}
			if count >= oauthClientLimit {
				return Fail("overloaded", "Client registration is temporarily unavailable.", 503)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO oauth_clients(client_id,secret_sha256,auth_method,client_name,redirect_uris_json,created_at) VALUES(?,?,?,?,?,?)`, id, digest, method, name, string(uris), now)
		return err
	})
	if err != nil {
		return OAuthClient{}, "", err
	}
	return OAuthClient{ID: id, Name: name, AuthMethod: method, RedirectURIs: redirects, CreatedAt: now}, secret, nil
}

// LookupOAuthClient reads one registered client; unknown IDs are not found.
func (s *Store) LookupOAuthClient(ctx context.Context, id string) (OAuthClient, error) {
	if len(id) > 128 {
		return OAuthClient{}, Fail("not_found", "The client is not registered.", 404)
	}
	var client OAuthClient
	var uris string
	err := s.db.QueryRowContext(ctx, `SELECT client_id,client_name,auth_method,redirect_uris_json,created_at,secret_sha256 FROM oauth_clients WHERE client_id=?`, id).
		Scan(&client.ID, &client.Name, &client.AuthMethod, &uris, &client.CreatedAt, &client.secretHash)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClient{}, Fail("not_found", "The client is not registered.", 404)
	}
	if err != nil {
		return OAuthClient{}, storageError(err)
	}
	if json.Unmarshal([]byte(uris), &client.RedirectURIs) != nil {
		return OAuthClient{}, Fail("internal_error", "The client registration is unreadable.", 500)
	}
	return client, nil
}

// CheckSecret compares a presented client secret in constant time.
func (c OAuthClient) CheckSecret(secret string) bool {
	if c.secretHash == "" || secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tokenHash(secret)), []byte(c.secretHash)) == 1
}

// OAuthWorker and OAuthProject describe what the signed-in browser may grant.
type OAuthWorker struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type OAuthProject struct {
	ID      string        `json:"id"`
	Handle  string        `json:"handle"`
	Name    string        `json:"name"`
	Workers []OAuthWorker `json:"workers"`
}

// OAuthSelection is one consented project binding: the login may act as
// WorkerID and every AdditionalWorkerIDs worker, all equal. With several, each
// call names its acting worker.
type OAuthSelection struct {
	ProjectID           string   `json:"project_id"`
	WorkerID            string   `json:"worker_id"`
	AdditionalWorkerIDs []string `json:"additional_worker_ids,omitempty"`
	Write               bool     `json:"write"`
}

// OAuthApprover is the browser sign-in that consented. It retains only the
// credential digest, so issuance can recheck current authority.
type OAuthApprover struct {
	principal, credentialHash string
}

func (a OAuthApprover) scope(s *Store, project string) Scope {
	return Scope{PrincipalID: a.principal, ProjectID: project, tokenHash: a.credentialHash, instanceID: s.instanceID}
}

// OAuthConsentProjects lists projects the browser sign-in manages: the login
// must hold a management ceiling and its credential current management grant.
func (s *Store) OAuthConsentProjects(r *http.Request) (OAuthApprover, []OAuthProject, error) {
	return s.oauthManagedProjects(r, false)
}

// oauthAppProjects lists projects the signed-in credential manages now. The
// Connected apps page uses it instead of the frozen sign-in ceiling: it only
// shows, narrows or revokes grants, so a project the credential came to manage
// after signing in must not leave its grants stuck as "not managed".
func (s *Store) oauthAppProjects(r *http.Request) (OAuthApprover, []OAuthProject, error) {
	return s.oauthManagedProjects(r, true)
}

func (s *Store) oauthManagedProjects(r *http.Request, current bool) (OAuthApprover, []OAuthProject, error) {
	login, err := s.CurrentBrowserLogin(r)
	if err != nil {
		return OAuthApprover{}, nil, err
	}
	approver := OAuthApprover{principal: login.scope.PrincipalID, credentialHash: login.claims.CredentialHash}
	var projects []OAuthProject
	err = s.Read(r.Context(), login.scope, func(ctx context.Context, tx *sql.Tx) error {
		var candidates []string
		if current {
			rows, err := tx.QueryContext(ctx, `SELECT p.id FROM projects p JOIN credentials c ON c.token_sha256=?
				WHERE c.revoked=0 AND NOT EXISTS(SELECT 1 FROM connector_credentials b WHERE b.credential_id=c.id)
				AND (c.is_admin=1 OR EXISTS(SELECT 1 FROM grants g WHERE g.credential_id=c.id AND g.project_id=p.id AND g.can_manage=1))
				ORDER BY p.id LIMIT 200`, approver.credentialHash)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		} else {
			grants, err := s.loginGrants(ctx, tx, login)
			if err != nil {
				return err
			}
			for _, grant := range grants {
				if grant.presentation {
					candidates = append(candidates, grant.id)
				}
			}
		}
		for _, id := range candidates {
			if err := s.authorize(ctx, tx, approver.scope(s, id), "admin"); err != nil {
				var e *Error
				if errors.As(err, &e) && e.Status < 500 {
					continue
				}
				return err
			}
			project := OAuthProject{ID: id, Workers: []OAuthWorker{}}
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(h.handle,p.id),p.name FROM projects p LEFT JOIN project_handles h ON h.project_id=p.id WHERE p.id=?`, id).Scan(&project.Handle, &project.Name); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, `SELECT w.id,w.name FROM workers w WHERE w.project_id=?
				AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id) ORDER BY w.name,w.id LIMIT 200`, id)
			if err != nil {
				return err
			}
			for rows.Next() {
				var worker OAuthWorker
				if err := rows.Scan(&worker.ID, &worker.Name); err != nil {
					rows.Close()
					return err
				}
				project.Workers = append(project.Workers, worker)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			projects = append(projects, project)
		}
		return nil
	})
	if err != nil {
		return OAuthApprover{}, nil, err
	}
	return approver, projects, nil
}

// CheckOAuthSelections validates consented bindings against the offered set.
func CheckOAuthSelections(projects []OAuthProject, selections []OAuthSelection) error {
	invalid := Fail("validation_failed", "Select one to sixteen distinct projects, each with an active worker.", 400)
	if len(selections) == 0 || len(selections) > MaxConnectorProjects {
		return invalid
	}
	seen := map[string]bool{}
	for _, selection := range selections {
		index := slices.IndexFunc(projects, func(p OAuthProject) bool { return p.ID == selection.ProjectID })
		if seen[selection.ProjectID] || index < 0 || len(selection.AdditionalWorkerIDs) >= MaxConnectorWorkers {
			return invalid
		}
		if selection.WorkerID == AllWorkers {
			if len(selection.AdditionalWorkerIDs) != 0 {
				return invalid
			}
			seen[selection.ProjectID] = true
			continue
		}
		chosen := map[string]bool{}
		for _, worker := range append([]string{selection.WorkerID}, selection.AdditionalWorkerIDs...) {
			if chosen[worker] || !slices.ContainsFunc(projects[index].Workers, func(w OAuthWorker) bool { return w.ID == worker }) {
				return invalid
			}
			chosen[worker] = true
		}
		seen[selection.ProjectID] = true
	}
	return nil
}

// OAuthTokens is one issued access/refresh pair.
type OAuthTokens struct {
	Access, Refresh string
	ExpiresIn       int
}

func oauthTokenPair() (OAuthTokens, error) {
	access, err := oauthSecret(OAuthAccessPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	refresh, err := oauthSecret(OAuthRefreshPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	return OAuthTokens{Access: access, Refresh: refresh, ExpiresIn: int(OAuthAccessTTL.Seconds())}, nil
}

func insertOAuthAccess(ctx context.Context, tx *sql.Tx, grant, access string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_access_tokens WHERE expires_at<=?`, ReceiptTimestamp(now)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_access_tokens(token_sha256,grant_id,expires_at) VALUES(?,?,?)`, tokenHash(access), grant, ReceiptTimestamp(now.Add(OAuthAccessTTL)))
	return err
}

// IssueOAuthGrant mints the grant's connector credential and first token pair
// after rechecking the approver's current management authority per project.
func (s *Store) IssueOAuthGrant(ctx context.Context, approver OAuthApprover, clientID string, selections []OAuthSelection) (OAuthTokens, error) {
	tokens, err := oauthTokenPair()
	if err != nil {
		return OAuthTokens{}, err
	}
	hidden, err := oauthSecret("fco_cc_")
	if err != nil {
		return OAuthTokens{}, err
	}
	now := time.Now()
	err = s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, selection := range selections {
			if err := s.authorize(ctx, tx, approver.scope(s, selection.ProjectID), "admin"); err != nil {
				return Fail("access_denied", "The approving sign-in no longer manages a selected project.", 403)
			}
		}
		id, principal := NewID("credential"), NewID("principal")
		if _, err := tx.ExecContext(ctx, `INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,0,0)`, id, principal, tokenHash(hidden)); err != nil {
			return err
		}
		for _, selection := range selections {
			if _, err := tx.ExecContext(ctx, `INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES(?,?,1,?,0)`, id, selection.ProjectID, selection.Write); err != nil {
				return err
			}
			if err := BindConnectorCredential(ctx, tx, id, selection.ProjectID, selection.WorkerID); err != nil {
				return err
			}
			for _, worker := range selection.AdditionalWorkerIDs {
				if err := BindConnectorCredential(ctx, tx, id, selection.ProjectID, worker); err != nil {
					return err
				}
			}
			permissions := []string{"read"}
			if selection.Write {
				permissions = append(permissions, "write")
			}
			event := map[string]any{"id": id, "principal_id": principal, "permissions": permissions, "connector_worker_id": selection.WorkerID, "connector_additional_worker_ids": selection.AdditionalWorkerIDs, "oauth_client_id": clientID}
			if err := AppendEvent(ctx, tx, approver.scope(s, selection.ProjectID), "credentials.granted", id, 1, event); err != nil {
				return err
			}
		}
		grant, stamp := NewID("oauth_grant"), ReceiptTimestamp(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants(id,client_id,credential_id,refresh_sha256,previous_refresh_sha256,rotated_at,refresh_expires_at,created_at,last_used_at,revoked) VALUES(?,?,?,?,'',?,?,?,?,0)`,
			grant, clientID, id, tokenHash(tokens.Refresh), stamp, ReceiptTimestamp(now.Add(OAuthRefreshTTL)), stamp, stamp); err != nil {
			return err
		}
		return insertOAuthAccess(ctx, tx, grant, tokens.Access, now)
	})
	if err != nil {
		return OAuthTokens{}, err
	}
	return tokens, nil
}

var errOAuthGrant = Fail("invalid_grant", "The refresh token is invalid, expired or revoked.", 400)

// RefreshOAuthGrant rotates a refresh token. Its immediate predecessor stays
// usable for a short grace period after rotation so a lost response can be
// retried; any later reuse is treated as theft and revokes the whole grant.
func (s *Store) RefreshOAuthGrant(ctx context.Context, clientID, refresh string) (OAuthTokens, error) {
	if !strings.HasPrefix(refresh, OAuthRefreshPrefix) || len(refresh) > 128 {
		return OAuthTokens{}, errOAuthGrant
	}
	tokens, err := oauthTokenPair()
	if err != nil {
		return OAuthTokens{}, err
	}
	digest, now := tokenHash(refresh), time.Now()
	reused := false
	err = s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var grant, client, credential, current, rotated, expires string
		var revoked bool
		err := tx.QueryRowContext(ctx, `SELECT g.id,g.client_id,g.credential_id,g.refresh_sha256,g.rotated_at,g.refresh_expires_at,g.revoked OR c.revoked
			FROM oauth_grants g JOIN credentials c ON c.id=g.credential_id WHERE g.refresh_sha256=? OR (g.previous_refresh_sha256=? AND g.previous_refresh_sha256<>'')`, digest, digest).
			Scan(&grant, &client, &credential, &current, &rotated, &expires, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return errOAuthGrant
		}
		if err != nil {
			return err
		}
		if client != clientID || revoked || expires <= ReceiptTimestamp(now) {
			return errOAuthGrant
		}
		if current != digest && rotated <= ReceiptTimestamp(now.Add(-oauthRefreshGrace)) {
			reused = true
			return s.revokeOAuthGrant(ctx, tx, grant, credential)
		}
		stamp := ReceiptTimestamp(now)
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET refresh_sha256=?,previous_refresh_sha256=?,rotated_at=?,refresh_expires_at=?,last_used_at=? WHERE id=?`,
			tokenHash(tokens.Refresh), current, stamp, ReceiptTimestamp(now.Add(OAuthRefreshTTL)), stamp, grant); err != nil {
			return err
		}
		return insertOAuthAccess(ctx, tx, grant, tokens.Access, now)
	})
	if err == nil && reused {
		err = errOAuthGrant
	}
	if err != nil {
		return OAuthTokens{}, err
	}
	return tokens, nil
}

// revokeOAuthGrant ends a grant, its tokens and its connector credential.
func (s *Store) revokeOAuthGrant(ctx context.Context, tx *sql.Tx, grant, credential string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked=1 WHERE id=?`, grant); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_access_tokens WHERE grant_id=?`, grant); err != nil {
		return err
	}
	var principal string
	var already bool
	if err := tx.QueryRowContext(ctx, `SELECT principal_id,revoked FROM credentials WHERE id=?`, credential).Scan(&principal, &already); err != nil {
		return err
	}
	if already {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE grants SET can_read=0,can_write=0,can_manage=0 WHERE credential_id=?`, credential); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked=1 WHERE id=?`, credential); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_id FROM connector_credentials WHERE credential_id=? ORDER BY project_id`, credential)
	if err != nil {
		return err
	}
	var projects []string
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			rows.Close()
			return err
		}
		projects = append(projects, project)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, project := range projects {
		if err := AppendEvent(ctx, tx, Scope{ProjectID: project, PrincipalID: principal}, "credentials.revoked", credential, 1, map[string]string{"id": credential}); err != nil {
			return err
		}
	}
	return nil
}

// RevokeOAuthToken implements RFC 7009 for one client. A refresh token ends the
// whole grant; an access token ends only itself. Unknown tokens are ignored.
func (s *Store) RevokeOAuthToken(ctx context.Context, clientID, token string) error {
	if len(token) > 128 {
		return nil
	}
	digest := tokenHash(token)
	return s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var grant, credential string
		err := tx.QueryRowContext(ctx, `SELECT id,credential_id FROM oauth_grants WHERE client_id=? AND (refresh_sha256=? OR previous_refresh_sha256=?)`, clientID, digest, digest).Scan(&grant, &credential)
		if err == nil {
			return s.revokeOAuthGrant(ctx, tx, grant, credential)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM oauth_access_tokens WHERE token_sha256=? AND grant_id IN(SELECT id FROM oauth_grants WHERE client_id=?)`, digest, clientID)
		return err
	})
}

// OAuthApp is one active consented grant as the Connected apps page shows it.
type OAuthApp struct {
	ID            string            `json:"id"`
	ClientName    string            `json:"client_name"`
	RedirectHost  string            `json:"redirect_host"`
	CreatedAt     string            `json:"created_at"`
	LastUsedAt    string            `json:"last_used_at"`
	Projects      []OAuthAppProject `json:"projects"`
	CanDisconnect bool              `json:"can_disconnect"`
	credential    string
}

type OAuthAppProject struct {
	ProjectID string `json:"project_id"`
	Handle    string `json:"handle"`
	Name      string `json:"name"`
	// AllWorkers means every active worker, including later ones; WorkerIDs
	// and WorkerNames then are empty.
	AllWorkers  bool     `json:"all_workers"`
	WorkerIDs   []string `json:"worker_ids"`
	WorkerNames []string `json:"worker_names"`
	Access      string   `json:"access"`
	// AvailableWorkers are the project's active workers, for changing the
	// grant; set only for projects the browser sign-in manages.
	AvailableWorkers []OAuthWorker `json:"available_workers,omitempty"`
}

func oauthRedirectHost(uris string) string {
	var list []string
	if json.Unmarshal([]byte(uris), &list) != nil || len(list) == 0 {
		return ""
	}
	u, err := url.Parse(list[0])
	if err != nil {
		return ""
	}
	if u.Host == "" {
		return u.Scheme + ":"
	}
	return u.Host
}

func oauthTime(stamp string) string {
	t, err := time.Parse("2006-01-02T15:04:05.000000000Z", stamp)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// ListOAuthApps lists active grants bound to any project the browser sign-in
// manages. Disconnect requires managing every project the grant covers.
func (s *Store) ListOAuthApps(r *http.Request) ([]OAuthApp, error) {
	_, managed, err := s.oauthAppProjects(r)
	if err != nil {
		return nil, err
	}
	manages := map[string]bool{}
	for _, project := range managed {
		manages[project.ID] = true
	}
	apps := []OAuthApp{}
	if len(manages) == 0 {
		return apps, nil
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT g.id,c.client_name,c.redirect_uris_json,g.created_at,g.last_used_at,g.credential_id,
		b.project_id,COALESCE(h.handle,p.id),p.name,b.worker_id,COALESCE(w.name,b.worker_id),gr.can_write
		FROM oauth_grants g JOIN oauth_clients c ON c.client_id=g.client_id
		JOIN credentials cr ON cr.id=g.credential_id AND cr.revoked=0
		JOIN connector_credentials b ON b.credential_id=g.credential_id
		JOIN grants gr ON gr.credential_id=b.credential_id AND gr.project_id=b.project_id
		JOIN projects p ON p.id=b.project_id LEFT JOIN project_handles h ON h.project_id=p.id
		LEFT JOIN workers w ON w.project_id=b.project_id AND w.id=b.worker_id
		WHERE g.revoked=0 AND g.refresh_expires_at>? ORDER BY g.created_at DESC,g.id,b.project_id,w.name,w.id LIMIT 2000`, ReceiptTimestamp(time.Now()))
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	index := map[string]int{}
	var all []OAuthApp
	for rows.Next() {
		var app OAuthApp
		var uris, workerID, workerName string
		var project OAuthAppProject
		var write bool
		if err := rows.Scan(&app.ID, &app.ClientName, &uris, &app.CreatedAt, &app.LastUsedAt, &app.credential, &project.ProjectID, &project.Handle, &project.Name, &workerID, &workerName, &write); err != nil {
			return nil, storageError(err)
		}
		project.Access = "read"
		if write {
			project.Access = "write"
		}
		i, ok := index[app.ID]
		if !ok {
			app.RedirectHost = oauthRedirectHost(uris)
			app.CreatedAt, app.LastUsedAt = oauthTime(app.CreatedAt), oauthTime(app.LastUsedAt)
			all = append(all, app)
			i = len(all) - 1
			index[app.ID] = i
		}
		if n := len(all[i].Projects); n == 0 || all[i].Projects[n-1].ProjectID != project.ProjectID {
			project.WorkerIDs, project.WorkerNames = []string{}, []string{}
			all[i].Projects = append(all[i].Projects, project)
		}
		last := &all[i].Projects[len(all[i].Projects)-1]
		if workerID == AllWorkers {
			last.AllWorkers = true
			continue
		}
		last.WorkerIDs = append(last.WorkerIDs, workerID)
		last.WorkerNames = append(last.WorkerNames, workerName)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	offered := map[string][]OAuthWorker{}
	for _, project := range managed {
		offered[project.ID] = project.Workers
	}
	for i := range all {
		for j := range all[i].Projects {
			all[i].Projects[j].AvailableWorkers = offered[all[i].Projects[j].ProjectID]
		}
	}
	for _, app := range all {
		visible, every := false, true
		for _, project := range app.Projects {
			visible = visible || manages[project.ProjectID]
			every = every && manages[project.ProjectID]
		}
		if visible {
			app.CanDisconnect = every
			apps = append(apps, app)
		}
	}
	return apps, nil
}

// DisconnectOAuthApp revokes a grant the browser sign-in may disconnect.
func (s *Store) DisconnectOAuthApp(r *http.Request, id string) error {
	if err := BrowserSessionOrigin(r, true); err != nil {
		return err
	}
	apps, err := s.ListOAuthApps(r)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(apps, func(app OAuthApp) bool { return app.ID == id })
	if index < 0 || !apps[index].CanDisconnect {
		return Fail("not_found", "This connected app is unavailable.", 404)
	}
	return s.BackgroundWrite(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return s.revokeOAuthGrant(ctx, tx, id, apps[index].credential)
	})
}

// ChangeOAuthAppWorkers replaces which workers a connected app may act as in
// one project: every active worker including later ones (all), or the listed
// workers. The browser sign-in must manage that project. Other projects,
// permissions and tokens are unchanged.
func (s *Store) ChangeOAuthAppWorkers(r *http.Request, id, project string, all bool, workers []string) error {
	if err := BrowserSessionOrigin(r, true); err != nil {
		return err
	}
	_, managed, err := s.oauthAppProjects(r)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(managed, func(p OAuthProject) bool { return p.ID == project })
	if index < 0 {
		return Fail("not_found", "This connected app is unavailable.", 404)
	}
	if all {
		workers = []string{AllWorkers}
	} else {
		if len(workers) == 0 || len(workers) > MaxConnectorWorkers {
			return Fail("validation_failed", "Choose all workers or one to sixteen workers.", 400)
		}
		seen := map[string]bool{}
		for _, worker := range workers {
			if seen[worker] || !slices.ContainsFunc(managed[index].Workers, func(w OAuthWorker) bool { return w.ID == worker }) {
				return Fail("validation_failed", "Choose distinct active workers of this project.", 400)
			}
			seen[worker] = true
		}
	}
	apps, err := s.ListOAuthApps(r)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(apps, func(app OAuthApp) bool { return app.ID == id })
	if at < 0 || !slices.ContainsFunc(apps[at].Projects, func(p OAuthAppProject) bool { return p.ProjectID == project }) {
		return Fail("not_found", "This connected app is unavailable.", 404)
	}
	approver, _, err := s.oauthAppProjects(r)
	if err != nil {
		return err
	}
	credential := apps[at].credential
	return s.BackgroundWrite(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if err := s.authorize(ctx, tx, approver.scope(s, project), "admin"); err != nil {
			return Fail("access_denied", "The signed-in user no longer manages this project.", 403)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM connector_credentials WHERE credential_id=? AND project_id=?`, credential, project); err != nil {
			return err
		}
		for _, worker := range workers {
			if err := BindConnectorCredential(ctx, tx, credential, project, worker); err != nil {
				return err
			}
		}
		return AppendEvent(ctx, tx, approver.scope(s, project), "credentials.connector_workers_changed", credential, 1, map[string]any{"id": credential, "oauth_grant_id": id, "workers": workers})
	})
}
