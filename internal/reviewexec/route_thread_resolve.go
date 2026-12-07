package reviewexec

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// routedThreadResolver is the GitHub write a routed Hosted finding needs.
type routedThreadResolver interface {
	ResolveCommentThread(ctx context.Context, repository string, number, commentID int64, reply string) (bool, error)
}

// routeThreadReaders holds the lifecycle readers by capability, so routing a
// finding can resolve its GitHub conversation with the project's own client.
type routeThreadReaders struct {
	mu      sync.RWMutex
	readers map[string]TargetReader
}

func (e *Engine) setRouteThreadReaders(readers map[string]TargetReader) {
	e.routeThreads.mu.Lock()
	e.routeThreads.readers = readers
	e.routeThreads.mu.Unlock()
}

func (e *Engine) routeThreadReader(capability string) TargetReader {
	e.routeThreads.mu.RLock()
	defer e.routeThreads.mu.RUnlock()
	return e.routeThreads.readers[capability]
}

// routedThreadReply names the route, its receiving PR if any, and its reason.
func routedThreadReply(route string, target int64, reason string) string {
	if len(reason) > 1000 {
		reason = reason[:1000] + "…"
	}
	where := ""
	if target > 0 {
		where = fmt.Sprintf(" to #%d", target)
	}
	return fmt.Sprintf("Routed by FireController%s (route %s), so this conversation is resolved here.\n\nReason: %s", where, route, reason)
}

// resolveRoutedThread replies on and resolves the GitHub conversation of a
// routed inline Hosted finding. Routing means the finding is handled
// elsewhere, so its conversation must not keep blocking this PR's merge. It is
// best effort after the route commits: a summary or CLI finding has no
// conversation, and a failure is logged and leaves the thread for the worker.
func (e *Engine) resolveRoutedThread(project, route, evidenceID string, finding, target int64, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var repository, capability string
	var number, commentID int64
	err := readOnly(ctx, e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
		evidence, _, err := sourceRouteState(ctx, tx, project, evidenceID)
		if err != nil {
			return err
		}
		hosted := evidence.Capture.Hosted
		if hosted == nil || finding < 0 || finding >= int64(len(hosted.Sources)) || hosted.Sources[finding].Kind != "inline" {
			return nil
		}
		c, _, err := readConfiguration(ctx, tx, project)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT repository FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
			return err
		}
		capability, number, commentID = c.CapabilityID, evidence.Anchor.PullNumber, hosted.Sources[finding].CommentID
		return nil
	})
	if err != nil || commentID <= 0 {
		if err != nil {
			slog.WarnContext(ctx, "routed finding conversation not resolved", "evidence_id", evidenceID, "finding", finding, "reason", "source_unreadable")
		}
		return
	}
	resolver, ok := e.routeThreadReader(capability).(routedThreadResolver)
	if !ok {
		slog.WarnContext(ctx, "routed finding conversation not resolved", "evidence_id", evidenceID, "finding", finding, "reason", "resolver_unavailable")
		return
	}
	if _, err := resolver.ResolveCommentThread(ctx, repository, number, commentID, routedThreadReply(route, target, reason)); err != nil {
		slog.WarnContext(ctx, "routed finding conversation not resolved", "evidence_id", evidenceID, "finding", finding, "reason", lifecycleErrorCode(err))
	}
}

// ResolveRoutedThreads resolves the GitHub conversation of every active route
// from the last 30 days whose source PR is open. A daemon start (every deploy)
// runs it once after the readers are set, so a failed or older route is
// retried; an already resolved conversation costs one read and no write.
func (e *Engine) ResolveRoutedThreads(ctx context.Context) int {
	if e == nil || e.store == nil {
		return 0
	}
	type routed struct {
		project, id, evidence, reason string
		finding, target               int64
	}
	var routes []routed
	since := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)
	err := readOnly(ctx, e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT r.project_id,r.id FROM (SELECT project_id,id,source_pull_number AS pull_number,state,created_at FROM review_finding_routes) r
 WHERE r.state='active' AND r.created_at>=? AND NOT `+hostedPullClosedFor("r")+` ORDER BY r.created_at,r.id LIMIT 200`, since)
		if err != nil {
			return err
		}
		var ids [][2]string
		for rows.Next() {
			var project, id string
			if err := rows.Scan(&project, &id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, [2]string{project, id})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, pair := range ids {
			route, err := readFindingRoute(ctx, tx, pair[0], pair[1])
			if err != nil {
				continue
			}
			routes = append(routes, routed{pair[0], route.ID, route.SourceEvidenceID, route.RoutingReason, route.Finding, route.TargetPullNumber})
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "routed finding conversations not swept", "reason", "routes_unreadable")
		return 0
	}
	for _, r := range routes {
		if ctx.Err() != nil {
			break
		}
		e.resolveRoutedThread(r.project, r.id, r.evidence, r.finding, r.target, r.reason)
	}
	return len(routes)
}
