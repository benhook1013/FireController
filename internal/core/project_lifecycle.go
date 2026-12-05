package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Project lifecycle for managers: register a project, archive and restore it,
// and delete it after a database snapshot. See docs/project-lifecycle.md.

const projectArchivesV1Table = `CREATE TABLE project_archives(project_id TEXT PRIMARY KEY REFERENCES projects(id),archived_at TEXT NOT NULL,actor_id TEXT NOT NULL)`

// ProjectArchivesSchemaSQL is the canonical definition for backup inspection.
func ProjectArchivesSchemaSQL() string { return projectArchivesV1Table }

func (s *Store) ensureProjectArchives(ctx context.Context) error {
	return s.EnsureSchema(ctx, "project_archives", []string{projectArchivesV1Table})
}

// Credential labels are an instance-wide display name per credential, so a
// manager can tell logins and connectors apart. They grant nothing.
const credentialLabelsV1Table = `CREATE TABLE credential_labels(credential_id TEXT PRIMARY KEY REFERENCES credentials(id),label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 80),updated_at TEXT NOT NULL,actor_id TEXT NOT NULL)`

// CredentialLabelsSchemaSQL is the canonical definition for backup inspection.
func CredentialLabelsSchemaSQL() string { return credentialLabelsV1Table }

func (s *Store) ensureCredentialLabels(ctx context.Context) error {
	return s.EnsureSchema(ctx, "credential_labels", []string{credentialLabelsV1Table})
}

// ProjectArchived reports whether a project is archived and since when.
func ProjectArchived(ctx context.Context, q querier, project string) (bool, string, error) {
	var at string
	err := q.QueryRowContext(ctx, `SELECT archived_at FROM project_archives WHERE project_id=?`, project).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", storageError(err)
	}
	return true, at, nil
}

func checkProjectNotArchived(ctx context.Context, q querier, project string) error {
	archived, _, err := ProjectArchived(ctx, q, project)
	if err != nil {
		return err
	}
	if archived {
		return Fail("project_archived", "This project is archived and read-only. A manager can restore it.", 409)
	}
	return nil
}

// ProjectCreatorScope authorizes registering a project: the instance
// administrator, or a bearer credential (not a connector or browser session)
// that manages at least one active project. The scope has no project.
func (s *Store) ProjectCreatorScope(r *http.Request) (Scope, error) {
	scope, err := s.authenticate(r)
	if err != nil {
		return Scope{}, err
	}
	if scope.WorkerID != "" && scope.sessionProject == "" {
		return Scope{}, Fail("validation_failed", "Worker attribution requires a project.", 400)
	}
	if scope.sessionProject != "" || scope.readOnly || scope.ProjectID != "" {
		return Scope{}, Fail("forbidden", "Register projects with a bearer credential that manages a project.", 403)
	}
	if _, err = s.creatorCredential(r.Context(), s.db, scope); err != nil {
		return Scope{}, err
	}
	credential, _ := currentCredential(r.Context(), s.db, scope.tokenHash)
	scope.admin = credential.admin
	return scope, nil
}

// creatorCredential returns the creating credential's ID, or "" for the
// instance administrator, after rechecking its authority.
func (s *Store) creatorCredential(ctx context.Context, q rowsQuerier, scope Scope) (string, error) {
	if scope.instanceID != s.instanceID || scope.tokenHash == "" {
		return "", invalidBearer()
	}
	credential, err := currentCredential(ctx, q, scope.tokenHash)
	if err != nil {
		return "", err
	}
	if credential.principal != scope.PrincipalID {
		return "", invalidBearer()
	}
	if credential.admin {
		return "", nil
	}
	if credential.connector {
		return "", Fail("forbidden", "A connector credential cannot register projects; use a manager's own credential.", 403)
	}
	var manages bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM grants g WHERE g.credential_id=? AND g.can_read=1 AND g.can_write=1 AND g.can_manage=1
		AND NOT EXISTS(SELECT 1 FROM project_archives a WHERE a.project_id=g.project_id))`, credential.id).Scan(&manages)
	if err != nil {
		return "", storageError(err)
	}
	if !manages {
		return "", Fail("forbidden", "Registering a project needs a credential that manages a project.", 403)
	}
	return credential.id, nil
}

// GrantProjectCreator rechecks the creator inside the registration
// transaction and gives a non-administrator creator manage on the new project.
func (s *Store) GrantProjectCreator(ctx context.Context, tx *sql.Tx, scope Scope, project string) (string, error) {
	id, err := s.creatorCredential(ctx, tx, scope)
	if err != nil || id == "" {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES(?,?,1,1,1)`, id, project)
	return id, err
}

// ProjectLifecycleScope is AdminScope (project manager or instance
// administrator) that may also act on an archived project. Only archive,
// restore and delete use it.
func (s *Store) ProjectLifecycleScope(r *http.Request) (Scope, error) {
	scope, err := s.authenticate(r)
	if err != nil {
		return Scope{}, err
	}
	if scope.ProjectID == "" {
		return Scope{}, Fail("validation_failed", "A project identity is required.", 400)
	}
	scope.allowArchived = true
	if err = s.authorize(r.Context(), s.db, scope, "admin"); err != nil {
		return Scope{}, err
	}
	scope.admin = true
	return scope, nil
}

