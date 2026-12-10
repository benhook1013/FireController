package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/strictjson"
)

type timelinePosition struct {
	Snapshot string `json:"snapshot"`
	Key      string `json:"key"`
	Order    int64  `json:"order"`
	ID       string `json:"id"`
}

var timelineKeyPattern = regexp.MustCompile(`^-?[0-9]{20}\.[0-9]{9}$`)

func decodeTimelinePosition(value string) (timelinePosition, error) {
	var p timelinePosition
	if value == "" {
		return p, nil
	}
	if strictjson.Decode([]byte(value), &p) != nil || p.Snapshot == "" || len(p.Snapshot) > 128 || p.Order < 0 || !strings.HasPrefix(p.ID, "review_run_") || len(p.ID) != len("review_run_")+32 || p.Key != "" && !timelineKeyPattern.MatchString(p.Key) {
		return p, validationError("Use the original timeline cursor.")
	}
	return p, nil
}

// Sort selected summary rows in SQL, never full finding bodies or a capped
// history prefix. The retained interval/run-order indexes bound the selected
// project/PR/snapshot lookup; chronology currently needs a temporary SQL sort.
// UTC seconds are exact integer arithmetic, independent of SQLite's floating
// point/millisecond date conversion. Fractional precision is padded to 9 digits.
// Subtract the RFC3339 offset separately so boundary offsets cannot overflow
// SQLite's supported wall-clock year range. The bias covers RFC3339 year zero.
// Go has historically accepted an unpadded hour and a comma fraction.
// Normalize only the sorting input; preserve original retained evidence bytes.
const normalizedTimelineTimeSQL = `replace(CASE WHEN substr(raw_time,13,1)=':'
 THEN substr(raw_time,1,11)||'0'||substr(raw_time,12) ELSE raw_time END, ',', '.')`

const timelineSecondsSQL = `CAST(strftime('%s',substr(timeline_time,1,19)||'Z') AS INTEGER)+62167305600-
 CASE WHEN substr(timeline_time,-1)='Z' THEN 0 ELSE
 (CASE substr(timeline_time,-6,1) WHEN '-' THEN -1 ELSE 1 END)*
 (CAST(substr(timeline_time,-5,2) AS INTEGER)*3600+CAST(substr(timeline_time,-2,2) AS INTEGER)*60) END`

// Preserve every existing valid key and signed cursor. The rare instants
// below the old bias sort before zero but after the empty (unknown) key.
// Go's largest accepted positive offset is 25 hours, so these keys are
// within one hour below the old bias. Complement their magnitude so string
// order follows chronological order across this additional key segment.
const timelineKeySQL = `CASE WHEN timeline_time='' THEN '' ELSE
 (CASE WHEN (` + timelineSecondsSQL + `)<0 THEN '-'||printf('%020d',86400+(` + timelineSecondsSQL + `))
 ELSE printf('%020d',` + timelineSecondsSQL + `) END)
 ||'.'||substr((CASE WHEN substr(timeline_time,20,1) IN ('.',',') THEN
 substr(timeline_time,21,length(timeline_time)-20-CASE WHEN substr(timeline_time,-1)='Z' THEN 1 ELSE 6 END)
 ELSE '' END)||'000000000',1,9) END`
const timelineColumns = `id,pull_number,source,source_run_id,channel,head_sha,reviewer,scope,outcome,attributable,complete,started_at,finished_at,found,accepted,routed,finalized,fixed,coverage_limits_json,run_order`

