package reviews

import (
	"container/list"
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const (
	queueWindowCacheBytes   = 16 << 20
	queueWindowCacheEntries = 64
)

// A cache belongs to a single registered queue handler, never to a global
// store or a cursor. Cursors retain their old signed format and stay useful
// after restart or eviction; no cache key supplies authority to read history.
type queueWindowCache struct {
	mu         sync.Mutex
	items      map[queueWindowPlanKey]*list.Element
	lru        list.List
	used       int
	maxBytes   int
	maxEntries int
}

type queueWindowPlanKey struct {
	project, snapshot, source, view, cutoff, mode, epoch string
	revision, repository, sorting, priority              int64
	policy                                               [32]byte
	topology, moved, retainedMergeOrder                  bool
}
type queueWindowPlanRow struct {
	physical int
	parent   int64
	moved    bool
}
type queueWindowMove struct {
	number, parent int64
}
type queueWindowPlan struct {
	ordered []queueWindowPlanRow
	moves   []queueWindowMove // ordinary view; sorted by pull number
	newest  [2]queueMergedTime
	head    int
}
type queueWindowCacheEntry struct {
	key   queueWindowPlanKey
	plan  *queueWindowPlan
	bytes int
}

func newQueueWindowCache() *queueWindowCache {
	return &queueWindowCache{
		items:      make(map[queueWindowPlanKey]*list.Element),
		maxBytes:   queueWindowCacheBytes,
		maxEntries: queueWindowCacheEntries,
	}
}

func (c *queueWindowCache) get(key queueWindowPlanKey) *queueWindowPlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.items[key]
	if e == nil {
		return nil
	}
	c.lru.MoveToFront(e)
	return e.Value.(queueWindowCacheEntry).plan
}

func (c *queueWindowCache) put(key queueWindowPlanKey, plan *queueWindowPlan) {
	// Fixed overhead includes key/header/allocator costs. Count retained
	// capacities (not lengths) so slice growth cannot escape the budget.
	bytes := 512 + len(key.project) + len(key.snapshot) + len(key.source) + len(key.view) + len(key.cutoff) + len(key.mode) + len(key.epoch) +
		cap(plan.ordered)*32 + cap(plan.moves)*16
	if bytes > c.maxBytes || c.maxEntries <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.items[key]; existing != nil {
		c.lru.MoveToFront(existing)
		return
	}
	for c.used+bytes > c.maxBytes || len(c.items) >= c.maxEntries {
		last := c.lru.Back()
		evicted := last.Value.(queueWindowCacheEntry)
		delete(c.items, evicted.key)
		c.used -= evicted.bytes
		c.lru.Remove(last)
	}
	c.items[key] = c.lru.PushFront(queueWindowCacheEntry{key, plan, bytes})
	c.used += bytes
}

func buildQueueWindowPlan(ctx context.Context, tx *sql.Tx, key queueWindowPlanKey, configured []int64, priority QueuePriority) (*queueWindowPlan, error) {
	plan := &queueWindowPlan{head: -1}
	if !key.topology && key.view != "merged" {
		newest, head, err := inspectQueueWindow(ctx, tx, key.project, key.snapshot)
		if err != nil {
			return nil, err
		}
		plan.newest = newest
		if head != nil {
			plan.head = *head
		}
		if !key.moved {
			return plan, nil
		}
	}
	nodes, repository, err := readQueueNodes(ctx, tx, key.project, key.snapshot)
	if err != nil {
		return nil, err
	}
	if !key.topology && key.view != "merged" {
		parents := displayParents(nodes, repository)
		moved := parentBaseMovedFromParents(nodes, repository, parents)
		plan.moves = make([]queueWindowMove, 0, len(moved))
		for number := range moved {
			plan.moves = append(plan.moves, queueWindowMove{number, parents[number]})
		}
		slices.SortFunc(plan.moves, func(a, b queueWindowMove) int {
			if a.number < b.number {
				return -1
			}
			if a.number > b.number {
				return 1
			}
			return 0
		})
		return plan, nil
	}
	var ordered []queueNode
	var parents map[int64]int64
	var moved map[int64]bool
	if key.view == "merged" {
		ordered = mergedQueueNodes(nodes)
	} else {
		cutoff, _ := time.Parse(time.RFC3339Nano, key.cutoff)
		nodes = savedQueueNodes(nodes, configured)
		markPriorityNodes(nodes, priority)
		ordered, parents = orderedRecentNodesWithTie(nodes, repository, cutoff, key.mode, key.retainedMergeOrder)
		if key.moved {
			moved = parentBaseMovedFromParents(nodes, repository, parents)
		}
	}
	plan.ordered = make([]queueWindowPlanRow, len(ordered))
	headSeen := false
	for i, n := range ordered {
		if !headSeen && n.state != "merged" && n.state != "closed" {
			headSeen = true
			if n.state == "open" {
				plan.head = i
			}
		}
		plan.ordered[i] = queueWindowPlanRow{n.position, parents[n.number], moved[n.number]}
	}
	return plan, nil
}

