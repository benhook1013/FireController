package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewsize"
	"github.com/benhook1013/FireController/internal/strictjson"
)

type queueWindowCursor struct {
	View               string `json:"view"`
	Snapshot           string `json:"snapshot"`
	Position           int    `json:"position"`
	Cutoff             string `json:"cutoff,omitempty"`
	SortingRevision    int64  `json:"sorting_revision,omitempty"`
	PriorityRevision   int64  `json:"priority_revision,omitempty"`
	RetainedMergeOrder bool   `json:"retained_merge_order,omitempty"`
}

func queueWindowAfter(view, after string, now time.Time) (queueWindowCursor, error) {
	value := queueWindowCursor{View: view, Position: -1}
	if view == "recent" {
		value.Cutoff = now.UTC().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	}
	if after == "" {
		return value, nil
	}
	value = queueWindowCursor{}
	if strictjson.Decode([]byte(after), &value) != nil || value.View != view || value.Position < 0 || value.SortingRevision < 0 || value.PriorityRevision < 0 || value.Snapshot == "" || len(value.Snapshot) > 128 {
		return value, validationError("Use a valid cursor from this queue view.")
	}
	if view == "recent" {
		cutoff, err := time.Parse(time.RFC3339Nano, value.Cutoff)
		if err != nil || cutoff.IsZero() || cutoff.UTC().Format(time.RFC3339Nano) != value.Cutoff {
			return value, validationError("Use a valid cursor from this queue view.")
		}
	} else if value.Cutoff != "" {
		return value, validationError("Use a valid cursor from this queue view.")
	}
	canonical, _ := json.Marshal(value)
	if string(canonical) != after {
		return value, validationError("Use a valid cursor from this queue view.")
	}
	return value, nil
}

const compactQueueWindowSQL = `SELECT p.position,p.state,CASE WHEN length(CAST(p.metadata_json AS BLOB))<=4096 THEN p.metadata_json ELSE NULL END
	FROM review_pulls p WHERE p.project_id=? AND p.snapshot_id=? AND p.delivery_selected=1 AND NOT EXISTS (
	SELECT 1 FROM review_retired_pulls retired WHERE retired.project_id=p.project_id AND retired.snapshot_id=p.snapshot_id AND retired.number=p.number)`

type queueMergedTime struct {
	position int
	instant  time.Time
}

// Only compact metadata from the selected snapshot is streamed, never run or
// finding archives. Exact Go instants preserve offsets/nanoseconds and validate
// even hidden metadata. The existing Store.Read deadline bounds this O(queue)
// pass; newest retains only two candidates, not the lifetime queue.
func inspectQueueWindow(ctx context.Context, tx *sql.Tx, project, snapshot string) ([2]queueMergedTime, *int, error) {
	newest := [2]queueMergedTime{{position: -1}, {position: -1}}
	rows, err := tx.QueryContext(ctx, compactQueueWindowSQL+` ORDER BY p.position`, project, snapshot)
	if err != nil {
		return newest, nil, err
	}
	defer rows.Close()
	var head *int
	headSeen := false
	for rows.Next() {
		position, state, metadata, err := scanQueueWindow(rows)
		if err != nil {
			return newest, nil, err
		}
		if !headSeen && state != "merged" && state != "closed" {
			headSeen = true
			if state == "open" {
				head = &position
			}
		}
		if metadata.MergedAt == "" {
			continue
		}
		instant, _ := time.Parse(time.RFC3339Nano, metadata.MergedAt)
		candidate := queueMergedTime{position, instant}
		for index := range newest {
			// Ascending configured order is the stable tie breaker.
			if newest[index].position < 0 || instant.After(newest[index].instant) {
				if index == 0 {
					newest[1] = newest[0]
				}
				newest[index] = candidate
				break
			}
		}
	}
	return newest, head, rows.Err()
}

func scanQueueWindow(rows *sql.Rows) (int, string, PullDisplayMetadata, error) {
	var position int
	var state string
	var raw sql.NullString
	if err := rows.Scan(&position, &state, &raw); err != nil {
		return 0, "", PullDisplayMetadata{}, err
	}
	if !raw.Valid {
		return 0, "", PullDisplayMetadata{}, historyInconsistent()
	}
	metadata, err := ReadPullMetadata(raw.String, state)
	return position, state, metadata, err
}

