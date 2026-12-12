package instancehealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/apiroutes"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

var issueIDPattern = regexp.MustCompile(`^health_issue_[0-9a-f]{32}$`)
var entityIDPattern = regexp.MustCompile(`^[a-z]+_[0-9a-f]{32}$`)

const maxOperators = 16

// IssueList is the list response; home tells a browser whether to show the banner.
type IssueList struct {
	// Visible is false, with no issues, for a caller without access.
	Visible                 bool    `json:"visible"`
	OperationsHomeProjectID string  `json:"operations_home_project_id,omitempty"`
	OperatorsConfigured     bool    `json:"operators_configured"`
	Issues                  []Issue `json:"issues"`
	// StuckWork is opt-in (stuck_work=true) so strict older clients keep
	// their exact shape. Agent work waits are never in Issues.
	StuckWork []StuckWork `json:"stuck_work,omitempty"`
}

type Operator struct {
	ProjectID string `json:"project_id"`
	WorkerID  string `json:"worker_id"`
}

type Settings struct {
	OperationsHomeProjectID string     `json:"operations_home_project_id"`
	Operators               []Operator `json:"operators"`
	PushConfigured          bool       `json:"push_configured"`
	UpdatedAt               string     `json:"updated_at,omitempty"`
}

type settingsRequest struct {
	OperationsHomeProjectID string   `json:"operations_home_project_id"`
	Operators               []string `json:"operators"`
}

type resolveRequest struct {
	Note string `json:"note"`
}