func serveTimelineRuns(w http.ResponseWriter, r *http.Request, store *core.Store, scope core.Scope, number int64, channel string, limit int, requested, cursor string) {
	filter := fmt.Sprintf("reviews.runs:%d:timeline:v2:instant-desc:run-order-desc:id-desc:channel=%s", number, channel)
	after, err := store.ParseCursor(scope, filter, cursor)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	p, err := decodeTimelinePosition(after)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if requested != "" && p.Snapshot != "" && requested != p.Snapshot {
		core.WriteError(w, validationError("The snapshot must match the timeline cursor."))
		return
	}
	if requested == "" {
		requested = p.Snapshot
	}
	response := RunsResponse{ProjectID: scope.ProjectID, Items: make([]RunSummary, 0, limit)}
	err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, requested)
		if err != nil {
			return err
		}
		if !found {
			return notFound("The review snapshot is unavailable.")
		}
		setMetaRuns(&response, meta)
		if _, err = pullExists(ctx, tx, scope.ProjectID, meta.SnapshotID, number); err != nil {
			return err
		}
		query := `WITH selected AS (SELECT ` + timelineColumns + `,coalesce(nullif(finished_at,''),started_at) AS raw_time FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=?`
		args := []any{scope.ProjectID, meta.SnapshotID, number}
		if channel != "" {
			query += ` AND channel=?`
			args = append(args, channel)
		}
		basis, err := effectiveRunOrderBasis(ctx, tx, scope.ProjectID, number, meta.Revision)
		if err != nil {
			return err
		}
		query += `),normalized AS (SELECT *,` + normalizedTimelineTimeSQL + ` AS timeline_time FROM selected),ordered AS (SELECT *,` + timelineKeySQL + ` AS timeline_key`
		if basis.revision != 0 {
			query += `,run_order>? AS suffix,CASE WHEN run_order>? THEN run_order ELSE -1 END AS suffix_order,source<>'worker-subagent' AS delivery_tie`
			args = append(args, basis.prefixEndOrder, basis.prefixEndOrder)
		}
		query += ` FROM normalized) SELECT ` + timelineColumns + `,timeline_key FROM ordered`
		if basis.revision == 0 {
			if p.Snapshot != "" {
				query += ` WHERE (timeline_key,run_order,id)<(?,?,?)`
				args = append(args, p.Key, p.Order, p.ID)
			}
			query += ` ORDER BY timeline_key DESC,run_order DESC,id DESC LIMIT ?`
		} else {
			const tuple = `timeline_key,suffix,suffix_order,delivery_tie,run_order,id`
			if p.Snapshot != "" {
				query += ` WHERE (` + tuple + `)<(SELECT ` + tuple + ` FROM ordered WHERE (timeline_key,run_order,id)=(?,?,?))`
				args = append(args, p.Key, p.Order, p.ID)
			}
			query += ` ORDER BY timeline_key DESC,suffix DESC,suffix_order DESC,delivery_tie DESC,run_order DESC,id DESC LIMIT ?`
		}
		args = append(args, limit+1)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		var last timelinePosition
		for rows.Next() {
			var item RunSummary
			var attributable, complete, finalized int
			var limits, key string
			var order int64
			err = rows.Scan(&item.ID, &item.PullNumber, &item.Source, &item.SourceRunID, &item.Channel, &item.HeadSHA, &item.Reviewer, &item.Scope, &item.Outcome, &attributable, &complete, &item.StartedAt, &item.FinishedAt, &item.Found, &item.Accepted, &item.Routed, &finalized, &item.Fixed, &limits, &order, &key)
			if err != nil {
				rows.Close()
				return err
			}
			if len(response.Items) == limit {
				response.HasMore = true
				break
			}
			item.Attributable = attributable != 0
			item.Complete = complete != 0
			item.Finalized = finalized != 0
			if err = strictStoredJSON(limits, &item.CoverageLimits); err != nil {
				rows.Close()
				return err
			}
			response.Items = append(response.Items, item)
			last = timelinePosition{meta.SnapshotID, key, order, item.ID}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if response.HasMore {
			b, _ := json.Marshal(last)
			response.Cursor = store.Cursor(scope, filter, string(b))
		}
		if err := attachCurrentFindings(ctx, tx, scope.ProjectID, meta.SnapshotID, true, response.Items); err != nil {
			return err
		}
		if err := enrichTimelineSeverity(ctx, tx, scope.ProjectID, meta.SnapshotID, number, response.Items); err != nil {
			return err
		}
		if displayTiming(r) {
			return attachOptionalRunDisplay(displayTimingContext(ctx, r), tx, scope.ProjectID, meta.SnapshotID, response.Items)
		}
		return nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, response)
}

func displayBucket(severity string) string {
	switch severity {
	case "critical":
		return "critical"
	case "high", "major":
		return "major"
	case "medium", "low", "minor":
		return "minor"
	case "info", "trivial":
		return "trivial"
	default:
		return "unknown"
	}
}

const hostedSeverityMaxBytes = 4096

