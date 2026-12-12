package reviewexec

import (
	"context"
	"database/sql"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// Local positions explain remaining queue work, never source readiness. Read
// the complete configured prefix once so a browser history window cannot turn
// a known merged predecessor into an unknown gap.
type localFrontPull struct {
	state, head, base, ref string
	draft                  bool
}

func localFrontFallback(value FrontChannel) bool {
	if value.State == "held" && value.Reason == "reviews_paused" {
		return true
	}
	if value.State != "unknown" {
		return false
	}
	switch value.Reason {
	case "source_frame_unavailable", "configuration_changed", "visible_source_changed", "source_prefix_incomplete":
		return true
	}
	return false
}

func readLocalFrontPulls(ctx context.Context, tx *sql.Tx, project, snapshot string, queue []int64) (map[int64]localFrontPull, error) {
	relation, err := reviews.QueuePullReadRelation(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.number,p.state,p.head_sha,p.base_sha,p.base_ref,json_type(p.metadata_json,'$.is_draft') IS 'true' FROM `+relation+` p
 WHERE p.project_id=? AND p.snapshot_id=? AND p.number IN (SELECT value FROM json_each(?))
 AND EXISTS(SELECT 1 FROM review_snapshots s JOIN projects project ON project.id=s.project_id WHERE s.project_id=p.project_id AND s.snapshot_id=p.snapshot_id AND s.repository_id=project.github_repository_id)
 AND NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number)`, project, snapshot, encoded(queue))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pulls := make(map[int64]localFrontPull, len(queue))
	for rows.Next() {
		var number int64
		var p localFrontPull
		if err := rows.Scan(&number, &p.state, &p.head, &p.base, &p.ref, &p.draft); err != nil {
			return nil, err
		}
		pulls[number] = p
	}
	return pulls, rows.Err()
}

func localChannelFront(ctx context.Context, tx *sql.Tx, project string, queue []int64, channel string, pulls map[int64]localFrontPull) (FrontChannel, bool, error) {
	for _, number := range queue {
		p, found := pulls[number]
		if !found || p.state == "unknown" {
			break
		}
		if p.state == "merged" || p.state == "closed" || p.draft {
			continue
		}
		if p.state != "open" || !sha.MatchString(p.head) || !sha.MatchString(p.base) || !safeText(p.ref, 256) || p.ref == "" {
			break
		}
		rounds, err := readRoundControl(ctx, tx, project, number, channel)
		if err != nil {
			return FrontChannel{}, false, err
		}
		if rounds.Configured && (rounds.Closed || roundDone(rounds)) {
			continue
		}
		return FrontChannel{Channel: channel, State: "held", Reason: "local_queue_position", PullNumber: number, HeadSHA: p.head, BaseSHA: p.base, BaseRef: p.ref, CheckedAt: stamp()}, true, nil
	}
	return FrontChannel{}, false, nil
}