// ProjectlessScope keeps a lifecycle scope's identity but drops the project,
// so a deletion receipt does not belong to the deleted project.
// It only keys the receipt; the deletion itself rechecks the full scope with
// AuthorizeProjectLifecycle, so a browser session's project limits are not
// needed for the receipt lookup.
func (scope Scope) ProjectlessScope() Scope {
	scope.ProjectID, scope.WorkerID, scope.admin = "", "", false
	scope.sessionProject, scope.sessionManage, scope.readOnly = "", false, false
	return scope
}

// AuthorizeProjectManager checks, inside a transaction, that the scope's
// credential manages its project (or is the instance administrator).
func (s *Store) AuthorizeProjectManager(ctx context.Context, tx *sql.Tx, scope Scope) error {
	return s.authorize(ctx, tx, scope, "admin")
}

// AuthorizeProjectLifecycle rechecks project management inside a transaction.
func (s *Store) AuthorizeProjectLifecycle(ctx context.Context, tx *sql.Tx, scope Scope) error {
	scope.allowArchived = true
	return s.authorize(ctx, tx, scope, "admin")
}

// CredentialMayJoin checks that a manager may add an existing credential to
// this project: the instance administrator, the caller's own credential, or
// a credential that already holds an active grant in another project the
// caller manages. It returns whether the credential is a connector.
func (s *Store) CredentialMayJoin(ctx context.Context, tx *sql.Tx, scope Scope, credentialID string) (bool, error) {
	var admin, revoked, connector bool
	err := tx.QueryRowContext(ctx, `SELECT is_admin,revoked,EXISTS(SELECT 1 FROM connector_credentials b WHERE b.credential_id=credentials.id) FROM credentials WHERE id=?`, credentialID).Scan(&admin, &revoked, &connector)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (admin || revoked) {
		return false, Fail("not_found", "No active credential with that ID is available to you.", 404)
	}
	if err != nil {
		return false, storageError(err)
	}
	caller, err := currentCredential(ctx, tx, scope.tokenHash)
	if err != nil {
		return false, err
	}
	if caller.admin || caller.id == credentialID {
		return connector, nil
	}
	var shared bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM grants mine JOIN grants theirs ON theirs.project_id=mine.project_id
		WHERE mine.credential_id=? AND mine.can_manage=1 AND mine.project_id<>? AND theirs.credential_id=? AND theirs.can_read=1)`, caller.id, scope.ProjectID, credentialID).Scan(&shared)
	if err != nil {
		return false, storageError(err)
	}
	if !shared {
		return false, Fail("not_found", "No active credential with that ID is available to you.", 404)
	}
	return connector, nil
}

// CallerCredentialID returns the non-administrator credential behind a scope.
func (s *Store) CallerCredentialID(ctx context.Context, tx *sql.Tx, scope Scope) (string, error) {
	credential, err := currentCredential(ctx, tx, scope.tokenHash)
	if err != nil {
		return "", err
	}
	return credential.id, nil
}

// SnapshotBeforeProjectDeletion writes a full database snapshot to
// <data dir>/project-deletions and keeps the newest five there.
func (s *Store) SnapshotBeforeProjectDeletion(ctx context.Context, handle string) (string, error) {
	if s.dataDir == "" {
		return "", snapshotUnavailable()
	}
	dir := filepath.Join(s.dataDir, "project-deletions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", snapshotUnavailable()
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", snapshotUnavailable()
	}
	name := fmt.Sprintf("%s-%s.sqlite", handle, time.Now().UTC().Format("20060102T150405.000Z"))
	if err := s.Snapshot(ctx, filepath.Join(dir, name)); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		var names []string
		for _, e := range entries {
			if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".sqlite") {
				names = append(names, e.Name())
			}
		}
		slices.SortFunc(names, func(a, b string) int {
			ai, _ := os.Stat(filepath.Join(dir, a))
			bi, _ := os.Stat(filepath.Join(dir, b))
			if ai == nil || bi == nil {
				return strings.Compare(a, b)
			}
			return ai.ModTime().Compare(bi.ModTime())
		})
		for len(names) > 5 {
			_ = os.Remove(filepath.Join(dir, names[0]))
			names = names[1:]
		}
	}
	return name, nil
}

// DeleteProjectRows permanently removes every row that belongs to a project,
// found from the live schema so new tables are covered. Retention triggers
// that forbid deletes are dropped and recreated with their exact SQL inside
// this transaction. Credentials left with no active grant are revoked.
func DeleteProjectRows(ctx context.Context, tx *sql.Tx, project, keepCredential string) (int64, error) {
	var home bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='instance_health_settings')`).Scan(&home); err != nil {
		return 0, storageError(err)
	}
	if home {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM instance_health_settings WHERE operations_home_project_id=?)`, project).Scan(&home); err != nil {
			return 0, storageError(err)
		}
		if home {
			return 0, Fail("project_is_operations_home", "This project receives instance health alerts; choose another operations home first.", 409)
		}
	}
	tables, err := listStrings(ctx, tx, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return 0, err
	}
	type trigger struct{ name, sql string }
	var triggers []trigger
	rows, err := tx.QueryContext(ctx, `SELECT name,sql FROM sqlite_schema WHERE type='trigger' AND upper(sql) LIKE '%BEFORE DELETE%'`)
	if err != nil {
		return 0, storageError(err)
	}
	for rows.Next() {
		var t trigger
		if err = rows.Scan(&t.name, &t.sql); err != nil {
			rows.Close()
			return 0, storageError(err)
		}
		triggers = append(triggers, t)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, storageError(err)
	}
	credentials, err := listStrings(ctx, tx, `SELECT credential_id FROM grants WHERE project_id=?`, project)
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
		return 0, storageError(err)
	}
	for _, t := range triggers {
		if _, err = tx.ExecContext(ctx, `DROP TRIGGER `+quoteIdent(t.name)); err != nil {
			return 0, storageError(err)
		}
	}
	scoped := map[string]bool{}
	for _, table := range tables {
		cols, err := listStrings(ctx, tx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return 0, err
		}
		scoped[table] = slices.Contains(cols, "project_id")
	}
	var removed int64
	exec := func(query string, args ...any) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return storageError(err)
		}
		n, _ := result.RowsAffected()
		removed += n
		return nil
	}
	// Children without a project column go first, while their parents exist.
	// Repeat so a chain of such tables empties from the bottom up.
	for pass := 0; pass < 4; pass++ {
		for _, table := range tables {
			if scoped[table] || table == "projects" || table == "credentials" || table == "metadata" {
				continue
			}
			fks, err := tx.QueryContext(ctx, `SELECT "table","from","to" FROM pragma_foreign_key_list(?)`, table)
			if err != nil {
				return 0, storageError(err)
			}
			type fk struct{ parent, from, to string }
			var list []fk
			for fks.Next() {
				var f fk
				if err = fks.Scan(&f.parent, &f.from, &f.to); err != nil {
					fks.Close()
					return 0, storageError(err)
				}
				list = append(list, f)
			}
			fks.Close()
			for _, f := range list {
				if !scoped[f.parent] || f.to == "" {
					continue
				}
				if err = exec(`DELETE FROM `+quoteIdent(table)+` WHERE `+quoteIdent(f.from)+` IN (SELECT `+quoteIdent(f.to)+` FROM `+quoteIdent(f.parent)+` WHERE project_id=?)`, project); err != nil {
					return 0, err
				}
			}
		}
	}
	for _, table := range tables {
		if scoped[table] {
			if err = exec(`DELETE FROM `+quoteIdent(table)+` WHERE project_id=?`, project); err != nil {
				return 0, err
			}
		}
	}
	if err = exec(`DELETE FROM projects WHERE id=?`, project); err != nil {
		return 0, err
	}
	for _, t := range triggers {
		if _, err = tx.ExecContext(ctx, t.sql); err != nil {
			return 0, storageError(err)
		}
	}
	for _, id := range credentials {
		// The deleting credential stays valid with no grants, so it can still
		// read its own deletion receipt after an uncertain response.
		if id == keepCredential {
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE credentials SET revoked=1 WHERE id=? AND is_admin=0 AND NOT EXISTS(SELECT 1 FROM grants WHERE credential_id=? AND (can_read=1 OR can_write=1 OR can_manage=1))`, id, id); err != nil {
			return 0, storageError(err)
		}
	}
	return removed, nil
}

func listStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, storageError(err)
		}
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		return nil, storageError(err)
	}
	return out, nil
}

func quoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// ProjectListScope authorizes listing projects. The instance administrator
// sees every project; any other bearer credential sees the projects it holds
// an active grant in, identified by the returned credential ID.
func (s *Store) ProjectListScope(r *http.Request) (Scope, string, error) {
	scope, err := s.authenticate(r)
	if err != nil {
		return Scope{}, "", err
	}
	if scope.WorkerID != "" && scope.sessionProject == "" {
		return Scope{}, "", Fail("validation_failed", "Worker attribution requires a project.", 400)
	}
	if scope.sessionProject != "" || scope.readOnly || scope.ProjectID != "" {
		return Scope{}, "", Fail("forbidden", "List projects with a bearer credential.", 403)
	}
	credential, err := currentCredential(r.Context(), s.db, scope.tokenHash)
	if err != nil {
		return Scope{}, "", err
	}
	if credential.principal != scope.PrincipalID {
		return Scope{}, "", invalidBearer()
	}
	if credential.admin {
		scope.admin = true
		return scope, "", nil
	}
	return scope, credential.id, nil
}
