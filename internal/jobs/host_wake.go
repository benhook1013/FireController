package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const hostWakeEligible = ` FROM worker_host_wake_claims h
 JOIN worker_wake_locations l ON l.project_id=h.project_id AND l.worker_id=h.worker_id
 WHERE h.project_id=? AND l.kind IN ('codex','claude') AND lower(l.host)=? AND l.actor_worker_id=h.worker_id
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=h.project_id AND r.worker_id=h.worker_id)
 AND NOT EXISTS(SELECT 1 FROM worker_pause_state p WHERE p.project_id=h.project_id AND p.worker_id=h.worker_id AND p.paused<>0)`

type hostWakeClaim struct {
	WorkerID        string `json:"worker_id"`
	Kind            string `json:"kind"`
	Target          string `json:"target"`
	ClaimGeneration int64  `json:"claim_generation"`
}

type hostWakeAttentionItem struct {
	hostWakeClaim
	Sequence  int64  `json:"sequence"`
	EventType string `json:"event_type"`
}

type hostWakeAttentionPage struct {
	Items      []hostWakeAttentionItem `json:"items"`
	NextCursor string                  `json:"next_cursor"`
	HasMore    bool                    `json:"has_more"`
}

func getHostWakeAttention(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.WakeManagerScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		q, err := core.QueryKeys(r, "invalid_query", "host", "cursor", "limit")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		host := strings.ToLower(q.Get("host"))
		limit := 50
		if q.Has("limit") {
			limit, err = strconv.Atoi(q.Get("limit"))
		}
		if err != nil || limit < 1 || limit > 100 || !wakeToken(host, 253) {
			core.WriteError(w, core.Fail("validation_failed", "Supply a valid host and a limit from 1 to 100.", 400))
			return
		}
		value, err := store.ParseCursor(scope, HostWakeFeed(host), q.Get("cursor"))
		if err != nil {
			core.WriteError(w, core.Fail("wake_cursor_unavailable", "The wake cursor is unavailable; start at the current head.", 400))
			return
		}
		var after int64
		if value != "" {
			after, err = strconv.ParseInt(value, 10, 64)
			if err != nil || after < 0 {
				core.WriteError(w, core.Fail("wake_cursor_unavailable", "The wake cursor is unavailable; start at the current head.", 400))
				return
			}
		}
		page, err := readHostWakeAttention(r.Context(), store, scope, host, after, value != "", limit)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, page)
	}
}

func getHostWakeClaim(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.WakeManagerScope(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		q, err := core.QueryKeys(r, "invalid_query", "host", "generation")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		host, worker := strings.ToLower(q.Get("host")), r.PathValue("worker_id")
		generation, err := strconv.ParseInt(q.Get("generation"), 10, 64)
		if err != nil || generation < 1 || !validPrimaryID(worker) || !wakeToken(host, 253) {
			core.WriteError(w, core.Fail("validation_failed", "Supply a valid host, worker and claim generation.", 400))
			return
		}
		var claim hostWakeClaim
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			err := tx.QueryRowContext(ctx, `SELECT h.worker_id,h.generation,l.kind,l.target`+hostWakeEligible+` AND h.worker_id=? AND h.generation=?`, scope.ProjectID, host, worker, generation).Scan(&claim.WorkerID, &claim.ClaimGeneration, &claim.Kind, &claim.Target)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !wakeToken(claim.Target, 200) {
				return core.Fail("wake_claim_unavailable", "The current host wake claim is unavailable.", 404)
			}
			return err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, claim)
	}
}

// HostWakeFeed is the signed cursor namespace of one host's attention feed.
func HostWakeFeed(host string) string { return "wake:codex-host:" + strings.ToLower(host) }

// readHostWakeAttention reads enrolled chat attention after a position. A
// new registration (resume false) starts at the current head with no items.
func readHostWakeAttention(ctx context.Context, store *core.Store, scope core.Scope, host string, after int64, resume bool, limit int) (hostWakeAttentionPage, error) {
	filter := HostWakeFeed(host)
	page := hostWakeAttentionPage{Items: make([]hostWakeAttentionItem, 0)}
	err := store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?`, scope.ProjectID).Scan(&head); err != nil {
			return err
		}
		// Retention may prune a previously acknowledged event; never roll
		// its cursor backwards. A new registration starts at today's head.
		head = max(head, after)
		if resume {
			rows, err := tx.QueryContext(ctx, `WITH eligible AS (SELECT h.worker_id,h.generation,l.kind,l.target`+hostWakeEligible+`)
 SELECT e.sequence,e.event_type,c.worker_id,c.generation,c.kind,c.target FROM events e
 JOIN eligible c ON c.worker_id=json_extract(e.payload_json,'$.recipient_worker_id')
 WHERE e.project_id=? AND e.sequence>? AND e.sequence<=? AND e.sequence>c.generation
 AND e.created_at>=? AND e.event_type IN ('message.sent','job.ready')
 ORDER BY e.sequence LIMIT ?`, scope.ProjectID, host, scope.ProjectID, after, head, time.Now().UTC().Add(-7*24*time.Hour).Format(time.RFC3339Nano), limit+1)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item hostWakeAttentionItem
				if err := rows.Scan(&item.Sequence, &item.EventType, &item.WorkerID, &item.ClaimGeneration, &item.Kind, &item.Target); err != nil {
					return err
				}
				if !validPrimaryID(item.WorkerID) || !wakeToken(item.Target, 200) || item.ClaimGeneration <= 0 {
					return core.Fail("storage_unavailable", "Stored host wake claim is unavailable.", 500)
				}
				if len(page.Items) == limit {
					page.HasMore = true
					head = page.Items[len(page.Items)-1].Sequence
					break
				}
				page.Items = append(page.Items, item)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		page.NextCursor = store.Cursor(scope, filter, strconv.FormatInt(head, 10))
		return nil
	})
	return page, err
}

// streamHostWakeAttention streams one host's enrolled Codex attention through
// the shared event stream loop: commit hints for project messages and ready
// jobs trigger a durable read, with no polling. cursor comes from a snapshot
// read (GET wake/attention without a cursor). deliver receives the encoded
// page and its next cursor.
func streamHostWakeAttention(ctx context.Context, store *core.Store, scope core.Scope, host, cursor string, limit int, deliver func(cursor string, data []byte) error, heartbeat func() error) error {
	host = strings.ToLower(host)
	if !wakeToken(host, 253) || limit < 1 || limit > 100 {
		return core.Fail("validation_failed", "Supply a valid host and a limit from 1 to 100.", 400)
	}
	value, err := store.ParseCursor(scope, HostWakeFeed(host), cursor)
	if err != nil || value == "" {
		return core.Fail("wake_cursor_unavailable", "The wake cursor is unavailable; start at the current head.", 400)
	}
	return store.StreamHostWakeAttention(ctx, scope, cursor, HostWakeFeed(host), func(after int64) (core.StreamFeedPage, error) {
		page, err := readHostWakeAttention(ctx, store, scope, host, after, true, limit)
		if err != nil {
			return core.StreamFeedPage{}, err
		}
		return core.StreamFeedPage{Cursor: page.NextCursor, HasMore: page.HasMore, Count: len(page.Items), Deliver: func() error {
			data, err := json.Marshal(page)
			if err != nil {
				return core.Fail("stream_failed", "The event batch could not be encoded.", 500)
			}
			return deliver(page.NextCursor, data)
		}}, nil
	}, heartbeat)
}
