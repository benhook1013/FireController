package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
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

func compactQueueWindowSQL(relation string) string {
	return `SELECT p.position,p.state,CASE WHEN length(CAST(p.metadata_json AS BLOB))<=512 THEN p.metadata_json ELSE NULL END
	FROM ` + relation + ` p WHERE p.project_id=? AND p.snapshot_id=? AND NOT EXISTS (
	SELECT 1 FROM review_retired_pulls retired WHERE retired.project_id=p.project_id AND retired.snapshot_id=p.snapshot_id AND retired.number=p.number)`
}

// recentFinishedLimit caps the merged and closed rows the recent queue shows
// above the open queue: the newest two always, then the rest of the recent
// window up to this many. A busy repository keeps its head on the first page;
// every finished PR stays in queue history.
const recentFinishedLimit = 10

type queueMergedTime struct {
	position int
	instant  time.Time
}

// Only compact metadata from the selected snapshot is streamed, never run or
// finding archives. Exact Go instants preserve offsets/nanoseconds and validate
// even hidden metadata. The existing Store.Read deadline bounds this O(queue)
// pass; newest retains only recentFinishedLimit candidates, not the lifetime
// queue.
func inspectQueueWindow(ctx context.Context, tx *sql.Tx, project, snapshot string) ([recentFinishedLimit]queueMergedTime, *int, error) {
	var newest [recentFinishedLimit]queueMergedTime
	for index := range newest {
		newest[index].position = -1
	}
	relation, err := QueuePullReadRelation(ctx, tx)
	if err != nil {
		return newest, nil, err
	}
	rows, err := tx.QueryContext(ctx, compactQueueWindowSQL(relation)+` ORDER BY p.position`, project, snapshot)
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
		finished := metadata.FinishedAt()
		if finished == "" {
			continue
		}
		instant, _ := time.Parse(time.RFC3339Nano, finished)
		candidate := queueMergedTime{position, instant}
		for index := range newest {
			// Ascending configured order is the stable tie breaker.
			if newest[index].position < 0 || instant.After(newest[index].instant) {
				copy(newest[index+1:], newest[index:])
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

func queueWindowPositions(ctx context.Context, tx *sql.Tx, project string, cursor queueWindowCursor, newest [recentFinishedLimit]queueMergedTime, limit int) ([]int, error) {
	relation, err := QueuePullReadRelation(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, compactQueueWindowSQL(relation)+" AND p.position>? ORDER BY p.position", project, cursor.Snapshot, cursor.Position)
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
		finished := metadata.FinishedAt()
		instant, _ := time.Parse(time.RFC3339Nano, finished)
		rank := slices.IndexFunc(newest[:], func(value queueMergedTime) bool { return value.position == position })
		visible := state != "merged" && state != "closed" || finished == "" && state == "merged" || rank >= 0 && (rank < 2 || !instant.Before(cutoff))
		if visible {
			positions = append(positions, position)
			if len(positions) == limit+1 {
				break
			}
		}
	}
	return positions, rows.Err()
}

func readQueueWindow(ctx context.Context, store *core.Store, scope core.Scope, view, token string, limit int, displayStart, topology, mergeProjection bool) (QueueResponse, error) {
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
		relation, err := QueuePullReadRelation(ctx, tx)
		if err != nil {
			return err
		}
		sortMode, sortRevision := "auto", int64(0)
		var priority QueuePriority
		var configured []int64
		if topology {
			sortMode, sortRevision, configured, err = queueSortingConfiguration(ctx, tx, scope.ProjectID)
			if err != nil {
				return err
			}
			if relation == "review_queue_pulls" {
				configured = nil // the snapshot already owns the exact saved order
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

		var positions []int
		var parents map[int64]int64
		var movedBases map[int64]bool
		var stackWaits map[int64][]PullStackWait
		var displayPositions map[int]int
		var nodes []queueNode
		var repository int64
		if topology || history || mergeProjection {
			nodes, repository, err = readQueueNodes(ctx, tx, scope.ProjectID, meta.SnapshotID)
			if err != nil {
				return err
			}
			if mergeProjection {
				if stackWaits, err = readStackWaits(ctx, tx, scope.ProjectID); err != nil {
					return err
				}
			}
			if mergeProjection && !topology && !history {
				parents = displayParents(nodes, repository)
				movedBases = parentBaseMovedFromParents(nodes, repository, parents)
			}
		}
		if topology || history {
			var ordered []queueNode
			if history {
				ordered = mergedQueueNodes(nodes)
			} else {
				cutoff, _ := time.Parse(time.RFC3339Nano, cursor.Cutoff)
				nodes = savedQueueNodes(nodes, configured)
				markPriorityNodes(nodes, priority)
				ordered, parents = orderedRecentNodesWithTie(nodes, repository, cutoff, sortMode, cursor.RetainedMergeOrder)
				if mergeProjection {
					movedBases = parentBaseMovedFromParents(nodes, repository, parents)
				}
			}
			displayPositions = make(map[int]int)
			headSeen := false
			for i, n := range ordered {
				if !headSeen && n.state != "merged" && n.state != "closed" {
					headSeen = true
					if n.state == "open" {
						response.HeadPosition = new(i)
					}
				}
				if i > cursor.Position && len(positions) <= limit {
					positions = append(positions, n.position)
					position := i
					if history {
						position = len(ordered) - 1 - i
					}
					displayPositions[n.position] = position
				}
			}
		} else {
			newest, head, err := inspectQueueWindow(ctx, tx, scope.ProjectID, meta.SnapshotID)
			if err != nil {
				return err
			}
			response.HeadPosition = head
			positions, err = queueWindowPositions(ctx, tx, scope.ProjectID, cursor, newest, limit)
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
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT p.number,p.title,p.state,p.head_sha,p.base_ref,p.base_sha,p.ci_state,p.mergeability,p.complete,p.run_count,p.attempt_count,p.recent_runs_json,p.latest_attempts_json,p.metadata_json,p.position FROM %s p WHERE p.project_id=? AND p.snapshot_id=? AND p.position IN (%s) ORDER BY p.position`, relation, strings.Join(placeholders, ",")), args...)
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
			item.Diff, item.IsDraft, item.MergedAt, item.closedAt, item.mergeStateStatus, item.autoMerge = metadata.Diff, metadata.IsDraft, metadata.MergedAt, metadata.ClosedAt, metadata.MergeStateStatus, metadata.AutoMerge
			if displayPositions != nil {
				position = displayPositions[position]
				item.ParentPullNumber = parents[item.Number]
			}
			if item.State == "open" {
				_, item.Priority = slices.BinarySearch(priority.PriorityPulls, item.Number)
			}
			if movedBases[item.Number] {
				item.ParentPullNumber = parents[item.Number]
				item.ParentBaseMoved = true
			}
			if item.State == "open" {
				item.StackWaits = stackWaitsFor(stackWaits, item.Number, item.HeadSHA)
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
