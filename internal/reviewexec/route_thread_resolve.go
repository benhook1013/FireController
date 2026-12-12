package reviewexec

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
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
	reason = clipThreadText(reason)
	where := ""
	if target > 0 {
		where = fmt.Sprintf(" to #%d", target)
	}
	return fmt.Sprintf("Routed by FireController%s (route %s), so this conversation is resolved here.\n\nReason: %s", where, route, reason)
}

// resolveRoutedThread replies on and resolves the GitHub conversation of a
// routed inline Hosted finding. Routing means the finding is handled
// elsewhere, so its conversation must not keep blocking this PR's merge.
func (e *Engine) resolveRoutedThread(project, route, evidenceID string, finding, target int64, reason string) {
	e.resolveFindingThreads(project, evidenceID, map[int64]string{finding: routedThreadReply(route, target, reason)})
}

func clipThreadText(text string) string {
	if len(text) > 1000 {
		return text[:1000] + "…"
	}
	return text
}

// fixedThreadReply names the fix commit and its proof note.
func fixedThreadReply(sha, proof string) string {
	return fmt.Sprintf("Fixed in %s (recorded in FireController), so this conversation is resolved here.\n\n%s", sha, clipThreadText(proof))
}

// decidedThreadReply covers a finding that needs no fix on this PR.
func decidedThreadReply(disposition, reason string) string {
	what := "Rejected in FireController"
	if disposition == "deferred" {
		what = "Deferred in FireController (kept on its deferred list)"
	}
	return fmt.Sprintf("%s, so this conversation is resolved here.\n\nReason: %s", what, clipThreadText(reason))
}

// inlineThreadComments maps findings to the root comment of their GitHub
// conversation. Only inline Hosted findings have one; CLI, summary and
// outside-diff findings map to nothing.
func inlineThreadComments(hosted *HostedEvidenceMetadata, findings []int64) map[int64]int64 {
	out := map[int64]int64{}
	if hosted == nil {
		return out
	}
	for _, finding := range findings {
		if finding >= 0 && finding < int64(len(hosted.Sources)) && hosted.Sources[finding].Kind == "inline" && hosted.Sources[finding].CommentID > 0 {
			out[finding] = hosted.Sources[finding].CommentID
		}
	}
	return out
}

// resolveFindingThreads replies on and resolves the GitHub conversations of
// inline Hosted findings that need nothing more on this PR: routed, fixed,
// rejected or deferred. A repository that requires conversation resolution
// otherwise blocks the merge on threads FireController already settled
// (#168, 12 Dec 2026). It is best effort after the decision commits: a
// failure is logged and leaves the thread for the worker, and resolving an
// already resolved thread writes nothing.
func (e *Engine) resolveFindingThreads(project, evidenceID string, replies map[int64]string) {
	if len(replies) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var repository, capability string
	var number int64
	comments := map[int64]int64{}
	err := readOnly(ctx, e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
		evidence, _, err := sourceRouteState(ctx, tx, project, evidenceID)
		if err != nil {
			return err
		}
		findings := make([]int64, 0, len(replies))
		for finding := range replies {
			findings = append(findings, finding)
		}
		if comments = inlineThreadComments(evidence.Capture.Hosted, findings); len(comments) == 0 {
			return nil
		}
		c, _, err := readConfiguration(ctx, tx, project)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT repository FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
			return err
		}
		capability, number = c.CapabilityID, evidence.Anchor.PullNumber
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "finding conversation not resolved", "evidence_id", evidenceID, "reason", "source_unreadable")
		return
	}
	if len(comments) == 0 {
		return
	}
	resolver, ok := e.routeThreadReader(capability).(routedThreadResolver)
	if !ok {
		slog.WarnContext(ctx, "finding conversation not resolved", "evidence_id", evidenceID, "reason", "resolver_unavailable")
		return
	}
	findings := make([]int64, 0, len(comments))
	for finding := range comments {
		findings = append(findings, finding)
	}
	slices.Sort(findings)
	for _, finding := range findings {
		if _, err := resolver.ResolveCommentThread(ctx, repository, number, comments[finding], replies[finding]); err != nil {
			slog.WarnContext(ctx, "finding conversation not resolved", "evidence_id", evidenceID, "finding", finding, "reason", lifecycleErrorCode(err))
		}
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