// The text projection preserves SQLite's character decoding. Its bounded
// character prefix supplies enough UTF-8 bytes for the parser and one lookahead.
var hostedSeverityPrefixSQL = fmt.Sprintf("substr(t.detail,1,%d)", hostedSeverityMaxBytes+1)

func derivedHostedSeverity(detail string) string {
	if len(detail) > hostedSeverityMaxBytes {
		prefix := detail[:hostedSeverityMaxBytes]
		if detail[hostedSeverityMaxBytes] != '\n' {
			// A partial final line cannot establish severity. This also
			// discards any partial UTF-8 character at the byte boundary.
			prefix = prefix[:strings.LastIndexByte(prefix, '\n')+1]
		}
		detail = prefix
	}
	severity := reviewprovider.HostedDisplaySeverity(detail)
	if oneOf(severity, "critical", "high", "medium", "low", "info") {
		return severity
	}
	return "unknown"
}
func addFindingDisplaySeverity(response *RunDetailResponse) {
	if response.Run.Channel != "hosted" {
		return
	}
	for i := range response.Findings {
		f := &response.Findings[i]
		if f.Severity == "unknown" || f.Severity == "" {
			if severity := derivedHostedSeverity(f.Detail); severity != "unknown" {
				f.DisplaySeverity = severity
			}
		}
	}
}

// Native and worker-subagent finalization freeze accepted counts. Its original retained inventory
// must supply the matching partition even after a finding is routed or rejected.
// The source/version index bounds this lookup and the selected run version keeps
// pinned history from observing a future finalization.
const timelineFindingRevisionSQL = `CASE WHEN r.source IN ('native-executor','worker-subagent') AND r.finalized=1 THEN
 (SELECT v.version_revision FROM review_run_versions v
 WHERE v.project_id=r.project_id AND v.source=r.source AND v.source_run_id=r.source_run_id
 AND v.finalized=1 AND v.version_revision<=r.version_revision
 ORDER BY v.version_revision ASC LIMIT 1)
 ELSE r.version_revision END`

func isPartialCLIResult(run RunSummary) bool {
	return run.Source == "native-executor" && run.Channel == "cli" && (run.Outcome == "failed" || run.Outcome == "cancelled" || run.Outcome == "rate_limited") && !run.Complete && (run.Found > 0 || run.Finalized)
}

