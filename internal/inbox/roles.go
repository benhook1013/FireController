package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// RolesDomain owns per-project roles: named responsibilities that each point
// at one worker. See docs/project-roles.md.
const RolesDomain = "project_roles"

const (
	// RoleContact receives messages sent to "project" and notices nobody owns.
	RoleContact = "contact"
	// RoleReviewQueueOwner receives every review notice of its project.
	RoleReviewQueueOwner = "review-queue-owner"
	// ContactRecipient is the short address for the contact role.
	ContactRecipient = "project"
	maxRoles         = 64
)

var roleName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ValidRoleName reports whether a role name is a lowercase slug.
func ValidRoleName(name string) bool { return roleName.MatchString(name) }

// RolesSchemaSQL holds the current pointer per role and its append-only
// history. A NULL worker_id is a vacant role.
func RolesSchemaSQL() []string {
	return []string{
		`CREATE TABLE project_roles (project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL CHECK(length(role) BETWEEN 1 AND 63),worker_id TEXT,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL,PRIMARY KEY(project_id,role),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
		`CREATE TABLE project_role_history (sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),worker_id TEXT,actor_id TEXT NOT NULL,actor_worker_id TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(project_id,role,revision),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
	}
}

// Role is one role's current pointer. State is "held", "vacant" or
// "vacant_holder_retired" (WorkerID still names the retired holder).
type Role struct {
	Role      string `json:"role"`
	WorkerID  string `json:"worker_id"`
	State     string `json:"state"`
	Revision  int64  `json:"revision"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type roleQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func rolesInstalled(ctx context.Context, q roleQuerier) (bool, error) {
	var installed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_roles')`).Scan(&installed)
	return installed, err
}

const roleColumns = `r.role,coalesce(r.worker_id,''),r.revision,r.updated_at,EXISTS(SELECT 1 FROM worker_retirements x WHERE x.project_id=r.project_id AND x.worker_id=r.worker_id)`

func scanRole(scan func(...any) error) (Role, error) {
	var value Role
	var retired bool
	if err := scan(&value.Role, &value.WorkerID, &value.Revision, &value.UpdatedAt, &retired); err != nil {
		return Role{}, err
	}
	switch {
	case value.WorkerID == "":
		value.State = "vacant"
	case retired:
		value.State = "vacant_holder_retired"
	default:
		value.State = "held"
	}
	return value, nil
}

func readRole(ctx context.Context, q roleQuerier, project, role string) (Role, error) {
	value, err := scanRole(q.QueryRowContext(ctx, `SELECT `+roleColumns+` FROM project_roles r WHERE r.project_id=? AND r.role=?`, project, role).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{Role: role, State: "vacant"}, nil
	}
	return value, err
}

// RoleHolder returns the role's active holder, or "" when the role is unset,
// vacant or held by a retired worker. A paused holder still counts: pause
// stops new work, not messages.
func RoleHolder(ctx context.Context, tx *sql.Tx, project, role string) (string, error) {
	if ok, err := rolesInstalled(ctx, tx); err != nil || !ok {
		return "", err
	}
	value, err := readRole(ctx, tx, project, role)
	if err != nil || value.State != "held" {
		return "", err
	}
	return value.WorkerID, nil
}