// Register mounts project-bound routes. Reads and resolves are for instance
// administrators and, in the operations home project, its operator workers
// and project managers. Settings writes need an instance administrator.
func Register(mux apiroutes.Registrar, store *core.Store, monitor *Monitor) {
	base := "/api/v1/projects/{project_id}/health"
	apiroutes.Client(mux).HandleFunc("GET "+base+"/issues", listIssues(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/issues/{issue_id}", readIssue(store))
	apiroutes.Client(mux).HandleFunc("POST "+base+"/issues/{issue_id}/resolve", resolveIssue(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/settings", readSettings(store, monitor))
	apiroutes.Client(mux).HandleFunc("PUT "+base+"/settings", writeSettings(store, monitor))
	apiroutes.Private(mux).HandleFunc("POST "+base+"/test-push", testPush(store, monitor))
	apiroutes.Client(mux).HandleFunc("PUT /api/v1/projects/{project_id}/workers/{worker_id}/health-issues/{kind}", reportIssue(store))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/watched-branches", readWatchedBranches(store))
	apiroutes.Client(mux).HandleFunc("PUT /api/v1/projects/{project_id}/watched-branches", writeWatchedBranches(store))
}

// ReportedKinds are the problems an outside reporter may open for a worker.
// controller_fault is how any project's agent tells the instance operators
// that FireController itself misbehaved (a wrong result, a refused recovery
// that should work, an internal error), without knowing who runs it.
var ReportedKinds = map[string]bool{"wake_failed": true, "wake_stuck": true, "controller_fault": true}

// referencePattern is one FireController entity ID; a controller_fault with a
// reference is its own issue, so different faults are not merged.
var referencePattern = regexp.MustCompile(`^[a-z]+(_[a-z]+)*_[0-9a-f]{32}$`)

type reportRequest struct {
	State     string `json:"state"`
	Detail    string `json:"detail"`
	Reference string `json:"reference,omitempty"`
}

// ReportResult is the reported issue, or only the outcome when nothing is open.
type ReportResult struct {
	Outcome string `json:"outcome"`
	Issue   *Issue `json:"issue,omitempty"`
}

var secretLike = regexp.MustCompile(`(?i)https?://\S+|[A-Za-z0-9_\-]{24,}`)

// identifierLike are FireController IDs, lowercase commit or capture digests
// and snake_case error or reason codes (letters only, such as
// automation_authorization_changed), which a fault report needs and which
// are not credentials.
var identifierLike = regexp.MustCompile(`^([a-z]+(_[a-z]+)*_[0-9a-f]{32}|[0-9a-f]{40}|[0-9a-f]{64}|[a-z]+(_[a-z]+)+)$`)

// redact bounds reported text and drops URLs and token-like strings.
func redact(value string) string {
	return short(secretLike.ReplaceAllStringFunc(short(value, 600), func(match string) string {
		if identifierLike.MatchString(match) {
			return match
		}
		return "[redacted]"
	}), 300)
}

// reportIssue lets a project write credential open or resolve one worker's
// wake problem. It maps onto the single open (kind, project/worker) issue, so
// a repeated open only bumps it and never sends a second notice.
func reportIssue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind, worker := r.PathValue("kind"), r.PathValue("worker_id")
		var body reportRequest
		if err := core.ReadJSONLimit(w, r, &body, 4096); err != nil {
			core.WriteError(w, err)
			return
		}
		if !ReportedKinds[kind] || !entityIDPattern.MatchString(worker) || !strings.HasPrefix(worker, "worker_") || body.State != "open" && body.State != "resolved" || len(body.Detail) > 2000 || body.Reference != "" && (kind != "controller_fault" || !referencePattern.MatchString(body.Reference)) {
			core.WriteError(w, core.Fail("validation_failed", "Report kind wake_failed, wake_stuck or controller_fault for a worker_ identity with state open or resolved and a short detail; only controller_fault takes a reference, one FireController ID.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		raw, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "instance.health.report", Target: worker + ":" + kind, Key: key, Request: body}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := core.CheckWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return nil, err
			}
			now := time.Now().UTC()
			subject := scope.ProjectID + "/" + worker
			if body.Reference != "" {
				subject += "/" + body.Reference
			}
			if body.State == "open" {
				detail := redact(body.Detail)
				if detail == "" && kind == "controller_fault" {
					detail = "Reported without detail."
				} else if detail == "" {
					detail = "Reported by the worker wake helper."
				}
				ops, err := readOperators(ctx, tx)
				if err != nil {
					return nil, err
				}
				if err = observe(ctx, tx, ops, now, observation{kind: kind, subject: subject, severity: "warning", escalate: reportEscalate, detail: detail}); err != nil {
					return nil, err
				}
			} else {
				issue, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE kind=? AND subject=? AND state='open'`, kind, subject))
				if errors.Is(err, sql.ErrNoRows) {
					return ReportResult{Outcome: "unchanged"}, nil
				}
				if err != nil {
					return nil, err
				}
				ops, err := readOperators(ctx, tx)
				if err != nil {
					return nil, err
				}
				if err = resolve(ctx, tx, ops, issue, stamp(now), "reported resolved"); err != nil {
					return nil, err
				}
			}
			issue, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE kind=? AND subject=? ORDER BY state='open' DESC,last_seen_at DESC LIMIT 1`, kind, subject))
			if err != nil {
				return nil, err
			}
			return ReportResult{Outcome: body.State, Issue: &issue}, nil
		})
		respond(w, json.RawMessage(raw), err)
	}
}

func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, value)
}

func forbidden() error {
	return core.Fail("forbidden", "Instance health is visible to instance administrators and, in the operations home project, to its operator workers and project managers.", 403)
}

func adminRequired() error {
	return core.Fail("instance_admin_required", "Changing instance health settings requires an instance administrator.", 403)
}