// QueueWindowCacheDomain invalidates plans only on writes that can change
// already-recorded queue facts. Ordinary publications append at the next
// workspace revision and leave existing pinned plans warm.
const QueueWindowCacheDomain = "review_queue_window_cache"

const queueWindowEpochKey = "review:queue_window_epoch"

// The epoch is advisory, never imported into a cursor. It exists in the
// same SQLite transaction as retained facts, so readers pin both together
// and never reuse a plan after an implicated write.
func QueueWindowCacheSchemaSQL() []string {
	const invalidate = ` BEGIN INSERT INTO metadata(key,value) VALUES('review:queue_window_epoch',lower(hex(randomblob(16))))
 ON CONFLICT(key) DO UPDATE SET value=excluded.value; END;`
	var ddl []string
	for _, table := range []string{"review_pull_versions", "review_retired_versions"} {
		// Compact counters, findings and titles are read afresh for each
		// selected page; they do not change the cached eligibility or order.
		fields := "project_id,number,version_revision"
		if table == "review_pull_versions" {
			fields += ",state,head_sha,base_ref,base_sha,metadata_json,delivery_selected"
		}
		ddl = append(ddl,
			"CREATE TRIGGER "+table+"_window_update AFTER UPDATE OF "+fields+" ON "+table+invalidate,
			"CREATE TRIGGER "+table+"_window_delete AFTER DELETE ON "+table+invalidate)
	}
	for _, table := range []string{"review_pull_memberships", "review_retired_memberships"} {
		ddl = append(ddl,
			"CREATE TRIGGER "+table+"_window_update AFTER UPDATE ON "+table+
				` WHEN NEW.start_revision IS NOT OLD.start_revision OR NEW.version_revision IS NOT OLD.version_revision
 OR NEW.number IS NOT OLD.number OR NEW.project_id IS NOT OLD.project_id OR NEW.position IS NOT OLD.position
 OR OLD.end_revision IS NOT NULL OR NEW.end_revision IS NOT (
 SELECT revision+1 FROM review_workspace WHERE project_id=NEW.project_id)`+invalidate,
			"CREATE TRIGGER "+table+"_window_delete AFTER DELETE ON "+table+invalidate,
			"CREATE TRIGGER "+table+"_window_insert AFTER INSERT ON "+table+
				` WHEN NEW.start_revision <= (SELECT revision FROM review_workspace WHERE project_id=NEW.project_id)`+invalidate)
	}
	return ddl
}

func queueWindowCacheEpoch(ctx context.Context, q HistoryQuery) (string, bool, error) {
	var version, epoch sql.NullString
	err := q.QueryRowContext(ctx, `SELECT (SELECT substr(value,1,2) FROM metadata WHERE key=?), (SELECT substr(value,1,33) FROM metadata WHERE key=?)`, "schema:"+QueueWindowCacheDomain, queueWindowEpochKey).Scan(&version, &epoch)
	if err != nil {
		return "", false, err
	}
	if !version.Valid {
		if epoch.Valid {
			return "", false, historyInconsistent()
		}
		return "", false, nil
	}
	if version.String != "1" || epoch.Valid && !canonicalQueueWindowEpoch(epoch.String) {
		return "", false, historyInconsistent()
	}
	return epoch.String, true, nil
}

func canonicalQueueWindowEpoch(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func ValidateQueueWindowCacheEpoch(ctx context.Context, q HistoryQuery) error {
	_, _, err := queueWindowCacheEpoch(ctx, q)
	return err
}

func ensureQueueWindowCacheSchema(ctx context.Context, store *core.Store) error {
	definitions := QueueWindowCacheSchemaSQL()
	return store.EnsureSchemaWithCompatibility(ctx, QueueWindowCacheDomain, [][]string{definitions},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			if err := ValidateQueueWindowCacheEpoch(ctx, conn); err != nil {
				return err
			}
			if version == 0 {
				return nil
			}
			for _, definition := range definitions {
				name := strings.Fields(definition)[2]
				var sqlText string
				if err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='trigger' AND name=?`, name).Scan(&sqlText); err != nil {
					return err
				}
				if sqlText != strings.TrimSuffix(definition, ";") {
					return historyInconsistent()
				}
			}
			return nil
		}, nil)
}