// resolveRecipient turns a message address into a worker: a worker ID, a
// role ("role:NAME", or "project" for the contact) or a job ("job:JOB_ID",
// its current assignee). It reports whether the address was indirect.
func resolveRecipient(ctx context.Context, tx *sql.Tx, project, address string) (string, bool, error) {
	switch {
	case address == ContactRecipient || strings.HasPrefix(address, "role:"):
		role := RoleContact
		if address != ContactRecipient {
			role = strings.TrimPrefix(address, "role:")
		}
		if !ValidRoleName(role) {
			return "", true, core.Fail("validation_failed", "Address a role as role:NAME with a lowercase role name.", http.StatusBadRequest)
		}
		worker, err := RoleHolder(ctx, tx, project, role)
		if err != nil {
			return "", true, err
		}
		if worker == "" {
			return "", true, core.Fail("no_role_holder", fmt.Sprintf("Role %q has no active holder in this project; address a worker directly or set the role with project_role_set.", role), http.StatusConflict)
		}
		return worker, true, nil
	case strings.HasPrefix(address, "job:"):
		var worker string
		err := tx.QueryRowContext(ctx, `SELECT coalesce(worker_id,'') FROM jobs WHERE project_id=? AND id=?`, project, strings.TrimPrefix(address, "job:")).Scan(&worker)
		if errors.Is(err, sql.ErrNoRows) {
			return "", true, core.Fail("not_found", "The addressed job does not exist in this project.", http.StatusNotFound)
		}
		if err != nil {
			return "", true, err
		}
		if worker == "" {
			return "", true, core.Fail("job_unassigned", "The addressed job has no assignee; address a worker or role instead.", http.StatusConflict)
		}
		return worker, true, nil
	}
	return address, false, nil
}

// NotifyRolesVacated tells the contact which roles a newly retired worker
// held, so they do not go silently dead. It sends nothing when the retired
// worker was the contact itself or no contact is set.
func NotifyRolesVacated(ctx context.Context, tx *sql.Tx, scope core.Scope, worker string) error {
	if ok, err := rolesInstalled(ctx, tx); err != nil || !ok {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT role FROM project_roles WHERE project_id=? AND worker_id=? ORDER BY role`, scope.ProjectID, worker)
	if err != nil {
		return err
	}
	var roles []string
	for rows.Next() {
		var role string
		if err = rows.Scan(&role); err != nil {
			break
		}
		roles = append(roles, role)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil || len(roles) == 0 {
		return err
	}
	contact, err := RoleHolder(ctx, tx, scope.ProjectID, RoleContact)
	if err != nil || contact == "" {
		return err
	}
	body := fmt.Sprintf("Worker %s was retired, so these roles are now vacant: %s. Move each to an active worker with project_role_set (CLI: fc roles set ROLE WORKER).", worker, strings.Join(roles, ", "))
	_, err = PublishControllerMessage(ctx, tx, core.Scope{ProjectID: scope.ProjectID, PrincipalID: scope.PrincipalID}, "roles-vacated:"+worker, contact, body)
	return err
}

func (h *handler) listRolesHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	items := []Role{}
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+roleColumns+` FROM project_roles r WHERE r.project_id=? ORDER BY r.role LIMIT ?`, scope.ProjectID, maxRoles)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scanRole(rows.Scan)
			if err != nil {
				return err
			}
			items = append(items, value)
		}
		return rows.Err()
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, map[string]any{"project_id": scope.ProjectID, "items": items})
}

func (h *handler) setRoleHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	role := r.PathValue("role")
	if !ValidRoleName(role) {
		core.WriteError(w, core.Fail("validation_failed", "Role names are lowercase slugs: a letter, then letters, digits or hyphens, at most 63.", http.StatusBadRequest))
		return
	}
	var raw struct {
		ExpectedRevision *int64  `json:"expected_revision"`
		WorkerID         *string `json:"worker_id"`
	}
	if err = core.ReadJSON(w, r, &raw); err != nil {
		core.WriteError(w, err)
		return
	}
	if raw.ExpectedRevision == nil || *raw.ExpectedRevision < 0 || *raw.ExpectedRevision == math.MaxInt64 {
		core.WriteError(w, core.Fail("invalid_revision", "expected_revision is required and must allow a next revision.", http.StatusBadRequest))
		return
	}
	if raw.WorkerID == nil || *raw.WorkerID != "" && !cleanID(*raw.WorkerID) {
		core.WriteError(w, core.Fail("validation_failed", "Supply worker_id: an active worker of this project, or empty to vacate the role.", http.StatusBadRequest))
		return
	}
	request := struct {
		ExpectedRevision int64  `json:"expected_revision"`
		WorkerID         string `json:"worker_id"`
	}{*raw.ExpectedRevision, *raw.WorkerID}
	key, err := mutationKey(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	result, err := h.store.Mutate(r.Context(), scope, core.Mutation{Operation: "projects.role", Target: role, Key: key, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		current, err := readRole(ctx, tx, scope.ProjectID, role)
		if err != nil {
			return nil, err
		}
		if current.Revision != request.ExpectedRevision {
			return nil, &core.Error{Code: "role_revision_conflict", Message: "Reload the role before changing it.", Status: http.StatusConflict, Details: map[string]int64{"current_revision": current.Revision}}
		}
		if current.WorkerID == request.WorkerID && current.Revision > 0 {
			return current, nil
		}
		if request.WorkerID == "" && current.Revision == 0 {
			return current, nil
		}
		if request.WorkerID != "" {
			if err = core.CheckActiveWorker(ctx, tx, scope.ProjectID, request.WorkerID); err != nil {
				return nil, err
			}
		}
		if current.Revision == 0 {
			var count int
			if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_roles WHERE project_id=?`, scope.ProjectID).Scan(&count); err != nil {
				return nil, err
			}
			if count >= maxRoles {
				return nil, core.Fail("role_limit", "A project has at most 64 roles; reuse or vacate an existing role.", http.StatusConflict)
			}
		}
		var holder any
		if request.WorkerID != "" {
			holder = request.WorkerID
		}
		at := time.Now().UTC().Format(time.RFC3339Nano)
		next := current.Revision + 1
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_roles(project_id,role,worker_id,revision,actor_id,updated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,role) DO UPDATE SET worker_id=excluded.worker_id,revision=excluded.revision,actor_id=excluded.actor_id,updated_at=excluded.updated_at`, scope.ProjectID, role, holder, next, scope.PrincipalID, at); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_role_history(project_id,role,revision,worker_id,actor_id,actor_worker_id,created_at) VALUES(?,?,?,?,?,?,?)`, scope.ProjectID, role, next, holder, scope.PrincipalID, scope.WorkerID, at); err != nil {
			return nil, err
		}
		return readRole(ctx, tx, scope.ProjectID, role)
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, json.RawMessage(result))
}

