package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

// Remote MCP event subscriptions let a hosted client (ChatGPT, a dot) be woken
// when one of its connector's workers gets attention. A subscription belongs to
// the connector credential, never to an access token, so OAuth token rotation
// keeps it. Every delivery rechecks that the credential may still act as the
// worker. See docs/remote-mcp.md#events.

const ConnectorEventsDomain = "connector_events"

func ConnectorEventsSchemaSQL() []string {
	return []string{`CREATE TABLE connector_event_subscriptions(
 id TEXT PRIMARY KEY,
 credential_id TEXT NOT NULL REFERENCES credentials(id),
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 event_name TEXT NOT NULL,
 arguments_json TEXT NOT NULL,
 callback_url TEXT NOT NULL,
 secret TEXT NOT NULL,
 previous_secret TEXT NOT NULL,
 rotated_at TEXT NOT NULL,
 expires_at TEXT NOT NULL,
 after_sequence INTEGER NOT NULL CHECK (after_sequence >= 0),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
)`,
		`CREATE INDEX connector_event_subscriptions_credential ON connector_event_subscriptions(credential_id)`,
	}
}

func (s *Store) EnsureConnectorEventsSchema(ctx context.Context) error {
	return s.EnsureSchema(ctx, ConnectorEventsDomain, ConnectorEventsSchemaSQL())
}

// ConnectorEventSubscription is one stored subscription. ExpiresAt zero means
// no expiry. After is the last project event sequence already delivered.
type ConnectorEventSubscription struct {
	ID, CredentialID, PrincipalID, ProjectID, WorkerID string
	Name, Arguments, CallbackURL                       string
	Secret, PreviousSecret                             string
	RotatedAt, ExpiresAt                               time.Time
	After                                              int64
}

// ConnectorEventTarget is the credential, project and worker an events
// request may subscribe for.
type ConnectorEventTarget struct {
	CredentialID, PrincipalID, ProjectID, WorkerID string
}

// ConnectorEventTarget resolves a project reference and optional worker for
// the presented connector bearer. With several workers the worker is required.
func (s *Store) ConnectorEventTarget(ctx context.Context, token, project, worker string) (ConnectorEventTarget, error) {
	credential, err := currentCredential(ctx, s.db, bearerHash(token))
	if err != nil {
		return ConnectorEventTarget{}, err
	}
	projectID, err := s.resolveProjectID(ctx, project, false)
	if err != nil {
		return ConnectorEventTarget{}, err
	}
	binding, err := currentConnectorAccess(ctx, s.db, credential, projectID)
	if err != nil {
		var failure *Error
		if errors.As(err, &failure) && failure.Status == http.StatusUnauthorized {
			return ConnectorEventTarget{}, Fail("forbidden", "The connector does not grant that project.", http.StatusForbidden)
		}
		return ConnectorEventTarget{}, err
	}
	if worker == "" {
		if binding.WorkerID == "" {
			return ConnectorEventTarget{}, Fail("validation_failed", "This connector acts as several workers in that project; name worker_id.", http.StatusBadRequest)
		}
		worker = binding.WorkerID
	}
	if !slices.Contains(binding.Workers, worker) {
		return ConnectorEventTarget{}, Fail("forbidden", "The connector does not grant that worker.", http.StatusForbidden)
	}
	return ConnectorEventTarget{CredentialID: credential.id, PrincipalID: credential.principal, ProjectID: projectID, WorkerID: worker}, nil
}

func eventTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, value)
}

func eventTimeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

const subscriptionColumns = `s.id,s.credential_id,c.principal_id,s.project_id,s.worker_id,s.event_name,s.arguments_json,s.callback_url,s.secret,s.previous_secret,s.rotated_at,s.expires_at,s.after_sequence`

