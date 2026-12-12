package reviews

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// DeferredFinding is one current finding decided as valid but not worth fixing
// now: a source decision, or a receiving PR's decision on a routed finding.
type DeferredFinding struct {
	PullNumber       int64  `json:"pull_number"`
	RunID            string `json:"run_id"`
	SourceRunID      string `json:"source_run_id"`
	Source           string `json:"source"`
	Channel          string `json:"channel"`
	Finding          int64  `json:"finding"`
	SourceFindingID  string `json:"source_finding_id"`
	Title            string `json:"title"`
	Severity         string `json:"severity"`
	Reason           string `json:"reason"`
	Actor            string `json:"actor"`
	DecidedAt        string `json:"decided_at"`
	RouteID          string `json:"route_id,omitempty"`
	TargetPullNumber int64  `json:"target_pull_number,omitempty"`
}

// DeferredFindings is one page of deferred findings, newest decision first.
type DeferredFindings struct {
	ProjectID  string            `json:"project_id"`
	PullNumber int64             `json:"pull_number,omitempty"`
	Total      int64             `json:"total"`
	Items      []DeferredFinding `json:"items"`
	Cursor     string            `json:"cursor,omitempty"`
	HasMore    bool              `json:"has_more"`
}

// The current run pointer selects each run's latest finding versions, so a
// finding later re-decided (accepted, rejected) leaves this list at once.
const deferredFindingsSQL = `WITH found AS (
 SELECT c.pull_number,c.id AS run_id,v.source,v.source_run_id,v.channel,f.position,f.source_finding_id,t.title,t.severity,
  CASE WHEN f.disposition='deferred' THEN f.decision_reason ELSE coalesce(json_extract(f.route_json,'$.reason'),'') END AS reason,
  CASE WHEN f.disposition='deferred' THEN f.actor ELSE coalesce(json_extract(f.route_json,'$.actor'),'') END AS actor,
  CASE WHEN f.disposition='deferred' THEN f.decided_at ELSE coalesce(json_extract(f.route_json,'$.decided_at'),'') END AS decided_at,
  CASE WHEN f.disposition='routed' THEN coalesce(json_extract(f.route_json,'$.id'),'') ELSE '' END AS route_id,
  CASE WHEN f.disposition='routed' THEN coalesce(json_extract(f.route_json,'$.target_pull_number'),0) ELSE 0 END AS target
 FROM review_current_runs c
 JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision
 JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision AND v.pull_number=m.pull_number
 JOIN review_finding_versions f ON f.project_id=m.project_id AND f.run_id=m.id AND f.run_version_revision=m.version_revision AND f.pull_number=m.pull_number
 JOIN review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision
 WHERE c.project_id=?1 AND (f.disposition='deferred' OR f.disposition='routed' AND json_extract(f.route_json,'$.disposition')='deferred'))
SELECT * FROM found WHERE (?2=0 OR pull_number=?2 OR target=?2)`

// ReadDeferredFindings pages the project's current deferred findings. It is a
// provider-free read of retained decisions; it changes nothing.
func ReadDeferredFindings(ctx context.Context, store *core.Store, scope core.Scope, pull int64, limit int, cursor string) (DeferredFindings, error) {
	out := DeferredFindings{ProjectID: scope.ProjectID, PullNumber: pull, Items: []DeferredFinding{}}
	if pull < 0 || pull > 2147483647 || limit < 0 || limit > 100 {
		return out, validationError("Use an optional PR number and a limit from 1 to 100.")
	}
	if limit == 0 {
		limit = 50
	}
	filter := "reviews.deferred:v1:" + strconv.FormatInt(pull, 10)
	after, err := store.ParseCursor(scope, filter, cursor)
	if err != nil {
		return out, err
	}
	// The cursor holds the last item's (decided_at, run_id, position) key.
	afterAt, afterRun, afterPosition := "", "", int64(-1)
	if after != "" {
		parts := strings.Split(after, "|")
		if len(parts) != 3 {
			return out, validationError("The cursor is invalid.")
		}
		afterAt, afterRun = parts[0], parts[1]
		if afterPosition, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
			return out, validationError("The cursor is invalid.")
		}
	}
	err = store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_current_runs')`).Scan(&exists); err != nil || !exists {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (`+deferredFindingsSQL+`)`, scope.ProjectID, pull).Scan(&out.Total); err != nil {
			return err
		}
		page := deferredFindingsSQL + ` AND (?3='' OR decided_at<?3 OR decided_at=?3 AND (run_id>?4 OR run_id=?4 AND position>?5)) ORDER BY decided_at DESC,run_id,position LIMIT ?6`
		rows, err := tx.QueryContext(ctx, page, scope.ProjectID, pull, afterAt, afterRun, afterPosition, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item DeferredFinding
			if err := rows.Scan(&item.PullNumber, &item.RunID, &item.Source, &item.SourceRunID, &item.Channel, &item.Finding, &item.SourceFindingID, &item.Title, &item.Severity, &item.Reason, &item.Actor, &item.DecidedAt, &item.RouteID, &item.TargetPullNumber); err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return DeferredFindings{ProjectID: scope.ProjectID, PullNumber: pull, Items: []DeferredFinding{}}, err
	}
	if len(out.Items) > limit {
		out.Items, out.HasMore = out.Items[:limit], true
		last := out.Items[limit-1]
		out.Cursor = store.Cursor(scope, filter, last.DecidedAt+"|"+last.RunID+"|"+strconv.FormatInt(last.Finding, 10))
	}
	return out, nil
}

func deferredFindings(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "pull_number", "limit", "cursor")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		number := func(key string) (int64, bool) {
			values, ok := query[key]
			if !ok {
				return 0, true
			}
			if len(values) != 1 {
				return 0, false
			}
			n, err := strconv.ParseInt(values[0], 10, 64)
			return n, err == nil && n > 0
		}
		pull, pullOK := number("pull_number")
		limit, limitOK := number("limit")
		cursors, hasCursor := query["cursor"]
		if !pullOK || !limitOK || hasCursor && len(cursors) != 1 || len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("Use optional single pull_number, limit and cursor values."))
			return
		}
		result, err := ReadDeferredFindings(r.Context(), store, scope, pull, int(limit), query.Get("cursor"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, result)
	}
}