func queueWindowPositions(ctx context.Context, tx *sql.Tx, project string, cursor queueWindowCursor, newest [2]queueMergedTime, limit int) ([]int, error) {
	rows, err := tx.QueryContext(ctx, compactQueueWindowSQL+" AND p.position>? ORDER BY p.position", project, cursor.Snapshot, cursor.Position)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cutoff, _ := time.Parse(time.RFC3339Nano, cursor.Cutoff)
	positions := make([]int, 0, limit+1)
	for rows.Next() {
		position, state, metadata, err := scanQueueWindow(rows)
		if err != nil {
			return nil, err
		}
		instant, _ := time.Parse(time.RFC3339Nano, metadata.MergedAt)
		visible := state != "merged" || metadata.MergedAt == "" || !instant.Before(cutoff) || position == newest[0].position || position == newest[1].position
		if visible {
			positions = append(positions, position)
			if len(positions) == limit+1 {
				break
			}
		}
	}
	return positions, rows.Err()
}

func readQueueWindow(ctx context.Context, store *core.Store, windows *queueWindowCache, scope core.Scope, view, token string, limit int, displayStart, topology, mergeProjection bool) (QueueResponse, error) {
	filter := "reviews.queue:" + view + ":v1"
	topology = topology && view == "recent"
	history := view == "merged"
	if topology {
		filter += ":topology"
	} else if history {
		filter += ":chronological"
	}
	after, err := store.ParseCursor(scope, filter, token)
	if err != nil {
		return QueueResponse{}, err
	}
	cursor, err := queueWindowAfter(view, after, time.Now())
	if err != nil {
		return QueueResponse{}, err
	}
	// Existing signed topology cursors retain their original display-order
	// tie-break. Fresh pages select retained order and keep it for all
	// continuations, so a service upgrade cannot skip or repeat rows.
	if topology && token == "" {
		cursor.RetainedMergeOrder = true
	}
	response := QueueResponse{ProjectID: scope.ProjectID, Items: make([]PullSummary, 0, limit)}
	err = store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, cursor.Snapshot)
		if err != nil {
			return err
		}
		if !found {
			if cursor.Snapshot != "" {
				return notFound("The review snapshot is unavailable.")
			}
			return nil
		}
		response.Configured = true
		setMetaQueue(&response, meta)
		cursor.Snapshot = meta.SnapshotID
		sortMode, sortRevision := "auto", int64(0)
		var priority QueuePriority
		var configured []int64
		if topology {
			sortMode, sortRevision, configured, err = queueSortingConfiguration(ctx, tx, scope.ProjectID)
			if err != nil {
				return err
			}
			priority, err = ReadQueuePriority(ctx, tx, scope.ProjectID)
			if err != nil {
				return err
			}
			if token != "" && (cursor.SortingRevision != sortRevision || cursor.PriorityRevision != priority.Revision) {
				return validationError("Queue sorting changed; reload the queue.")
			}
			cursor.SortingRevision = sortRevision
			cursor.PriorityRevision = priority.Revision
		}

		// Cache entries are looked up only after rechecking the signed pin,
		// source identity, history floor and current policy revisions above.
		key := queueWindowPlanKey{
			project: scope.ProjectID, snapshot: meta.SnapshotID, source: meta.Source, view: view, mode: sortMode,
			revision: meta.Revision, repository: meta.RepositoryID, sorting: sortRevision, priority: priority.Revision,
			topology: topology, moved: mergeProjection && !history, retainedMergeOrder: cursor.RetainedMergeOrder,
		}
		if topology {
			key.cutoff = cursor.Cutoff
			key.policy = sha256.Sum256([]byte(mustJSON([][]int64{configured, priority.PriorityPulls})))
		}
		epoch, cacheEnabled, err := queueWindowCacheEpoch(ctx, tx)
		if err != nil {
			return err
		}
		key.epoch = epoch
		var plan *queueWindowPlan
		if cacheEnabled {
			plan = windows.get(key)
		}
		if plan == nil {
			plan, err = buildQueueWindowPlan(ctx, tx, key, configured, priority)
			if err != nil {
				return err
			}
			if cacheEnabled {
				windows.put(key, plan)
			}
		}
		if plan.head >= 0 {
			response.HeadPosition = new(plan.head)
		}
		var positions []int
		type pageRank struct {
			display int
			parent  int64
			moved   bool
		}
		var displayPositions map[int]pageRank
		if topology || history {
			// The signed position indexes the retained compact vector, not
			// the mutable queue. Slice only the requested page and lookahead.
			displayPositions = make(map[int]pageRank, limit+1)
			if cursor.Position < len(plan.ordered)-1 {
				start := cursor.Position + 1
				end := start + min(limit+1, len(plan.ordered)-start)
				positions = make([]int, 0, end-start)
				for i := start; i < end; i++ {
					n := plan.ordered[i]
					display := i
					if history {
						display = len(plan.ordered) - 1 - i
					}
					positions = append(positions, n.physical)
					displayPositions[n.physical] = pageRank{display, n.parent, n.moved}
				}
			}
		} else {
			positions, err = queueWindowPositions(ctx, tx, scope.ProjectID, cursor, plan.newest, limit)
			if err != nil {
				return err
			}
		}
		response.HasMore = len(positions) > limit
		if response.HasMore {
			positions = positions[:limit]
		}
		if len(positions) == 0 {
			return nil
		}
		// Eligibility precedes pagination; only the selected bounded page loads
		// detailed compact summaries.
		placeholders := make([]string, len(positions))
		args := []any{scope.ProjectID, meta.SnapshotID}
		for index, position := range positions {
			placeholders[index] = "?"
			args = append(args, position)
		}
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT p.number,p.title,p.state,p.head_sha,p.base_ref,p.base_sha,p.ci_state,p.mergeability,p.complete,p.run_count,p.attempt_count,p.recent_runs_json,p.latest_attempts_json,p.metadata_json,p.position FROM review_pulls p WHERE p.project_id=? AND p.snapshot_id=? AND p.delivery_selected=1 AND p.position IN (%s) AND NOT EXISTS (
 SELECT 1 FROM review_retired_pulls retired WHERE (retired.project_id,retired.snapshot_id,retired.number)=(p.project_id,p.snapshot_id,p.number)) ORDER BY p.position`, strings.Join(placeholders, ",")), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item PullSummary
			var complete, position int
			var recentJSON, latestJSON, metadataJSON string
			if err := rows.Scan(&item.Number, &item.Title, &item.State, &item.HeadSHA, &item.BaseRef, &item.BaseSHA, &item.CIState, &item.Mergeability, &complete, &item.RunCount, &item.AttemptCount, &recentJSON, &latestJSON, &metadataJSON, &position); err != nil {
				return err
			}
			metadata, err := ReadPullMetadata(metadataJSON, item.State)
			if err != nil {
				return err
			}
			item.Diff, item.IsDraft, item.MergedAt, item.mergeStateStatus = metadata.Diff, metadata.IsDraft, metadata.MergedAt, metadata.MergeStateStatus
			if displayPositions != nil {
				rank, ok := displayPositions[position]
				if !ok {
					return historyInconsistent()
				}
				position, item.ParentPullNumber, item.ParentBaseMoved = rank.display, rank.parent, rank.moved
			} else if mergeProjection {
				i, ok := slices.BinarySearchFunc(plan.moves, item.Number, func(m queueWindowMove, number int64) int {
					if m.number < number {
						return -1
					}
					if m.number > number {
						return 1
					}
					return 0
				})
				if ok {
					item.ParentPullNumber = plan.moves[i].parent
					item.ParentBaseMoved = true
				}
			}
			if item.State == "open" {
				_, item.Priority = slices.BinarySearch(priority.PriorityPulls, item.Number)
			}
			item.QueuePosition, item.Complete = &position, complete != 0
			if err := fillChannelRunCounts(ctx, tx, scope.ProjectID, meta, &item); err != nil {
				return err
			}
			if err := strictStoredJSON(recentJSON, &item.RecentRuns); err != nil {
				return err
			}
			if err := fillRecentRunSources(ctx, tx, scope.ProjectID, meta.SnapshotID, item.Number, item.RecentRuns); err != nil {
				return err
			}
			if err := strictStoredJSON(latestJSON, &item.LatestAttempts); err != nil {
				return err
			}
			response.Items = append(response.Items, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(response.Items) != len(positions) {
			return historyInconsistent()
		}
		if displayPositions != nil {
			slices.SortFunc(response.Items, func(a, b PullSummary) int { return *a.QueuePosition - *b.QueuePosition })
			if history {
				slices.Reverse(response.Items)
			}
		}
		attachReviewSizes(ctx, tx, scope.ProjectID, meta.SnapshotID, response.Items)
		if mergeProjection {
			includeMergeStatus(response.Items)
		}
		if response.HasMore {
			if displayPositions != nil {
				cursor.Position += len(positions)
			} else {
				cursor.Position = positions[len(positions)-1]
			}
			payload, _ := json.Marshal(cursor)
			response.Cursor = store.Cursor(scope, filter, string(payload))
		}
		if displayStart {
			if err := rows.Close(); err != nil {
				return err
			}
			return attachQueueDisplayStarts(ctx, tx, scope.ProjectID, meta.SnapshotID, response.Items)
		}
		return nil
	})
	return response, err
}

// Execution owns the full retained configuration. This read-only projection
// selects only ordering policy; it never grants dispatch eligibility.
func queueSortingConfiguration(ctx context.Context, tx *sql.Tx, project string) (string, int64, []int64, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_execution_config')`).Scan(&exists); err != nil {
		return "", 0, nil, err
	}
	if !exists {
		return "auto", 0, nil, nil
	}
	var revision int64
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT revision,body_json FROM review_execution_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, project).Scan(&revision, &raw)
	if err == sql.ErrNoRows {
		return "auto", 0, nil, nil
	}
	if err != nil {
		return "", 0, nil, err
	}
	var c struct {
		Mode  string  `json:"mode"`
		Queue []int64 `json:"queue"`
	}
	if len(raw) > 8192 || strictjson.Validate([]byte(raw)) != nil || json.Unmarshal([]byte(raw), &c) != nil || revision < 1 || c.Queue == nil || len(c.Queue) > 100 {
		return "", 0, nil, core.Fail("storage_unavailable", "Stored queue sorting is unavailable.", 500)
	}
	switch c.Mode {
	case "", "independent", "stacked":
		// Dispatch admission mode does not choose the display order. Use
		// the default display policy for real execution configurations.
		c.Mode = "auto"
	case "auto", "manual":
	default:
		return "", 0, nil, core.Fail("storage_unavailable", "Stored queue sorting is unavailable.", 500)
	}
	seen := map[int64]bool{}
	for _, n := range c.Queue {
		if n < 1 || seen[n] {
			return "", 0, nil, core.Fail("storage_unavailable", "Stored queue sorting is unavailable.", 500)
		}
		seen[n] = true
	}
	return c.Mode, revision, c.Queue, nil
}
func savedQueueNodes(nodes []queueNode, configured []int64) []queueNode {
	if configured == nil {
		return nodes
	}
	result := slices.Clone(nodes)
	rank := map[int64]int{}
	for i, n := range configured {
		rank[n] = i
	}
	slices.SortStableFunc(result, func(a, b queueNode) int {
		ar, aok := rank[a.number]
		br, bok := rank[b.number]
		if aok && bok {
			return ar - br
		}
		if aok {
			return -1
		}
		if bok {
			return 1
		}
		return 0
	})
	return result
}