func scanSubscription(row interface{ Scan(...any) error }) (ConnectorEventSubscription, error) {
	var sub ConnectorEventSubscription
	var rotated, expires string
	if err := row.Scan(&sub.ID, &sub.CredentialID, &sub.PrincipalID, &sub.ProjectID, &sub.WorkerID, &sub.Name, &sub.Arguments, &sub.CallbackURL, &sub.Secret, &sub.PreviousSecret, &rotated, &expires, &sub.After); err != nil {
		return sub, err
	}
	var err error
	if sub.RotatedAt, err = eventTime(rotated); err != nil {
		return sub, err
	}
	sub.ExpiresAt, err = eventTime(expires)
	return sub, err
}

// SaveConnectorEventSubscription creates or refreshes a subscription. A new
// subscription starts at the project's current event head, so it never
// delivers history. A refresh keeps the delivery position; a changed secret
// keeps the old one for signing during rotation.
func (s *Store) SaveConnectorEventSubscription(ctx context.Context, sub ConnectorEventSubscription) (ConnectorEventSubscription, error) {
	var saved ConnectorEventSubscription
	err := s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().UTC()
		current, err := scanSubscription(tx.QueryRowContext(ctx, `SELECT `+subscriptionColumns+` FROM connector_event_subscriptions s JOIN credentials c ON c.id=s.credential_id WHERE s.id=?`, sub.ID))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", sub.ProjectID).Scan(&sub.After); err != nil {
				return err
			}
			sub.PreviousSecret, sub.RotatedAt = "", now
			_, err = tx.ExecContext(ctx, `INSERT INTO connector_event_subscriptions(id,credential_id,project_id,worker_id,event_name,arguments_json,callback_url,secret,previous_secret,rotated_at,expires_at,after_sequence,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				sub.ID, sub.CredentialID, sub.ProjectID, sub.WorkerID, sub.Name, sub.Arguments, sub.CallbackURL, sub.Secret, "", eventTimeText(now), eventTimeText(sub.ExpiresAt), sub.After, eventTimeText(now), eventTimeText(now))
			if err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			sub.After = current.After
			sub.PreviousSecret, sub.RotatedAt = current.PreviousSecret, current.RotatedAt
			if current.Secret != sub.Secret {
				sub.PreviousSecret, sub.RotatedAt = current.Secret, now
			}
			if _, err = tx.ExecContext(ctx, `UPDATE connector_event_subscriptions SET secret=?,previous_secret=?,rotated_at=?,expires_at=?,updated_at=? WHERE id=?`,
				sub.Secret, sub.PreviousSecret, eventTimeText(sub.RotatedAt), eventTimeText(sub.ExpiresAt), eventTimeText(now), sub.ID); err != nil {
				return err
			}
		}
		saved = sub
		return nil
	})
	return saved, err
}

// DeleteConnectorEventSubscription removes a subscription owned by the
// credential. Removing an absent subscription succeeds.
func (s *Store) DeleteConnectorEventSubscription(ctx context.Context, credentialID, id string) error {
	return s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM connector_event_subscriptions WHERE id=? AND credential_id=?`, id, credentialID)
		return err
	})
}

// ConnectorEventSubscriptions lists every stored subscription.
func (s *Store) ConnectorEventSubscriptions(ctx context.Context) ([]ConnectorEventSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+subscriptionColumns+` FROM connector_event_subscriptions s JOIN credentials c ON c.id=s.credential_id ORDER BY s.id`)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	var result []ConnectorEventSubscription
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, storageError(err)
		}
		result = append(result, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	return result, nil
}

// ConnectorEventSubscriptionByID reads one subscription; ok is false when it
// no longer exists.
func (s *Store) ConnectorEventSubscriptionByID(ctx context.Context, id string) (ConnectorEventSubscription, bool, error) {
	sub, err := scanSubscription(s.db.QueryRowContext(ctx, `SELECT `+subscriptionColumns+` FROM connector_event_subscriptions s JOIN credentials c ON c.id=s.credential_id WHERE s.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return sub, false, nil
	}
	if err != nil {
		return sub, false, storageError(err)
	}
	return sub, true, nil
}

// AdvanceConnectorEventSubscription records delivery through after.
func (s *Store) AdvanceConnectorEventSubscription(ctx context.Context, id string, after int64) error {
	return s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE connector_event_subscriptions SET after_sequence=max(after_sequence,?),updated_at=? WHERE id=?`, after, eventTimeText(time.Now()), id)
		return err
	})
}

