package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func validateQueueMembershipSchema(ctx context.Context, db sqlReader, versions map[string]int) (bool, error) {
	var marker string
	err := db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='review_queue_membership:active'").Scan(&marker)
	if err != nil && !errors.Is(err, sql.ErrNoRows) || err == nil && marker != "1" {
		return false, invalid()
	}
	active := err == nil
	if err = validateLegacyQueuePositions(ctx, db, active); err != nil {
		return false, classifySnapshotCheck(ctx)
	}
	if versions["review_queue_membership"] == 0 {
		if active {
			return false, invalid()
		}
		return false, nil
	}
	if versions["reviews"] < 14 || active != (versions["review_queue_membership"] == 2) {
		return false, invalid()
	}
	err = validateDomainPhysicalSchema(ctx, db, reviews.QueueMembershipSchemaSQL(), "review_queue_versions", "review_queue_snapshots")
	return active, err
}

func validateLegacyQueuePositions(ctx context.Context, db sqlReader, active bool) error {
	const prefix = "review_queue_membership:legacy_positions:"
	if !active {
		return checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key GLOB '`+prefix+`*')`)
	}
	return checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(
 SELECT 1 FROM metadata m LEFT JOIN review_workspace w ON m.key='`+prefix+`'||w.project_id
 WHERE m.key GLOB '`+prefix+`*' AND (
 w.project_id IS NULL OR CAST(m.value AS INTEGER)<1 OR CAST(m.value AS INTEGER)>w.revision
 OR CAST(CAST(m.value AS INTEGER) AS TEXT)<>m.value))`)
}

func validateQueueMembershipContent(ctx context.Context, db sqlReader, hasExecution bool) error {
	active, err := reviews.QueueMembershipActive(ctx, db)
	if err != nil {
		return err
	}
	if !active {
		// Installing the schema and switching storage are separate operations.
		// A snapshot captured between them still owns the entire legacy queue.
		return checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(SELECT 1 FROM review_queue_versions UNION ALL SELECT 1 FROM review_queue_snapshots)`)
	}
	if err = validateQueueVersionBodies(ctx, db); err != nil {
		return err
	}
	if err = checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(
 SELECT 1 FROM review_snapshots s WHERE NOT EXISTS (
 SELECT 1 FROM review_queue_snapshots q WHERE q.project_id=s.project_id AND q.snapshot_id=s.snapshot_id))`); err != nil {
		return err
	}
	if hasExecution {
		if err = checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(
 SELECT 1 FROM review_execution_config c WHERE CASE WHEN typeof(c.body_json)='text' AND json_valid(c.body_json) THEN
 json_type(c.body_json) IS NOT 'object' OR json_type(c.body_json,'$.queue') IS NOT 'text'
 OR (SELECT count(*) FROM json_each(c.body_json) WHERE key='queue')<>1
 OR NOT EXISTS(SELECT 1 FROM review_queue_versions q WHERE q.project_id=c.project_id AND q.id=json_extract(c.body_json,'$.queue'))
 ELSE 1 END)`); err != nil {
			return err
		}
		if err = checkQueueMembershipInvariant(ctx, db, `SELECT EXISTS(
 SELECT 1 FROM review_workspace w
 JOIN review_execution_config c ON c.project_id=w.project_id
  AND c.revision=(SELECT max(latest.revision) FROM review_execution_config latest WHERE latest.project_id=w.project_id)
 JOIN review_queue_snapshots q ON q.project_id=w.project_id AND q.snapshot_id=w.snapshot_id
 WHERE q.queue_version<>json_extract(c.body_json,'$.queue'))`); err != nil {
			return err
		}
	}
	return checkQueueMembershipInvariant(ctx, db, invalidHistoricalQueueMember)
}

func checkQueueMembershipInvariant(ctx context.Context, db sqlReader, query string) error {
	var invalidRow bool
	if err := db.QueryRowContext(ctx, query).Scan(&invalidRow); err != nil {
		return err
	}
	if invalidRow {
		return invalid()
	}
	return nil
}

func validateQueueVersionBodies(ctx context.Context, db sqlReader) error {
	rows, err := db.QueryContext(ctx, `SELECT id,queue_json FROM review_queue_versions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, body string
		if err = rows.Scan(&id, &body); err != nil {
			return err
		}
		if !digest.MatchString(id) {
			return invalid()
		}
		hash := sha256.Sum256([]byte(body))
		if id != hex.EncodeToString(hash[:]) {
			return invalid()
		}
		var order []int64
		if json.Unmarshal([]byte(body), &order) != nil || order == nil {
			return invalid()
		}
		seen := make(map[int64]struct{}, len(order))
		for _, number := range order {
			if _, exists := seen[number]; exists || number < 1 || number > 2147483647 {
				return invalid()
			}
			seen[number] = struct{}{}
		}
		canonical, err := json.Marshal(order)
		if err != nil || string(canonical) != body {
			return invalid()
		}
	}
	return rows.Err()
}