const QueuePrioritySchema = `CREATE TABLE review_queue_priority (project_id TEXT PRIMARY KEY NOT NULL REFERENCES projects(id),revision INTEGER NOT NULL CHECK(revision>0),pulls_json TEXT NOT NULL)`

type QueuePriority struct {
	ProjectID     string  `json:"project_id"`
	Revision      int64   `json:"revision"`
	PriorityPulls []int64 `json:"priority_pulls"`
}

func ValidPriorityPulls(pulls []int64) bool {
	if pulls == nil || len(pulls) > 100 {
		return false
	}
	for i, pull := range pulls {
		if pull <= 0 || pull > 2147483647 || i > 0 && pull <= pulls[i-1] {
			return false
		}
	}
	return true
}

type retainedQueuePriorityError struct{ error }

func (e *retainedQueuePriorityError) Unwrap() error { return e.error }

// IsRetainedQueuePriorityError reports malformed persisted priority data, not a failed SQL read.
func IsRetainedQueuePriorityError(err error) bool {
	var priority *retainedQueuePriorityError
	return errors.As(err, &priority)
}

func unavailableQueuePriority() error {
	return &retainedQueuePriorityError{
		core.Fail("storage_unavailable", "Stored review queue priority is unavailable.", 503),
	}
}

func decodeQueuePriority(result *QueuePriority, raw sql.NullString) error {
	if !raw.Valid {
		return unavailableQueuePriority()
	}
	return decodeQueuePriorityJSON(result, raw.String)
}