// ErrConnectorEventAccess means the subscription's credential can no longer
// act as its worker; the subscription should be dropped.
var ErrConnectorEventAccess = errors.New("connector event access revoked")

// ConnectorAttention is one wake-worthy event for a subscribed worker: a new
// message or a job of theirs becoming ready to start.
type ConnectorAttention struct {
	Sequence  int64
	Kind      string // "message" or "job_ready"
	ID        string
	Sender    string
	CreatedAt string
}

// ConnectorWorkerAttention returns up to limit attention events after the
// subscription's position, and the newest sequence examined. It rechecks the
// credential's access in the same read and reports whether the worker is paused.
func (s *Store) ConnectorWorkerAttention(ctx context.Context, sub ConnectorEventSubscription, limit int) (items []ConnectorAttention, head int64, paused bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, false, storageError(err)
	}
	defer tx.Rollback()
	var c bearerCredential
	err = tx.QueryRowContext(ctx, `SELECT c.id,c.principal_id,c.is_admin,EXISTS(SELECT 1 FROM connector_credentials b WHERE b.credential_id=c.id) FROM credentials c WHERE c.id=? AND c.revoked=0`, sub.CredentialID).Scan(&c.id, &c.principal, &c.admin, &c.connector)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, false, ErrConnectorEventAccess
	}
	if err != nil {
		return nil, 0, false, storageError(err)
	}
	binding, err := currentConnectorAccess(ctx, tx, c, sub.ProjectID)
	if err != nil || !slices.Contains(binding.Workers, sub.WorkerID) {
		var failure *Error
		if err == nil || errors.As(err, &failure) && failure.Status == http.StatusUnauthorized {
			return nil, 0, false, ErrConnectorEventAccess
		}
		return nil, 0, false, err
	}
	var pausedFlag int
	switch err = tx.QueryRowContext(ctx, `SELECT paused FROM worker_pause_state WHERE project_id=? AND worker_id=?`, sub.ProjectID, sub.WorkerID).Scan(&pausedFlag); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, 0, false, storageError(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence,event_type,resource_id,payload_json,created_at FROM events WHERE project_id=? AND sequence>? AND event_type IN ('message.sent','job.ready') AND json_extract(payload_json,'$.recipient_worker_id')=? ORDER BY sequence LIMIT ?`, sub.ProjectID, sub.After, sub.WorkerID, limit)
	if err != nil {
		return nil, 0, false, storageError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var item ConnectorAttention
		var kind, payload string
		if err := rows.Scan(&item.Sequence, &kind, &item.ID, &payload, &item.CreatedAt); err != nil {
			return nil, 0, false, storageError(err)
		}
		item.Kind = "message"
		if kind == "job.ready" {
			item.Kind = "job_ready"
		}
		var sender struct {
			Worker string `json:"sender_worker_id"`
		}
		if json.Unmarshal([]byte(payload), &sender) == nil {
			item.Sender = sender.Worker
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, storageError(err)
	}
	if len(items) == limit {
		head = items[len(items)-1].Sequence
	} else if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", sub.ProjectID).Scan(&head); err != nil {
		return nil, 0, false, storageError(err)
	}
	return items, max(head, sub.After), pausedFlag == 1, nil
}

// WatchConnectorWorker returns a coalesced hint channel that fires after any
// commit that may give the worker attention, and a release function.
func (s *Store) WatchConnectorWorker(principal, project, worker string) (<-chan struct{}, func(), error) {
	scope := Scope{PrincipalID: principal, ProjectID: project, WorkerID: worker}
	waiter, release, err := s.addEventWaiter(scope, messageNotificationTopic(scope, true))
	if err != nil {
		return nil, nil, err
	}
	return waiter.ready, release, nil
}