// visible checks the caller inside its authorized snapshot: an instance
// administrator from any project, or in the operations home project a
// configured operator worker or a project manager.
func visible(ctx context.Context, tx *sql.Tx, scope core.Scope) (string, error) {
	var home string
	err := tx.QueryRowContext(ctx, `SELECT operations_home_project_id FROM instance_health_settings WHERE id=1`).Scan(&home)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if home != "" && home == scope.ProjectID {
		var operator bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM instance_operators WHERE project_id=? AND worker_id=?)`, home, scope.WorkerID).Scan(&operator); err != nil {
			return "", err
		}
		if operator && scope.WorkerID != "" {
			return home, nil
		}
		if err = core.CheckProjectAdministrator(ctx, tx, home, scope.PrincipalID, scope.WorkerID); err == nil {
			return home, nil
		}
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != "forbidden" {
			return "", err
		}
	}
	admin, err := core.IsInstanceAdministrator(ctx, tx, scope.PrincipalID)
	if err != nil {
		return "", err
	}
	if !admin {
		return "", forbidden()
	}
	return home, nil
}

func listIssues(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, err := core.QueryKeys(r, "validation_failed", "state", "limit", "stuck_work")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		state, limit := "open", 50
		if values, ok := query["state"]; ok {
			if len(values) != 1 || values[0] != "open" && values[0] != "all" {
				core.WriteError(w, core.Fail("validation_failed", "Use state open or all.", 400))
				return
			}
			state = values[0]
		}
		if values, ok := query["limit"]; ok {
			n, err := strconv.Atoi(strings.Join(values, ","))
			if err != nil || len(values) != 1 || n < 1 || n > 100 {
				core.WriteError(w, core.Fail("validation_failed", "Use a limit from 1 through 100.", 400))
				return
			}
			limit = n
		}
		withStuck := false
		if values, ok := query["stuck_work"]; ok {
			if len(values) != 1 || values[0] != "true" {
				core.WriteError(w, core.Fail("validation_failed", "Use stuck_work=true.", 400))
				return
			}
			withStuck = true
		}
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result := IssueList{Issues: []Issue{}}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			home, err := visible(ctx, tx, scope)
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "forbidden" {
				// Browsers ask from every project; a caller without access
				// learns only that, without an error response.
				return nil
			}
			if err != nil {
				return err
			}
			result.Visible, result.OperationsHomeProjectID = true, home
			if home != "" {
				if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM instance_operators WHERE project_id=?)`, home).Scan(&result.OperatorsConfigured); err != nil {
					return err
				}
			}
			// Agent work waits (owned conditions) are not health issues.
			filter := `WHERE state='open' AND ` + operatorIssue
			if state == "all" {
				filter = `WHERE ` + operatorIssue
			}
			if withStuck {
				if result.StuckWork, err = readStuckWork(ctx, tx); err != nil {
					return err
				}
			}
			rows, err := tx.QueryContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues `+filter+` ORDER BY state DESC,last_seen_at DESC LIMIT ?`, limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				issue, err := scanIssue(rows)
				if err != nil {
					return err
				}
				result.Issues = append(result.Issues, issue)
			}
			return rows.Err()
		})
		respond(w, result, err)
	}
}

func readIssue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("issue_id")
		if !issueIDPattern.MatchString(id) {
			core.WriteError(w, core.Fail("validation_failed", "Use a health_issue_ identity.", 400))
			return
		}
		// Older strict clients refuse unknown fields, so a controller_fault's
		// triage bundle is added only on this explicit opt-in.
		query, err := core.QueryKeys(r, "validation_failed", "triage")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		withTriage := query.Get("triage") == "true"
		if query.Has("triage") && !withTriage {
			core.WriteError(w, core.Fail("validation_failed", "Use triage=true or omit it.", 400))
			return
		}
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var issue Issue
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := visible(ctx, tx, scope); err != nil {
				return err
			}
			issue, err = scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE id=?`, id))
			if errors.Is(err, sql.ErrNoRows) {
				return core.Fail("not_found", "The health issue is unavailable.", 404)
			}
			if err != nil || !withTriage {
				return err
			}
			issue.Triage, err = buildTriage(ctx, tx, issue, time.Now().UTC())
			return err
		})
		respond(w, issue, err)
	}
}

