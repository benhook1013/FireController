package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// MigrateQueueMembership moves both legacy authorities into one store. Old
// snapshot cursors keep their old views. Reconciliation gets a fresh snapshot.
func MigrateQueueMembership(ctx context.Context, store *core.Store) error {
	return store.EnsureSchemaWithBackfill(ctx, "review_queue_membership", [][]string{QueueMembershipSchemaSQL(), {}}, func(ctx context.Context, conn *sql.Conn) error {
		projects, err := membershipProjects(ctx, conn)
		if err != nil {
			return err
		}
		for _, project := range projects {
			if err = migrateQueueSnapshots(ctx, conn, project); err != nil {
				return err
			}
			if err = migrateExecutionQueue(ctx, conn, project); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			"DROP VIEW review_pulls",
			"ALTER TABLE review_pull_versions DROP COLUMN delivery_selected",
			CanonicalQueuePullViewSQL(),
			CanonicalQueueMembersViewSQL(),
		} {
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES(?, '1')", queueMembershipActiveKey)
		return err
	})
}

func membershipProjects(ctx context.Context, q HistoryQuery) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT id FROM projects ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		projects = append(projects, id)
	}
	return projects, rows.Err()
}

type queueMembershipChange struct {
	revision, number, position int64
	retirement, end            bool
}