// Fetch only this selected page's scalar finding inventory, with a bounded
// detail prefix exclusively for Hosted findings lacking scalar severity.
func enrichTimelineSeverity(ctx context.Context, tx *sql.Tx, project, snapshot string, number int64, items []RunSummary) error {
	if len(items) == 0 {
		return nil
	}
	args := []any{}
	hosted := []string{}
	ids := []string{}
	index := map[string]int{}
	for i := range items {
		ids = append(ids, "?")
		index[items[i].ID] = i
		if items[i].Channel == "hosted" {
			hosted = append(hosted, "?")
			args = append(args, items[i].ID)
		}
	}
	prefix := `''`
	if len(hosted) > 0 {
		prefix = `CASE WHEN t.severity IN ('','unknown') AND f.disposition='accepted' AND f.run_id IN (` + strings.Join(hosted, ",") + `) THEN ` + hostedSeverityPrefixSQL + ` ELSE '' END`
	}
	query := `SELECT f.run_id,t.severity,f.disposition,` + prefix + ` FROM review_runs r
 JOIN review_finding_versions f ON f.project_id=r.project_id AND f.run_id=r.id
 AND f.pull_number=r.pull_number AND f.run_version_revision=(` + timelineFindingRevisionSQL + `)` + historyFindingTextJoin + `
 WHERE r.project_id=? AND r.snapshot_id=? AND r.pull_number=? AND r.id IN (` + strings.Join(ids, ",") + `)`
	args = append(args, project, snapshot, number)
	for _, item := range items {
		args = append(args, item.ID)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	totals := make([]int64, len(items))
	accepted := make([]int64, len(items))
	buckets := make([]AcceptedSeverity, len(items))
	for rows.Next() {
		var id, severity, disposition string
		var detail string
		if err = rows.Scan(&id, &severity, &disposition, &detail); err != nil {
			return err
		}
		i := index[id]
		totals[i]++
		if disposition != "accepted" {
			continue
		}
		accepted[i]++
		bucket := displayBucket(severity)
		if bucket == "unknown" && items[i].Channel == "hosted" {
			bucket = displayBucket(derivedHostedSeverity(detail))
		}
		switch bucket {
		case "critical":
			buckets[i].Critical++
		case "major":
			buckets[i].Major++
		case "minor":
			buckets[i].Minor++
		case "trivial":
			buckets[i].Trivial++
		default:
			buckets[i].Unknown++
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range items {
		// A partial run can reconcile accepted counts only with a retained
		// inventory or a finalized determination, not a reported count alone.
		partial := isPartialCLIResult(items[i]) && (totals[i] > 0 || items[i].Finalized && items[i].Found == 0)
		if (partial || items[i].Complete && totals[i] == items[i].Found) && accepted[i] == items[i].Accepted {
			buckets[i].Complete = true
			items[i].AcceptedSeverity = &buckets[i]
		} else {
			items[i].AcceptedSeverity = &AcceptedSeverity{Complete: false}
		}
	}
	return nil
}

const displayStartHeader = "X-FC-Review-Start"

// Read the same first activity shown during execution, bound to the immutable
// capture's attempt. This does not change recorded start/finish or sort order.
func attachDisplayStarts(ctx context.Context, tx *sql.Tx, project string, groups ...[]RunSummary) error {
	runs := make(map[string][]*RunSummary)
	ids := make([]string, 0)
	for _, group := range groups {
		for i := range group {
			run := &group[i]
			if run.Source != nativeSource || (run.Channel != "cli" && run.Channel != "hosted") {
				continue
			}
			if _, seen := runs[run.SourceRunID]; !seen {
				ids = append(ids, run.SourceRunID)
			}
			runs[run.SourceRunID] = append(runs[run.SourceRunID], run)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var available bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='review_activity_evidence' AND type='table')").Scan(&available); err != nil || !available {
		return err
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.id,o.pull_number,o.channel,o.head_sha,
		CASE o.channel WHEN 'cli' THEN json_extract(signal.body_json,'$.process_started_at') ELSE json_extract(signal.body_json,'$.observed_at') END
		FROM json_each(?) selected JOIN review_execution_evidence e ON e.id=selected.value AND e.project_id=?
		JOIN review_operations o ON o.id=e.operation_id AND o.project_id=e.project_id
		JOIN review_execution_attempts a ON a.id=e.attempt_id AND a.operation_id=o.id AND a.project_id=e.project_id
		JOIN review_activity_evidence signal ON signal.attempt_id=a.id AND signal.project_id=e.project_id
		WHERE json_extract(signal.body_json,'$.attempt_id')=a.id AND json_extract(signal.body_json,'$.head_sha')=o.head_sha
		AND (o.channel='cli' AND json_extract(signal.body_json,'$.kind')='cli_process_spawned'
		OR o.channel='hosted' AND json_extract(signal.body_json,'$.kind')='hosted_processing_observed' AND json_extract(signal.body_json,'$.trigger_id')=a.external_id)`, string(selected), project)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, channel, head string
		var stamp sql.NullString
		var number int64
		if err := rows.Scan(&id, &number, &channel, &head, &stamp); err != nil {
			return err
		}
		signal, err := time.Parse(time.RFC3339Nano, stamp.String)
		if err != nil || signal.IsZero() {
			continue
		}
		for _, run := range runs[id] {
			if run.PullNumber != number || run.HeadSHA != head || run.Channel != channel {
				continue
			}
			start, startErr := time.Parse(time.RFC3339Nano, run.StartedAt)
			finish, finishErr := time.Parse(time.RFC3339Nano, run.FinishedAt)
			if startErr == nil && finishErr == nil && !signal.Before(start) && !signal.After(finish) {
				run.DisplayStartAt = stamp.String
			}
		}
	}
	return rows.Err()
}

func attachQueueDisplayStarts(ctx context.Context, tx *sql.Tx, project, snapshot string, pulls []PullSummary) error {
	groups := make([][]RunSummary, 0, len(pulls))
	for _, pull := range pulls {
		groups = append(groups, pull.RecentRuns)
	}
	return attachOptionalRunDisplay(ctx, tx, project, snapshot, groups...)
}