func decodeQueuePriorityJSON(result *QueuePriority, raw string) error {
	if result.Revision < 1 || len(raw) > 1200 || json.Unmarshal([]byte(raw), &result.PriorityPulls) != nil || !ValidPriorityPulls(result.PriorityPulls) {
		return unavailableQueuePriority()
	}
	canonical, _ := json.Marshal(result.PriorityPulls)
	if string(canonical) != raw {
		return unavailableQueuePriority()
	}
	return nil
}

func ReadQueuePriority(ctx context.Context, tx *sql.Tx, project string) (QueuePriority, error) {
	result := QueuePriority{ProjectID: project, PriorityPulls: []int64{}}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_queue_priority')`).Scan(&exists); err != nil || !exists {
		return result, err
	}
	var raw sql.NullString
	var revision sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(revision)='integer' THEN revision END,CASE WHEN typeof(pulls_json)='text' AND length(CAST(pulls_json AS BLOB))<=1200 THEN pulls_json END FROM review_queue_priority WHERE project_id=?`, project).Scan(&revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !revision.Valid {
		return result, unavailableQueuePriority()
	}
	result.Revision = revision.Int64
	err = decodeQueuePriority(&result, raw)
	return result, err
}

func ValidateQueuePrioritySnapshot(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT project_id,CASE WHEN typeof(revision)='integer' THEN revision END,CASE WHEN typeof(pulls_json)='text' AND length(CAST(pulls_json AS BLOB))<=1200 THEN pulls_json END FROM review_queue_priority`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var result QueuePriority
		var raw sql.NullString
		var revision sql.NullInt64
		if err := rows.Scan(&result.ProjectID, &revision, &raw); err != nil {
			return err
		}
		if !revision.Valid {
			return unavailableQueuePriority()
		}
		result.Revision = revision.Int64
		if err := decodeQueuePriority(&result, raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

func markPriorityNodes(nodes []queueNode, priority QueuePriority) {
	for i := range nodes {
		_, nodes[i].priority = slices.BinarySearch(priority.PriorityPulls, nodes[i].number)
	}
}

// Size limits are read-only context. The suggestion is a presentation preference;
// the maximum remains owned and enforced by review execution policy.
func readSizeLimits(ctx context.Context, tx *sql.Tx, project string) (reviewsize.Limits, error) {
	var limits reviewsize.Limits
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name IN ('project_presentations','review_policy_config')`)
	if err != nil {
		return limits, err
	}
	tables := map[string]bool{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return limits, err
		}
		tables[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return limits, err
	}
	for _, spec := range []struct {
		table, query, field string
		value               *int64
	}{
		{"project_presentations", `SELECT state_json FROM project_presentations WHERE project_id=?`, "suggested_max_pr_files", &limits.Suggested},
		{"review_policy_config", `SELECT body_json FROM review_policy_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, "max_review_files", &limits.Maximum},
	} {
		if !tables[spec.table] {
			continue
		}
		var raw string
		err = tx.QueryRowContext(ctx, spec.query, project).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return limits, err
		}
		if len(raw) > 20<<10 {
			return limits, historyInconsistent()
		}
		var fields map[string]json.RawMessage
		if strictjson.Decode([]byte(raw), &fields) != nil || fields == nil {
			return limits, historyInconsistent()
		}
		if value, found := fields[spec.field]; found {
			if string(value) == "null" || json.Unmarshal(value, spec.value) != nil || *spec.value < 0 || *spec.value > 100000 {
				return limits, historyInconsistent()
			}
		}
	}
	return limits, nil
}