func resolveIssue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("issue_id")
		var body resolveRequest
		if err := core.ReadJSONLimit(w, r, &body, 4096); err != nil {
			core.WriteError(w, err)
			return
		}
		note := short(body.Note, 300)
		if !issueIDPattern.MatchString(id) || note == "" || note != strings.TrimSpace(body.Note) {
			core.WriteError(w, core.Fail("validation_failed", "Use a health_issue_ identity and a short non-empty note.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		raw, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "instance.health.resolve", Target: id, Key: key, Request: body}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if _, err := visible(ctx, tx, scope); err != nil {
				return nil, err
			}
			issue, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE id=?`, id))
			if errors.Is(err, sql.ErrNoRows) {
				return nil, core.Fail("not_found", "The health issue is unavailable.", 404)
			}
			if err != nil {
				return nil, err
			}
			if issue.State == "open" {
				ops, err := readOperators(ctx, tx)
				if err != nil {
					return nil, err
				}
				at := stamp(time.Now())
				if err = resolve(ctx, tx, ops, issue, at, "closed manually: "+note); err != nil {
					return nil, err
				}
				issue.State, issue.ResolvedAt, issue.ResolutionNote = "resolved", at, short("closed manually: "+note, 400)
			}
			return issue, nil
		})
		respond(w, json.RawMessage(raw), err)
	}
}

func loadSettings(ctx context.Context, tx *sql.Tx, monitor *Monitor) (Settings, error) {
	s := Settings{Operators: []Operator{}, PushConfigured: monitor != nil && monitor.config.Pusher != nil}
	err := tx.QueryRowContext(ctx, `SELECT operations_home_project_id,updated_at FROM instance_health_settings WHERE id=1`).Scan(&s.OperationsHomeProjectID, &s.UpdatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,worker_id FROM instance_operators ORDER BY project_id,worker_id LIMIT ?`, maxOperators)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var o Operator
		if err = rows.Scan(&o.ProjectID, &o.WorkerID); err != nil {
			return s, err
		}
		s.Operators = append(s.Operators, o)
	}
	return s, rows.Err()
}

func readSettings(store *core.Store, monitor *Monitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var s Settings
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := visible(ctx, tx, scope); err != nil {
				return err
			}
			s, err = loadSettings(ctx, tx, monitor)
			return err
		})
		respond(w, s, err)
	}
}

// writeSettings replaces the home project and its operator workers.
func writeSettings(store *core.Store, monitor *Monitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body settingsRequest
		if err := core.ReadJSONLimit(w, r, &body, 8192); err != nil {
			core.WriteError(w, err)
			return
		}
		valid := entityIDPattern.MatchString(body.OperationsHomeProjectID) && strings.HasPrefix(body.OperationsHomeProjectID, "project_") && len(body.Operators) <= maxOperators
		seen := map[string]bool{}
		for _, worker := range body.Operators {
			valid = valid && entityIDPattern.MatchString(worker) && strings.HasPrefix(worker, "worker_") && !seen[worker]
			seen[worker] = true
		}
		if !valid {
			core.WriteError(w, core.Fail("validation_failed", "Use an operations home project_ identity and at most 16 distinct worker_ identities in it.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		raw, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "instance.health.settings", Target: "instance", Key: key, Request: body}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			admin, err := core.IsInstanceAdministrator(ctx, tx, scope.PrincipalID)
			if err != nil {
				return nil, err
			}
			if !admin {
				return nil, adminRequired()
			}
			var exists bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=?)`, body.OperationsHomeProjectID).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				return nil, core.Fail("not_found", "The operations home project is unavailable.", 404)
			}
			for _, worker := range body.Operators {
				if err = core.CheckActiveWorker(ctx, tx, body.OperationsHomeProjectID, worker); err != nil {
					return nil, err
				}
			}
			at := stamp(time.Now())
			if _, err = tx.ExecContext(ctx, `INSERT INTO instance_health_settings(id,operations_home_project_id,actor_id,updated_at) VALUES(1,?,?,?)
 ON CONFLICT(id) DO UPDATE SET operations_home_project_id=excluded.operations_home_project_id,actor_id=excluded.actor_id,updated_at=excluded.updated_at`, body.OperationsHomeProjectID, scope.PrincipalID, at); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM instance_operators`); err != nil {
				return nil, err
			}
			for _, worker := range body.Operators {
				if _, err = tx.ExecContext(ctx, `INSERT INTO instance_operators(project_id,worker_id) VALUES(?,?)`, body.OperationsHomeProjectID, worker); err != nil {
					return nil, err
				}
			}
			return loadSettings(ctx, tx, monitor)
		})
		respond(w, json.RawMessage(raw), err)
	}
}

func testPush(store *core.Store, monitor *Monitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			_, err := visible(ctx, tx, scope)
			return err
		}); err != nil {
			core.WriteError(w, err)
			return
		}
		respond(w, map[string]string{"outcome": "sent"}, monitor.TestPush(r.Context()))
	}
}
