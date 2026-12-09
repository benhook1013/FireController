package reviews

// Frozen predecessor queue/pull readers are test-only wire oracles for genuine
// old schemas. Production accepts requests only after all startup migrations.
import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/benhook1013/FireController/internal/core"
	"net/http"
	"strings"
	"testing"
)

func metadataFixtureReaders(store *core.Store, fallback http.Handler) http.Handler {
	olderAttempts := http.NewServeMux()
	olderAttempts.HandleFunc("GET /api/v1/projects/{project_id}/reviews/pulls/{number}/attempts", metadataPre8Attempts(store))
	olderAttempts.Handle("/", fallback)
	olderTopology := http.NewServeMux()
	olderTopology.HandleFunc("GET /api/v1/projects/{project_id}/reviews/pulls/{number}", metadataPre17Pull(store))
	olderTopology.Handle("/", fallback)
	legacy := http.NewServeMux()
	legacy.HandleFunc("GET /api/v1/projects/{project_id}/reviews/queue", metadataPre7Queue(store))
	legacy.HandleFunc("GET /api/v1/projects/{project_id}/reviews/pulls/{number}", metadataPre7Pull(store))
	legacy.Handle("/", olderAttempts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var version int
		if store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version) == nil && version < 7 {
			legacy.ServeHTTP(w, r)
		} else if version < 8 {
			olderAttempts.ServeHTTP(w, r)
		} else if version == 15 || version == 16 {
			olderTopology.ServeHTTP(w, r)
		} else {
			fallback.ServeHTTP(w, r)
		}
	})
}
func removeMetadataForPre7Fixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeReasonForPre8Fixture(t, store)
	for _, statement := range []string{`DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN metadata_json`, HistoryReadViewSQLV6()["review_pulls"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal("genuine predecessor metadata fixture", err)
		}
	}
}
func metadataPre7Queue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "limit", "cursor")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("The query exceeds its bounded size."))
			return
		}
		limit, err := core.PageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		filter := "reviews.queue:v1"
		after, err := store.ParseCursor(scope, filter, query.Get("cursor"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		snapshotID, position, err := decodePosition(after)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		response := QueueResponse{ProjectID: scope.ProjectID, Items: make([]PullSummary, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, snapshotID)
			if err != nil {
				return err
			}
			if !found {
				if snapshotID != "" {
					return notFound("The review snapshot is unavailable.")
				}
				return nil
			}
			response.Configured = true
			setMetaQueue(&response, meta)
			rows, err := tx.QueryContext(ctx, `SELECT p.number,p.title,p.state,p.head_sha,p.base_ref,p.base_sha,p.ci_state,p.mergeability,p.complete,p.run_count,p.attempt_count,p.recent_runs_json,p.latest_attempts_json,p.position
				FROM review_pulls p WHERE p.project_id=? AND p.snapshot_id=? AND p.position>? AND NOT EXISTS (
					SELECT 1 FROM review_retired_pulls retired WHERE retired.project_id=p.project_id AND retired.snapshot_id=p.snapshot_id AND retired.number=p.number
				) ORDER BY p.position LIMIT ?`,
				scope.ProjectID, meta.SnapshotID, position, limit+1)
			if err != nil {
				return err
			}
			defer rows.Close()
			lastPosition := -1
			for rows.Next() {
				var item PullSummary
				var complete int
				var recentJSON, latestJSON string
				var rowPosition int
				if err := rows.Scan(&item.Number, &item.Title, &item.State, &item.HeadSHA, &item.BaseRef, &item.BaseSHA, &item.CIState, &item.Mergeability, &complete, &item.RunCount, &item.AttemptCount, &recentJSON, &latestJSON, &rowPosition); err != nil {
					return err
				}
				if len(response.Items) == limit {
					response.HasMore = true
					break
				}
				item.Complete = complete != 0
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
				lastPosition = rowPosition
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if response.HasMore && lastPosition >= 0 {
				response.Cursor = store.Cursor(scope, filter, encodePosition(meta.SnapshotID, lastPosition))
			}
			return nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

func metadataPre7Pull(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "snapshot")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("The query exceeds its bounded size."))
			return
		}
		number, err := parsePullNumber(r.PathValue("number"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		response := PullResponse{ProjectID: scope.ProjectID}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, query.Get("snapshot"))
			if err != nil {
				return err
			}
			if !found {
				return notFound("The review snapshot is unavailable.")
			}
			setMetaPull(&response, meta)
			var complete int
			var recentJSON, latestJSON string
			err = tx.QueryRowContext(ctx, `SELECT number,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=?`, scope.ProjectID, meta.SnapshotID, number).Scan(
				&response.Pull.Number, &response.Pull.Title, &response.Pull.State, &response.Pull.HeadSHA, &response.Pull.BaseRef, &response.Pull.BaseSHA, &response.Pull.CIState, &response.Pull.Mergeability, &complete, &response.Pull.RunCount, &response.Pull.AttemptCount, &recentJSON, &latestJSON)
			if errors.Is(err, sql.ErrNoRows) {
				return notFound("The pull request is unavailable in this snapshot.")
			}
			if err != nil {
				return err
			}
			response.Pull.Complete = complete != 0
			if err := strictStoredJSON(recentJSON, &response.Pull.RecentRuns); err != nil {
				return err
			}
			if err := fillRecentRunSources(ctx, tx, scope.ProjectID, meta.SnapshotID, number, response.Pull.RecentRuns); err != nil {
				return err
			}
			if err := strictStoredJSON(latestJSON, &response.Pull.LatestAttempts); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

// metadataPre17Pull is the pull-detail handler from 7cb4cfc0 (reviews v15).
// Keep its predecessor topology scan in test fixtures only: current service
// startup requires the v17 projection before registering the bounded reader.
func metadataPre17Pull(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "snapshot", "include_merge_status")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if selected, ok := query["include_merge_status"]; ok && (len(selected) != 1 || selected[0] != "true") {
			core.WriteError(w, validationError("Use include_merge_status=true for the browser merge projection."))
			return
		}
		if len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("The query exceeds its bounded size."))
			return
		}
		number, err := parsePullNumber(r.PathValue("number"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		response := PullResponse{ProjectID: scope.ProjectID}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, query.Get("snapshot"))
			if err != nil {
				return err
			}
			if !found {
				return notFound("The review snapshot is unavailable.")
			}
			setMetaPull(&response, meta)
			var complete int
			var recentJSON, latestJSON, metadataJSON string
			err = tx.QueryRowContext(ctx, `SELECT number,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=?`, scope.ProjectID, meta.SnapshotID, number).Scan(
				&response.Pull.Number, &response.Pull.Title, &response.Pull.State, &response.Pull.HeadSHA, &response.Pull.BaseRef, &response.Pull.BaseSHA, &response.Pull.CIState, &response.Pull.Mergeability, &complete, &response.Pull.RunCount, &response.Pull.AttemptCount, &recentJSON, &latestJSON, &metadataJSON)
			if errors.Is(err, sql.ErrNoRows) {
				return notFound("The pull request is unavailable in this snapshot.")
			}
			if err != nil {
				return err
			}
			m, err := ReadPullMetadata(metadataJSON, response.Pull.State)
			if err != nil {
				return err
			}
			response.Pull.Diff, response.Pull.IsDraft, response.Pull.MergedAt, response.Pull.mergeStateStatus = m.Diff, m.IsDraft, m.MergedAt, m.MergeStateStatus
			response.Pull.Complete = complete != 0
			// A pull aimed directly at its own authoritative delivery
			// branch cannot have a parent in this snapshot.
			if m.Branches == nil || m.Branches.DeliveryRef == "" || response.Pull.BaseRef != m.Branches.DeliveryRef {
				nodes, repository, err := readQueueNodes(ctx, tx, scope.ProjectID, meta.SnapshotID)
				if err != nil {
					// The selected pull was validated above. A damaged sibling can
					// hide a competing parent, so omit topology rather than infer it.
					// Unrelated SQL and selected-record failures still fail closed.
					var damage *SourceMetadataError
					if !errors.As(err, &damage) || damage.ProjectID != scope.ProjectID || damage.PullNumber == number {
						return err
					}
				} else {
					parents := displayParents(nodes, repository)
					response.Pull.ParentPullNumber = parents[number]
					if query.Get("include_merge_status") == "true" {
						response.Pull.ParentBaseMoved = parentBaseMovedFromParents(nodes, repository, parents)[number]
					}
				}
			}

			if err := fillChannelRunCounts(ctx, tx, scope.ProjectID, meta, &response.Pull); err != nil {
				return err
			}
			if err := strictStoredJSON(recentJSON, &response.Pull.RecentRuns); err != nil {
				return err
			}
			if err := fillRecentRunSources(ctx, tx, scope.ProjectID, meta.SnapshotID, number, response.Pull.RecentRuns); err != nil {
				return err
			}
			if err := strictStoredJSON(latestJSON, &response.Pull.LatestAttempts); err != nil {
				return err
			}
			if displayTiming(r) {
				return attachRunDisplay(displayTimingContext(ctx, r), tx, scope.ProjectID, meta.SnapshotID, response.Pull.RecentRuns)
			}
			return nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if query.Get("include_merge_status") == "true" {
			response.Pull.MergeStatus = mergeStatus(response.Pull)
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

func metadataPre8Attempts(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "snapshot", "limit", "cursor")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("The query exceeds its bounded size."))
			return
		}
		limit, err := core.PageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		number, err := parsePullNumber(r.PathValue("number"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		filter := fmt.Sprintf("reviews.attempts:%d:v1", number)
		after, err := store.ParseCursor(scope, filter, query.Get("cursor"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		cursorSnapshot, cursorPosition, err := decodePosition(after)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		requested := query.Get("snapshot")
		if requested != "" && cursorSnapshot != "" && requested != cursorSnapshot {
			core.WriteError(w, validationError("The snapshot must match the attempts cursor."))
			return
		}
		if requested == "" {
			requested = cursorSnapshot
		}
		response := AttemptsResponse{ProjectID: scope.ProjectID, Items: make([]AttemptHistoryItem, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, requested)
			if err != nil {
				return err
			}
			if !found {
				return notFound("The review snapshot is unavailable.")
			}
			response.Revision, response.SnapshotID, response.Source = meta.Revision, meta.SnapshotID, meta.Source
			response.ObservedAt, response.RecordedAt = meta.ObservedAt, meta.RecordedAt
			if _, err := pullExists(ctx, tx, scope.ProjectID, meta.SnapshotID, number); err != nil {
				return err
			}
			querySQL := `SELECT source,source_attempt_id,channel,head_sha,state,started_at,finished_at,duration_seconds,source_run_id,trigger_id,provider_review_id,position FROM review_attempts WHERE project_id=? AND snapshot_id=? AND pull_number=?`
			args := []any{scope.ProjectID, meta.SnapshotID, number}
			if cursorSnapshot != "" {
				querySQL += ` AND position<?`
				args = append(args, cursorPosition)
			}
			querySQL += ` ORDER BY position DESC LIMIT ?`
			args = append(args, limit+1)
			rows, err := tx.QueryContext(ctx, querySQL, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			lastPosition := -1
			for rows.Next() {
				var item AttemptHistoryItem
				var position int
				if err := rows.Scan(&item.Source, &item.SourceAttemptID, &item.Channel, &item.HeadSHA, &item.State, &item.StartedAt, &item.FinishedAt, &item.DurationSeconds, &item.SourceRunID, &item.TriggerID, &item.ProviderReviewID, &position); err != nil {
					return err
				}
				if len(response.Items) == limit {
					response.HasMore = true
					break
				}
				response.Items = append(response.Items, item)
				lastPosition = position
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if response.HasMore && lastPosition >= 0 {
				response.Cursor = store.Cursor(scope, filter, encodePosition(meta.SnapshotID, lastPosition))
			}
			return nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, response)
	}
}

func removeExternalHostedForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeDeliverySelectionForLegacyFixture(t, store)
	_, err := store.DB().Exec(`DROP INDEX IF EXISTS review_run_versions_external_source; DROP TABLE IF EXISTS review_hosted_discovery_state;
      DROP TABLE IF EXISTS review_activity_current; DROP TABLE IF EXISTS review_activity_undated;
      DROP TABLE IF EXISTS review_run_order_bases; DROP TABLE IF EXISTS review_run_order_transitions; DROP TABLE IF EXISTS review_worker_run_front; DROP TABLE IF EXISTS review_worker_run_totals; DROP TABLE IF EXISTS review_delivery_child_candidates; DROP TABLE IF EXISTS review_hosted_request_times; DROP TABLE IF EXISTS review_pr_followers;
      DELETE FROM metadata WHERE key IN ('schema:review_activity_index','schema:review_run_order_basis','schema:review_hosted_request_times','schema:review_notifications','schema:review_retention_indexes')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range SnapshotReferenceIndexSchemaSQL() {
		fields := strings.Fields(ddl)
		if len(fields) < 3 || fields[0] != "CREATE" || fields[1] != "INDEX" {
			t.Fatal("unexpected retention index", ddl)
		}
		if _, err := store.DB().Exec("DROP INDEX IF EXISTS " + fields[2]); err != nil {
			t.Fatal(err)
		}
	}
}

func removeReasonForPre8Fixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeExternalHostedForLegacyFixture(t, store)
	for _, name := range channelRunCountNames {
		if _, err := store.DB().Exec(`ALTER TABLE review_current_totals DROP COLUMN ` + name); err != nil {
			t.Fatal("genuine predecessor count fixture", err)
		}
	}
	for _, statement := range []string{`DROP VIEW review_attempts`, `ALTER TABLE review_attempt_versions DROP COLUMN reason`, HistoryReadViewSQLV7()["review_attempts"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal("genuine predecessor reason fixture", err)
		}
	}
}