func storedReviewSize(ctx context.Context, tx *sql.Tx, project, snapshot string, number int64, files *int64, retained int64, limits reviewsize.Limits) *reviewsize.Assessment {
	if limits.Suggested == 0 && limits.Maximum == 0 {
		return nil
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT s.revision FROM review_snapshots s WHERE s.project_id=? AND s.snapshot_id=?
 AND s.revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||s.project_id),1)`, project, snapshot).Scan(&revision); err != nil {
		return reviewsize.Unavailable(number)
	}
	witness, err := readReviewSizeCompletion(ctx, tx, project, number, revision)
	if err != nil || witness.count > retained {
		return reviewsize.Unavailable(number)
	}
	return reviewsize.Assess(number, limits, files, &witness.count, retained)
}

// Optional sizing must not spend the budget needed for the canonical page.
func optionalReviewSizeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 2*time.Millisecond {
			return nil, nil
		}
		budget = min(remaining/2, budget)
	}
	return context.WithTimeout(ctx, budget)
}

func attachReviewSizes(ctx context.Context, tx *sql.Tx, project, snapshot string, items []PullSummary) {
	ctx, cancel := optionalReviewSizeContext(ctx)
	if ctx == nil {
		return
	}
	defer cancel()
	limits, err := readSizeLimits(ctx, tx, project)
	for i := range items {
		p := &items[i]
		if p.State != "open" && p.State != "unknown" {
			continue
		}
		if err != nil {
			p.ReviewSize = reviewsize.Unavailable(p.Number)
			continue
		}
		var files *int64
		if p.Diff != nil {
			v := p.Diff.Files
			files = &v
		}
		p.ReviewSize = storedReviewSize(ctx, tx, project, snapshot, p.Number, files, p.RunCount, limits)
	}
}

// CurrentReviewSize is bounded local information for enqueue receipts and next
// targets. An unavailable optional read cannot refuse a successful action.
func CurrentReviewSize(ctx context.Context, tx *sql.Tx, project string, number int64) *reviewsize.Assessment {
	return reviewSizeAt(ctx, tx, project, "", number, "")
}

// ReviewSizeForHead never presents another candidate's observed file count as
// sizing for an explicitly requested head. Historical review context remains.
func ReviewSizeForHead(ctx context.Context, tx *sql.Tx, project string, number int64, head string) *reviewsize.Assessment {
	return reviewSizeAt(ctx, tx, project, "", number, head)
}

func reviewSizeAt(ctx context.Context, tx *sql.Tx, project, selectedSnapshot string, number int64, head string) *reviewsize.Assessment {
	limits, err := readSizeLimits(ctx, tx, project)
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	return reviewSizeWithLimits(ctx, tx, project, selectedSnapshot, number, head, limits)
}

func reviewSizeWithLimits(ctx context.Context, tx *sql.Tx, project, selectedSnapshot string, number int64, head string, limits reviewsize.Limits) *reviewsize.Assessment {
	if limits.Suggested == 0 && limits.Maximum == 0 {
		return nil
	}
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_workspace')`).Scan(&installed); err != nil {
		return reviewsize.Unavailable(number)
	}
	if !installed {
		return reviewsize.Assess(number, limits, nil, nil, 0)
	}
	var snapshot, raw, state, observedHead string
	var retained int64
	var err error
	if selectedSnapshot == "" {
		err = tx.QueryRowContext(ctx, `SELECT w.snapshot_id,p.metadata_json,p.run_count,p.state,p.head_sha FROM review_workspace w JOIN review_pulls p ON p.project_id=w.project_id AND p.snapshot_id=w.snapshot_id WHERE w.project_id=? AND p.number=?`, project, number).Scan(&snapshot, &raw, &retained, &state, &observedHead)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT snapshot_id,metadata_json,run_count,state,head_sha FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=?`, project, selectedSnapshot, number).Scan(&snapshot, &raw, &retained, &state, &observedHead)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return reviewsize.Assess(number, limits, nil, nil, 0)
	}
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	metadata, err := ReadPullMetadata(raw, state)
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	var files *int64
	if metadata.Diff != nil && (head == "" || observedHead == head) {
		v := metadata.Diff.Files
		files = &v
	}
	return storedReviewSize(ctx, tx, project, snapshot, number, files, retained, limits)
}

const selectReviewSizeCompletion = `SELECT start_revision,end_revision,completed_count
 FROM review_size_completions WHERE project_id=? AND pull_number=? AND start_revision<=?
 ORDER BY start_revision DESC LIMIT 1`

type reviewSizeCompletion struct {
	start int64
	end   sql.NullInt64
	count int64
}

// An expired newest start is a gap, not a reason to scan backwards or assume
// zero. Visible owners, including genuine zero-count owners, require a witness.
func readReviewSizeCompletion(ctx context.Context, q HistoryQuery, project string, pull, revision int64) (reviewSizeCompletion, error) {
	var w reviewSizeCompletion
	err := q.QueryRowContext(ctx, selectReviewSizeCompletion, project, pull, revision).Scan(&w.start, &w.end, &w.count)
	if err != nil {
		return reviewSizeCompletion{}, err
	}
	if w.start < 1 || w.count < 0 || w.end.Valid && w.end.Int64 <= w.start {
		return reviewSizeCompletion{}, historyInconsistent()
	}
	if w.end.Valid && revision >= w.end.Int64 {
		return reviewSizeCompletion{}, sql.ErrNoRows
	}
	return w, nil
}
