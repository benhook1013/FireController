package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
)

// Watched branches are the branches of a project's repository whose CI the
// instance health monitor watches: a red head opens a branch_ci_failed issue
// for the operators. The project manager picks them at project setup and can
// replace them later; nothing is added automatically. See
// docs/instance-health.md#watched-branch-ci.

const watchedBranchesV1Table = `CREATE TABLE project_watched_branches(project_id TEXT PRIMARY KEY REFERENCES projects(id),branches_json TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL)`

// WatchedBranchesSchemaSQL is the canonical definition for backup inspection.
func WatchedBranchesSchemaSQL() string { return watchedBranchesV1Table }

func (s *Store) ensureWatchedBranches(ctx context.Context) error {
	return s.EnsureSchema(ctx, "project_watched_branches", []string{watchedBranchesV1Table})
}

// MaxWatchedBranches bounds one project's list; each costs a few GitHub
// reads every health check.
const MaxWatchedBranches = 10

// WatchedBranches is one project's current list. Revision 0 means never set.
type WatchedBranches struct {
	ProjectID string   `json:"project_id"`
	Branches  []string `json:"branches"`
	Revision  int64    `json:"revision"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// ValidBranchName accepts a plain Git branch name (no refs/heads/ prefix).
func ValidBranchName(value string) bool {
	if value == "" || len(value) > 200 || strings.HasPrefix(value, "-") || strings.HasPrefix(value, "refs/") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") || strings.Contains(value, "@{") || value == "@" {
		return false
	}
	if strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune("~^:?*[\\", r)
	}) >= 0 {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// ValidWatchedBranches accepts zero to MaxWatchedBranches distinct names.
func ValidWatchedBranches(branches []string) bool {
	if branches == nil || len(branches) > MaxWatchedBranches {
		return false
	}
	seen := map[string]bool{}
	for _, b := range branches {
		if !ValidBranchName(b) || seen[b] {
			return false
		}
		seen[b] = true
	}
	return true
}

// ReadWatchedBranches returns a project's list; an unset project has none.
func ReadWatchedBranches(ctx context.Context, q querier, project string) (WatchedBranches, error) {
	out := WatchedBranches{ProjectID: project, Branches: []string{}}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT branches_json,revision,updated_at FROM project_watched_branches WHERE project_id=?`, project).Scan(&raw, &out.Revision, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, storageError(err)
	}
	if json.Unmarshal([]byte(raw), &out.Branches) != nil || !ValidWatchedBranches(out.Branches) {
		return out, Fail("storage_unavailable", "Stored watched branches are unavailable.", 500)
	}
	return out, nil
}

// ReplaceWatchedBranches sets a project's list under an exact revision guard
// (0 for a project never set).
func ReplaceWatchedBranches(ctx context.Context, tx *sql.Tx, project, actor string, expected int64, branches []string, now time.Time) (WatchedBranches, error) {
	if !ValidWatchedBranches(branches) {
		return WatchedBranches{}, Fail("validation_failed", "Give zero to ten distinct plain branch names, such as main and develop.", 400)
	}
	current, err := ReadWatchedBranches(ctx, tx, project)
	if err != nil {
		return current, err
	}
	if current.Revision != expected {
		return current, &Error{Code: "revision_conflict", Message: "The watched branches changed; read them again and retry with the current revision.", Status: 409, Details: map[string]int64{"current_revision": current.Revision}}
	}
	raw, err := json.Marshal(branches)
	if err != nil {
		return current, err
	}
	at := ReceiptTimestamp(now)
	if _, err = tx.ExecContext(ctx, `INSERT INTO project_watched_branches(project_id,branches_json,revision,actor_id,updated_at) VALUES(?,?,1,?,?)
 ON CONFLICT(project_id) DO UPDATE SET branches_json=excluded.branches_json,revision=revision+1,actor_id=excluded.actor_id,updated_at=excluded.updated_at`, project, string(raw), actor, at); err != nil {
		return current, storageError(err)
	}
	return WatchedBranches{ProjectID: project, Branches: branches, Revision: expected + 1, UpdatedAt: at}, nil
}

// ProjectBranchWatch is one project's non-empty list with its repository.
type ProjectBranchWatch struct {
	ProjectID, ProjectName, Repository string
	RepositoryID                       int64
	Branches                           []string
}

// AllWatchedBranches lists every unarchived project's non-empty list, for the
// health monitor. Read-only.
func AllWatchedBranches(ctx context.Context, q rowsQuerier) ([]ProjectBranchWatch, error) {
	rows, err := q.QueryContext(ctx, `SELECT w.project_id,p.name,p.repository,p.github_repository_id,w.branches_json FROM project_watched_branches w JOIN projects p ON p.id=w.project_id
 WHERE NOT EXISTS(SELECT 1 FROM project_archives a WHERE a.project_id=w.project_id) ORDER BY w.project_id LIMIT 100`)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	var out []ProjectBranchWatch
	for rows.Next() {
		var p ProjectBranchWatch
		var raw string
		if err = rows.Scan(&p.ProjectID, &p.ProjectName, &p.Repository, &p.RepositoryID, &raw); err != nil {
			return nil, storageError(err)
		}
		if json.Unmarshal([]byte(raw), &p.Branches) != nil || !ValidWatchedBranches(p.Branches) {
			return nil, Fail("storage_unavailable", "Stored watched branches are unavailable.", 500)
		}
		if len(p.Branches) > 0 {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}