func legacyQueueChanges(ctx context.Context, q HistoryQuery, project string) ([]queueMembershipChange, error) {
	rows, err := q.QueryContext(ctx, `SELECT m.start_revision,m.end_revision,m.number,m.position,0
 FROM review_pull_memberships m JOIN review_pull_versions v
 ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 WHERE m.project_id=? AND v.delivery_selected=1
 UNION ALL SELECT start_revision,end_revision,number,position,1
 FROM review_retired_memberships WHERE project_id=?`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changes []queueMembershipChange
	for rows.Next() {
		var change queueMembershipChange
		var end sql.NullInt64
		if err = rows.Scan(&change.revision, &end, &change.number, &change.position, &change.retirement); err != nil {
			return nil, err
		}
		changes = append(changes, change)
		if end.Valid {
			change.revision, change.end = end.Int64, true
			changes = append(changes, change)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.revision == b.revision {
			return a.end && !b.end
		}
		return a.revision < b.revision
	})
	return changes, nil
}

func migrateQueueSnapshots(ctx context.Context, conn *sql.Conn, project string) error {
	changes, err := legacyQueueChanges(ctx, conn, project)
	if err != nil {
		return err
	}
	rows, err := conn.QueryContext(ctx, "SELECT snapshot_id,revision FROM review_snapshots WHERE project_id=? ORDER BY revision", project)
	if err != nil {
		return err
	}
	type snapshot struct {
		id       string
		revision int64
	}
	var snapshots []snapshot
	for rows.Next() {
		var s snapshot
		if err = rows.Scan(&s.id, &s.revision); err != nil {
			rows.Close()
			return err
		}
		snapshots = append(snapshots, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(snapshots) == 0 {
		return err
	}
	if _, err = conn.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)`, queueLegacyPositionsPrefix+project, snapshots[len(snapshots)-1].revision); err != nil {
		return err
	}

	link, err := conn.PrepareContext(ctx, `INSERT INTO review_queue_snapshots(project_id,snapshot_id,queue_version) VALUES(?,?,?)`)
	if err != nil {
		return err
	}
	defer link.Close()
	positions, retired := map[int64]int64{}, map[int64]int64{}
	var version string
	for _, s := range snapshots {
		changed := version == ""
		for len(changes) > 0 && changes[0].revision <= s.revision {
			change := changes[0]
			changes = changes[1:]
			state := positions
			if change.retirement {
				state = retired
			}
			if change.end {
				delete(state, change.number)
			} else {
				state[change.number] = change.position
			}
			changed = true
		}
		if changed {
			numbers := make([]int64, 0, len(positions))
			for n := range positions {
				if _, removed := retired[n]; !removed {
					numbers = append(numbers, n)
				}
			}
			sort.Slice(numbers, func(i, j int) bool { return positions[numbers[i]] < positions[numbers[j]] })
			version, err = RetainQueueMembership(ctx, conn, project, numbers)
			if err != nil {
				return err
			}
		}
		if _, err = link.ExecContext(ctx, project, s.id, version); err != nil {
			return err
		}
	}
	return nil
}

func migrateExecutionQueue(ctx context.Context, conn *sql.Conn, project string) error {
	rows, err := conn.QueryContext(ctx, "SELECT revision,body_json FROM review_execution_config WHERE project_id=? ORDER BY revision", project)
	if err != nil {
		return err
	}
	type config struct {
		revision int64
		body     string
		numbers  []int64
	}
	var configs []config
	for rows.Next() {
		var c config
		if err = rows.Scan(&c.revision, &c.body); err != nil {
			rows.Close()
			return err
		}
		var body struct{ Queue []int64 }
		if json.Unmarshal([]byte(c.body), &body) != nil || body.Queue == nil {
			rows.Close()
			return historyInconsistent()
		}
		c.numbers = body.Queue
		configs = append(configs, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(configs) == 0 {
		return err
	}
	var version string
	for _, c := range configs {
		version, err = RetainQueueMembership(ctx, conn, project, c.numbers)
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, `UPDATE review_execution_config SET body_json=json_set(body_json,'$.queue',?) WHERE project_id=? AND revision=?`, version, project, c.revision); err != nil {
			return err
		}
	}

	latest := configs[len(configs)-1]
	var snapshot, observed string
	var revision, repository int64
	err = conn.QueryRowContext(ctx, `SELECT COALESCE(w.snapshot_id,''),COALESCE(w.revision,0),p.github_repository_id,COALESCE(s.observed_at,'')
 FROM projects p LEFT JOIN review_workspace w ON w.project_id=p.id
 LEFT JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE p.id=?`, project).
		Scan(&snapshot, &revision, &repository, &observed)
	if err != nil || revision == math.MaxInt64 {
		if err != nil {
			return err
		}
		return historyInconsistent()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	reconciled := latest.numbers
	if revision == 0 {
		observed = now
	} else {
		reconciled, err = reconcileQueueOrder(ctx, conn, project, snapshot, latest.numbers)
		if err != nil {
			return err
		}
	}
	if !slices.Equal(reconciled, latest.numbers) {
		if latest.revision == math.MaxInt64 {
			return historyInconsistent()
		}
		version, err = RetainQueueMembership(ctx, conn, project, reconciled)
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, `INSERT INTO review_execution_config(project_id,revision,body_json)
 VALUES(?,?,json_set(?,'$.expected_revision',?,'$.queue',?))`, project, latest.revision+1, latest.body, latest.revision, version); err != nil {
			return err
		}
		payload := mustJSON(map[string]int64{"revision": latest.revision + 1})
		if _, err = conn.ExecContext(ctx, `INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
 VALUES(?,'reviews.configured',?,?,'service-queue-membership',?,?)`, project, project, latest.revision+1, payload, now); err != nil {
			return err
		}
	}
	id := core.NewID("review_snapshot")
	if _, err = conn.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256)
 VALUES(?,?,?,?,'queue-membership-migration',?,?,?)`, project, id, revision+1, repository, observed, now, version); err != nil {
		return err
	}
	if err = LinkQueueSnapshot(ctx, conn, project, id, version); err != nil {
		return err
	}
	if err = migrateMissingQueuePulls(ctx, conn, project, revision+1, reconciled); err != nil {
		return err
	}
	if revision == 0 {
		_, err = conn.ExecContext(ctx, `INSERT INTO review_workspace(project_id,snapshot_id,revision) VALUES(?,?,1)`, project, id)
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE review_workspace SET snapshot_id=?,revision=? WHERE project_id=? AND revision=?`, id, revision+1, project, revision)
	return err
}

// Enrollment can predate the native review projection. Give those PRs the
// same unknown metadata as new enrollments until the observer reads GitHub.
func migrateMissingQueuePulls(ctx context.Context, conn *sql.Conn, project string, revision int64, numbers []int64) error {
	for _, statement := range []string{
		`INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,
 ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json,metadata_json,delivery_selected)
 SELECT ?1,q.value,?2,'PR #'||q.value,'unknown','','','','unknown','unknown',0,0,0,'[]','[]','{}',0
 FROM json_each(?3) q WHERE NOT EXISTS(SELECT 1 FROM review_current_pulls p WHERE p.project_id=?1 AND p.number=q.value)`,
		`INSERT INTO review_pull_memberships(project_id,number,start_revision,end_revision,version_revision,position)
 SELECT v.project_id,v.number,?2,NULL,?2,ROW_NUMBER() OVER (ORDER BY q.key)+
 (SELECT COALESCE(MAX(p.position),-1) FROM review_current_pulls p WHERE p.project_id=?1)
 FROM json_each(?3) q JOIN review_pull_versions v ON v.project_id=?1 AND v.number=q.value AND v.version_revision=?2`,
	} {
		if _, err := conn.ExecContext(ctx, statement, project, revision, mustJSON(numbers)); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO review_current_pulls(project_id,number,start_revision,position)
 SELECT project_id,number,start_revision,position FROM review_pull_memberships WHERE project_id=? AND start_revision=?`, project, revision); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO review_current_totals(project_id,pull_number,run_count,attempt_count,incomplete_run_count,
 hosted_run_count,cli_run_count,subagent_run_count,manual_run_count)
 SELECT project_id,number,0,0,0,0,0,0,0 FROM review_current_pulls WHERE project_id=? AND start_revision=?`, project, revision)
	return err
}

func reconcileQueueOrder(ctx context.Context, q HistoryQuery, project, snapshot string, configured []int64) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT number,state,delivery_selected,removed FROM (
 SELECT number,state,delivery_selected,0 AS removed,position FROM review_pulls WHERE project_id=?1 AND snapshot_id=?2
 UNION ALL SELECT number,'',0,1,position FROM review_retired_pulls WHERE project_id=?1 AND snapshot_id=?2
 ) ORDER BY position`, project, snapshot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var merged []int64
	retired := make(map[int64]bool)
	for rows.Next() {
		var number int64
		var state string
		var displayed, removed bool
		if err = rows.Scan(&number, &state, &displayed, &removed); err != nil {
			return nil, err
		}
		if removed {
			retired[number] = true
		}
		if displayed && state == "merged" {
			merged = append(merged, number)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	seen := make(map[int64]bool)
	out := make([]int64, 0, len(configured))
	for _, n := range append(slices.Clone(configured), merged...) {
		if !seen[n] && !retired[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}
