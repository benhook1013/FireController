package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Manager-run project lifecycle: archive, restore and delete a project, list
// its credentials and add an existing credential to it. The owning contract
// is docs/project-lifecycle.md.

func (a *api) archiveProject(w http.ResponseWriter, r *http.Request) {
	a.changeProjectArchive(w, r, true)
}

func (a *api) restoreProject(w http.ResponseWriter, r *http.Request) {
	a.changeProjectArchive(w, r, false)
}

func (a *api) changeProjectArchive(w http.ResponseWriter, r *http.Request, archive bool) {
	scope, err := a.store.ProjectLifecycleScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct{}
	if err = core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	operation := "projects.restore"
	if archive {
		operation = "projects.archive"
	}
	result, err := a.store.Mutate(r.Context(), scope, core.Mutation{Operation: operation, Target: scope.ProjectID, Key: k, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		archived, at, err := core.ProjectArchived(ctx, tx, scope.ProjectID)
		if err != nil {
			return nil, err
		}
		receipt := map[string]any{"id": scope.ProjectID, "outcome": "unchanged", "archived": archived}
		if archived == archive {
			if archived {
				receipt["archived_at"] = at
			}
			return receipt, nil
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		event := "projects.restored"
		if archive {
			event = "projects.archived"
			_, err = tx.ExecContext(ctx, `INSERT INTO project_archives(project_id,archived_at,actor_id) VALUES(?,?,?)`, scope.ProjectID, now, scope.PrincipalID)
			receipt["archived_at"] = now
			receipt["outcome"] = "archived"
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM project_archives WHERE project_id=?`, scope.ProjectID)
			receipt["outcome"] = "restored"
		}
		if err != nil {
			return nil, err
		}
		receipt["archived"] = archive
		if err = core.AppendEvent(ctx, tx, scope, event, scope.ProjectID, 1, map[string]string{"id": scope.ProjectID}); err != nil {
			return nil, err
		}
		return receipt, nil
	})
	complete(w, result, err)
}

// deleteProject permanently removes a project and everything in it after a
// full database snapshot. The caller confirms by repeating the handle.
func (a *api) deleteProject(w http.ResponseWriter, r *http.Request) {
	base, err := a.store.Authenticate(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		ConfirmHandle string `json:"confirm_handle"`
	}
	if err = core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	// The receipt lives outside the deleted project, keyed by its ID, so an
	// exact retry after success still finds it once the project is gone.
	mutation := core.Mutation{Operation: "projects.delete", Target: base.ProjectID, Key: k, Request: request}
	if receipt, found, err := a.store.Replay(r.Context(), base.ProjectlessScope(), mutation); err != nil || found {
		complete(w, receipt, err)
		return
	}
	scope, err := a.store.ProjectLifecycleScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	var handle string
	if err = a.store.DB().QueryRowContext(r.Context(), `SELECT handle FROM project_handles WHERE project_id=?`, scope.ProjectID).Scan(&handle); err != nil {
		core.WriteError(w, err)
		return
	}
	if request.ConfirmHandle != handle {
		core.WriteError(w, core.Fail("confirmation_mismatch", "Confirm deletion by sending this project's handle as confirm_handle.", 400))
		return
	}
	receiptScope := scope.ProjectlessScope()
	// A client that stops waiting must not leave a half-finished deletion:
	// the snapshot and the deletion run to completion on their own deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancel()
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(11 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		core.WriteError(w, err)
		return
	}
	snapshot, err := a.store.SnapshotBeforeProjectDeletion(ctx, handle)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	mutation.Budget = time.Minute
	result, err := a.store.Mutate(ctx, receiptScope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := a.store.AuthorizeProjectLifecycle(ctx, tx, scope); err != nil {
			return nil, err
		}
		caller, err := a.store.CallerCredentialID(ctx, tx, scope)
		if err != nil {
			return nil, err
		}
		removed, err := core.DeleteProjectRows(ctx, tx, scope.ProjectID, caller)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": scope.ProjectID, "handle": handle, "outcome": "deleted", "rows_removed": removed, "snapshot": "project-deletions/" + snapshot}, nil
	})
	complete(w, result, err)
}

type projectCredential struct {
	ID          string   `json:"id"`
	Label       string   `json:"label,omitempty"`
	Kind        string   `json:"kind"`
	Permissions []string `json:"permissions"`
	WorkerIDs   []string `json:"worker_ids,omitempty"`
	OAuthClient string   `json:"oauth_client,omitempty"`
	Yours       bool     `json:"yours,omitempty"`
	// OtherProjects lists the handles of this credential's other projects
	// that the caller can also read, to tell credentials apart.
	OtherProjects []string `json:"other_projects,omitempty"`
}

// listCredentials shows a project manager every active credential grant in
// the project, so one can be revoked, changed or added to another project.
func (a *api) listCredentials(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.AdminScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var items []projectCredential
	err = a.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		caller, err := a.store.AuthenticatedCredentialID(ctx, tx, scope)
		if err != nil {
			return err
		}
		var oauth bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='oauth_grants')`).Scan(&oauth); err != nil {
			return err
		}
		client := `''`
		if oauth {
			client = `COALESCE((SELECT oc.client_name FROM oauth_grants o JOIN oauth_clients oc ON oc.client_id=o.client_id WHERE o.credential_id=c.id AND o.revoked=0 LIMIT 1),'')`
		}
		rows, err := tx.QueryContext(ctx, `SELECT c.id,g.can_read,g.can_write,g.can_manage,
			EXISTS(SELECT 1 FROM connector_credentials b WHERE b.credential_id=c.id),`+client+`,
			COALESCE((SELECT l.label FROM credential_labels l WHERE l.credential_id=c.id),'')
			FROM grants g JOIN credentials c ON c.id=g.credential_id
			WHERE g.project_id=? AND c.is_admin=0 AND c.revoked=0 AND g.can_read=1 ORDER BY c.id LIMIT 200`, scope.ProjectID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var item projectCredential
			var read, write, manage int
			var connector bool
			if err = rows.Scan(&item.ID, &read, &write, &manage, &connector, &item.OAuthClient, &item.Label); err != nil {
				rows.Close()
				return err
			}
			item.Permissions = []string{"read"}
			if write == 1 {
				item.Permissions = append(item.Permissions, "write")
			}
			if manage == 1 {
				item.Permissions = append(item.Permissions, "manage")
			}
			item.Kind = "personal"
			if connector {
				item.Kind = "connector"
			}
			item.Yours = item.ID == caller
			items = append(items, item)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		for i := range items {
			workers, err := queryStrings(ctx, tx, `SELECT worker_id FROM connector_credentials WHERE credential_id=? AND project_id=? ORDER BY worker_id`, items[i].ID, scope.ProjectID)
			if err != nil {
				return err
			}
			items[i].WorkerIDs = workers
			others, err := queryStrings(ctx, tx, `SELECT h.handle FROM grants g JOIN project_handles h ON h.project_id=g.project_id
				WHERE g.credential_id=? AND g.project_id<>? AND g.can_read=1
				AND EXISTS(SELECT 1 FROM grants mine WHERE mine.credential_id=? AND mine.project_id=g.project_id AND mine.can_read=1)
				ORDER BY h.handle`, items[i].ID, scope.ProjectID, caller)
			if err != nil {
				return err
			}
			items[i].OtherProjects = others
		}
		return nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if items == nil {
		items = []projectCredential{}
	}
	core.WriteJSON(w, 200, map[string]any{"items": items})
}

func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// addCredential gives an existing credential (a login or a connector,
// including an OAuth app) access to this project without a new token.
func (a *api) addCredential(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.AdminScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		Permissions []string `json:"permissions"`
		WorkerIDs   []string `json:"worker_ids,omitempty"`
	}
	if err = core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	permissions, normalized, err := permissionSet(request.Permissions)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	request.Permissions = normalized
	if len(request.WorkerIDs) > core.MaxConnectorWorkers {
		core.WriteError(w, core.Fail("validation_failed", "Select one to sixteen workers, or [\"*\"] for all workers.", 400))
		return
	}
	workers := slices.Clone(request.WorkerIDs)
	slices.Sort(workers)
	for i, id := range workers {
		if !boundedText(id, 128) || id == core.AllWorkers && len(workers) != 1 || i > 0 && workers[i-1] == id {
			core.WriteError(w, core.Fail("validation_failed", "Select one to sixteen distinct workers, or [\"*\"] for all workers.", 400))
			return
		}
	}
	request.WorkerIDs = workers
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	id := r.PathValue("credential_id")
	result, err := a.store.Mutate(r.Context(), scope, core.Mutation{Operation: "credentials.add", Target: id, Key: k, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		connector, err := a.store.CredentialMayJoin(ctx, tx, scope, id)
		if err != nil {
			return nil, err
		}
		if connector != (len(workers) > 0) {
			if connector {
				return nil, core.Fail("validation_failed", "This credential is a connector: select the workers it may act as here (worker_ids), or [\"*\"].", 400)
			}
			return nil, core.Fail("validation_failed", "This credential is a personal login; it acts as a worker chosen per request, so omit worker_ids.", 400)
		}
		var read, write, manage int
		err = tx.QueryRowContext(ctx, `SELECT can_read,can_write,can_manage FROM grants WHERE credential_id=? AND project_id=?`, id, scope.ProjectID).Scan(&read, &write, &manage)
		switch {
		case err == nil && (read == 1 || write == 1 || manage == 1):
			return nil, core.Fail("credential_already_granted", "This credential already has access here; change it with the permissions update instead.", 409)
		case err == nil:
			// A revoked grant row comes back to life with the new permissions.
			if _, err = tx.ExecContext(ctx, `DELETE FROM connector_credentials WHERE credential_id=? AND project_id=?`, id, scope.ProjectID); err != nil {
				return nil, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE grants SET can_read=?,can_write=?,can_manage=? WHERE credential_id=? AND project_id=?`, permissions.read, permissions.write, permissions.manage, id, scope.ProjectID)
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES(?,?,?,?,?)`, id, scope.ProjectID, permissions.read, permissions.write, permissions.manage)
		}
		if err != nil {
			return nil, err
		}
		for _, worker := range workers {
			if err = core.BindConnectorCredential(ctx, tx, id, scope.ProjectID, worker); err != nil {
				return nil, err
			}
		}
		event := map[string]any{"id": id, "permissions": request.Permissions}
		if len(workers) > 0 {
			event["worker_ids"] = workers
		}
		if err = core.AppendEvent(ctx, tx, scope, "credentials.added", id, 1, event); err != nil {
			return nil, err
		}
		receipt := map[string]any{"id": id, "project_id": scope.ProjectID, "outcome": "added", "permissions": request.Permissions}
		if len(workers) > 0 {
			receipt["worker_ids"] = workers
		}
		return receipt, nil
	})
	complete(w, result, err)
}

// restoreWorker undoes a worker retirement when its name is still free.
func (a *api) restoreWorker(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct{}
	if err := core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	id := r.PathValue("worker_id")
	result, err := a.store.Mutate(r.Context(), scope, core.Mutation{Operation: "workers.restore", Target: id, Key: k, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		var name string
		var retired bool
		err := tx.QueryRowContext(ctx, `SELECT w.name,EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id) FROM workers w WHERE w.project_id=? AND w.id=?`, scope.ProjectID, id).Scan(&name, &retired)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, core.Fail("not_found", "The worker is unavailable in this project.", 404)
		}
		if err != nil {
			return nil, err
		}
		if !retired {
			return map[string]any{"id": id, "outcome": "unchanged"}, nil
		}
		if err := core.CheckWorkerNameAvailable(ctx, tx, scope.ProjectID, name); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM worker_retirements WHERE project_id=? AND worker_id=?`, scope.ProjectID, id); err != nil {
			return nil, err
		}
		if err := core.AppendEvent(ctx, tx, scope, "workers.restored", id, 3, map[string]string{"worker_id": id}); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "outcome": "restored"}, nil
	})
	complete(w, result, err)
}

// labelCredential sets or clears the display label of a credential that has
// access to this project. The label is instance-wide and grants nothing.
func (a *api) labelCredential(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.AdminScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		Label string `json:"label"`
	}
	if err = core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	if request.Label != "" && (!boundedText(request.Label, 80) || strings.IndexFunc(request.Label, unicode.IsControl) >= 0) {
		core.WriteError(w, core.Fail("validation_failed", "Use a label of 1-80 characters without surrounding spaces, or an empty label to clear it.", 400))
		return
	}
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	id := r.PathValue("credential_id")
	result, err := a.store.Mutate(r.Context(), scope, core.Mutation{Operation: "credentials.label", Target: id, Key: k, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		var granted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM grants g JOIN credentials c ON c.id=g.credential_id WHERE g.credential_id=? AND g.project_id=? AND g.can_read=1 AND c.revoked=0 AND c.is_admin=0)`, id, scope.ProjectID).Scan(&granted); err != nil {
			return nil, err
		}
		if !granted {
			return nil, core.Fail("not_found", "The active credential grant is unavailable in this project.", 404)
		}
		if request.Label == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM credential_labels WHERE credential_id=?`, id)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO credential_labels(credential_id,label,updated_at,actor_id) VALUES(?,?,?,?) ON CONFLICT(credential_id) DO UPDATE SET label=excluded.label,updated_at=excluded.updated_at,actor_id=excluded.actor_id`, id, request.Label, time.Now().UTC().Format(time.RFC3339Nano), scope.PrincipalID)
		}
		if err != nil {
			return nil, err
		}
		if err = core.AppendEvent(ctx, tx, scope, "credentials.labeled", id, 1, map[string]string{"id": id}); err != nil {
			return nil, err
		}
		receipt := map[string]any{"id": id, "outcome": "labeled"}
		if request.Label == "" {
			receipt["outcome"] = "cleared"
		} else {
			receipt["label"] = request.Label
		}
		return receipt, nil
	})
	complete(w, result, err)
}