// RoleChange is one history row, newest first.
type RoleChange struct {
	Revision    int64  `json:"revision"`
	WorkerID    string `json:"worker_id"`
	ActorID     string `json:"actor_id"`
	ActorWorker string `json:"actor_worker_id"`
	CreatedAt   string `json:"created_at"`
}

func (h *handler) roleHistoryHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed", "limit", "cursor"); err != nil {
		core.WriteError(w, err)
		return
	}
	role := r.PathValue("role")
	if !ValidRoleName(role) {
		core.WriteError(w, core.Fail("validation_failed", "Role names are lowercase slugs.", http.StatusBadRequest))
		return
	}
	limit, err := core.PageLimit(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	before := int64(math.MaxInt64)
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		if before, err = strconv.ParseInt(cursor, 10, 64); err != nil || before < 2 {
			core.WriteError(w, core.Fail("validation_failed", "Use a cursor from this history.", http.StatusBadRequest))
			return
		}
	}
	items := []RoleChange{}
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT revision,coalesce(worker_id,''),actor_id,actor_worker_id,created_at FROM project_role_history WHERE project_id=? AND role=? AND revision<? ORDER BY revision DESC LIMIT ?`, scope.ProjectID, role, before, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c RoleChange
			if err := rows.Scan(&c.Revision, &c.WorkerID, &c.ActorID, &c.ActorWorker, &c.CreatedAt); err != nil {
				return err
			}
			items = append(items, c)
		}
		return rows.Err()
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	cursor, more := "", len(items) > limit
	if more {
		items = items[:limit]
		cursor = strconv.FormatInt(items[len(items)-1].Revision, 10)
	}
	core.WriteJSON(w, http.StatusOK, map[string]any{"role": role, "items": items, "cursor": cursor, "has_more": more})
}