// Many snapshots can share a queue. Check the first and last references once
// per order, then look for interior gaps in each selected PR's retained facts.
// Only an actual gap can trigger a search of the snapshots linked to the order.
// Older source anchors can remain below the visibility floor after their fact
// intervals are pruned. Their links and immutable orders still get validated.
const invalidHistoricalQueueMember = `WITH bounds AS MATERIALIZED (
 SELECT q.project_id,q.queue_version,min(s.revision) AS first_revision,max(s.revision) AS last_revision
 FROM review_queue_snapshots q JOIN review_snapshots s ON s.project_id=q.project_id AND s.snapshot_id=q.snapshot_id
 LEFT JOIN metadata floor ON floor.key='` + core.ReviewHistoryFloorPrefix + `'||q.project_id
 WHERE s.revision>=COALESCE(CAST(floor.value AS INTEGER),0)
 GROUP BY q.project_id,q.queue_version
 )
 SELECT EXISTS (
 SELECT 1 FROM bounds b
 CROSS JOIN review_queue_versions v ON v.project_id=b.project_id AND v.id=b.queue_version
 CROSS JOIN json_each(v.queue_json) AS n
 WHERE (
   SELECT m.end_revision IS NULL OR m.end_revision>b.first_revision FROM review_pull_memberships m
   WHERE m.project_id=b.project_id AND m.number=n.value AND m.start_revision<=b.first_revision
   ORDER BY m.start_revision DESC LIMIT 1
 ) IS NOT TRUE OR (
   SELECT m.end_revision IS NULL OR m.end_revision>b.last_revision FROM review_pull_memberships m
   WHERE m.project_id=b.project_id AND m.number=n.value AND m.start_revision<=b.last_revision
   ORDER BY m.start_revision DESC LIMIT 1
 ) IS NOT TRUE OR EXISTS (
   SELECT 1 FROM review_pull_memberships m
   WHERE m.project_id=b.project_id AND m.number=n.value
     AND m.start_revision>=(
       SELECT max(origin.start_revision) FROM review_pull_memberships origin
       WHERE origin.project_id=b.project_id AND origin.number=n.value AND origin.start_revision<=b.first_revision
     )
     AND m.start_revision<b.last_revision AND m.end_revision>b.first_revision AND m.end_revision<=b.last_revision
     AND NOT EXISTS (
       SELECT 1 FROM review_pull_memberships successor
       WHERE successor.project_id=m.project_id AND successor.number=m.number AND successor.start_revision=m.end_revision
     )
     AND EXISTS (
       SELECT 1 FROM review_queue_snapshots q JOIN review_snapshots s ON s.project_id=q.project_id AND s.snapshot_id=q.snapshot_id
       WHERE q.project_id=b.project_id AND q.queue_version=b.queue_version AND s.revision>=m.end_revision
         AND s.revision<(
           SELECT min(successor.start_revision) FROM review_pull_memberships successor
           WHERE successor.project_id=m.project_id AND successor.number=m.number AND successor.start_revision>m.end_revision
         )
     )
 ) OR EXISTS (
   SELECT 1 FROM review_retired_memberships r
   WHERE r.project_id=b.project_id AND r.number=n.value
     AND r.start_revision<=b.last_revision AND (r.end_revision IS NULL OR r.end_revision>b.first_revision)
     AND EXISTS (
       SELECT 1 FROM review_queue_snapshots q JOIN review_snapshots s ON s.project_id=q.project_id AND s.snapshot_id=q.snapshot_id
       WHERE q.project_id=b.project_id AND q.queue_version=b.queue_version
         AND s.revision>=b.first_revision AND s.revision>=r.start_revision
         AND (r.end_revision IS NULL OR s.revision<r.end_revision)
     )
 )
 )`