// followProjectRepository records a project's repository under its new full
// name after a GitHub transfer or rename. GitHub keeps the repository ID, so
// the new name must resolve to the project's own github_repository_id; reads
// that compare full names otherwise fail closed until this runs. Nothing else
// about the project changes.
func (a *api) followProjectRepository(w http.ResponseWriter, r *http.Request) {
	scope, err := a.store.ProjectLifecycleScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		Repository string `json:"repository"`
	}
	if err = core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	if !validRepository(request.Repository) {
		core.WriteError(w, core.Fail("validation_failed", "repository must be OWNER/NAME.", 400))
		return
	}
	k, err := key(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	mutation := core.Mutation{Operation: "projects.repository", Target: scope.ProjectID, Key: k, Request: request}
	if receipt, found, err := a.store.Replay(r.Context(), scope, mutation); err != nil || found {
		complete(w, receipt, err)
		return
	}
	if a.resolver == nil {
		core.WriteError(w, core.Fail("provider_unavailable", "Repository verification is not configured.", 503))
		return
	}
	// Network identity verification is explicit and never occupies a transaction.
	identity, err := a.resolver(r.Context(), request.Repository)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "repository_not_found" && failure.Status == http.StatusNotFound {
			core.WriteError(w, core.Fail("repository_not_found", "The requested GitHub repository was not found.", http.StatusNotFound))
			return
		}
		core.WriteError(w, core.Fail("provider_unavailable", "GitHub repository identity could not be verified.", 503))
		return
	}
	if identity.ID <= 0 || !validRepository(identity.FullName) {
		core.WriteError(w, core.Fail("provider_unavailable", "GitHub repository identity could not be verified.", 503))
		return
	}
	result, err := a.store.Mutate(r.Context(), scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		var id int64
		var previous string
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id,repository FROM projects WHERE id=?`, scope.ProjectID).Scan(&id, &previous); err != nil {
			return nil, err
		}
		if id != identity.ID {
			return nil, core.Fail("repository_identity_mismatch", "That repository is a different GitHub repository from this project's; only a transfer or rename of the same repository can be followed.", 409)
		}
		receipt := map[string]any{"id": scope.ProjectID, "repository": identity.FullName, "previous_repository": previous, "outcome": "unchanged"}
		if previous == identity.FullName {
			return receipt, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET repository=? WHERE id=?`, identity.FullName, scope.ProjectID); err != nil {
			return nil, err
		}
		receipt["outcome"] = "updated"
		if err := core.AppendEvent(ctx, tx, scope, "projects.repository_followed", scope.ProjectID, 1, map[string]string{"id": scope.ProjectID, "repository": identity.FullName, "previous_repository": previous}); err != nil {
			return nil, err
		}
		return receipt, nil
	})
	complete(w, result, err)
}
