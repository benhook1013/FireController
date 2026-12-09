package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/benhook1013/FireController/internal/core"
)

const activityRowLimit = 10000

type ActivityCounts struct {
	Hosted int64 `json:"hosted"`
	CLI    int64 `json:"cli"`
}
type ActivityAverages struct {
	Hosted float64 `json:"hosted"`
	CLI    float64 `json:"cli"`
}
type ActivityBucket struct {
	Since   string `json:"since"`
	Until   string `json:"until"`
	Label   string `json:"label"`
	Partial bool   `json:"partial"`
	Hosted  int64  `json:"hosted"`
	CLI     int64  `json:"cli"`
}
type ActivityDiagnostics struct {
	Failed      int64 `json:"failed"`
	Held        int64 `json:"held"`
	Interrupted int64 `json:"interrupted"`
	Unproven    int64 `json:"unproven"`
}
type ActivityCoverage struct {
	Basis                     string   `json:"basis"`
	UndatedResults            int64    `json:"undated_results"`
	UndatedAttempts           int64    `json:"undated_attempts"`
	ExcludedIncompleteResults int64    `json:"excluded_incomplete_results"`
	Limits                    []string `json:"limits"`
}
type ActivityResponse struct {
	ProjectID       string              `json:"project_id"`
	AsOf            string              `json:"as_of"`
	Since           string              `json:"since"`
	Until           string              `json:"until"`
	Timezone        string              `json:"timezone"`
	PullNumber      int64               `json:"pull_number,omitempty"`
	Totals          ActivityCounts      `json:"totals"`
	AveragesPerHour ActivityAverages    `json:"averages_per_hour"`
	Buckets         []ActivityBucket    `json:"buckets"`
	Diagnostics     ActivityDiagnostics `json:"diagnostics"`
	Coverage        ActivityCoverage    `json:"coverage"`
}
type activityWindow struct {
	since, until time.Time
	zone         string
	location     *time.Location
	pull         int64
}

// Go's shared parser also accepts some non-RFC3339 spellings. Restrict
// request bounds without changing the spelling accepted for retained facts.
var activityBoundSyntax = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$`)

func parseActivityBound(raw string) (time.Time, error) {
	if !activityBoundSyntax.MatchString(raw) || !validActivityOffset(raw) {
		return time.Time{}, validationError("Activity bound must be an exact RFC3339 timestamp.")
	}
	normalized, exact := normalizeActivityFraction(raw)
	if !exact {
		return time.Time{}, validationError("Activity bound must be an exact RFC3339 timestamp.")
	}
	return parseTimestamp(normalized, true)
}

// The shared parser intentionally accepts historic source offsets. Request
// bounds retain the narrower RFC3339 offset range. Call after syntax validation.
func validActivityOffset(value string) bool {
	if strings.HasSuffix(value, "Z") {
		return true
	}
	if len(value) < 6 {
		return false
	}
	zone := value[len(value)-6:]
	return zone[1:3] <= "23" && zone[4:6] <= "59"
}

// The RFC3339 parser truncates fractions beyond Go's nanosecond precision.
// Discard only insignificant zeroes before applying the shared retained
// timestamp limit. Call after validating the request syntax.
func normalizeActivityFraction(value string) (string, bool) {
	start := strings.IndexByte(value, '.')
	if start < 0 {
		return value, true
	}
	fraction := value[start+1:]
	end := strings.IndexAny(fraction, "Z+-")
	if end < 0 {
		return "", false
	}
	significant := strings.TrimRight(fraction[:end], "0")
	if len(significant) > 9 {
		return "", false
	}
	if len(significant) == end {
		return value, true
	}
	if significant == "" {
		return value[:start] + fraction[end:], true
	}
	return value[:start+1] + significant + fraction[end:], true
}

func activityQuery(r *http.Request, asOf time.Time) (activityWindow, error) {
	var selected activityWindow
	invalid := func() (activityWindow, error) {
		return selected, validationError("Use hours from 1 to 168, or both since/until RFC3339 timestamps representable to nanosecond precision and at most seven days apart, a valid IANA timezone and an optional positive pull_number.")
	}
	if len(r.URL.RawQuery) > 4096 {
		return invalid()
	}
	q, err := core.QueryKeys(r, "validation_failed", "hours", "since", "until", "timezone", "pull_number")
	if err != nil {
		return selected, err
	}
	selected.zone = "UTC"
	if _, ok := q["timezone"]; ok {
		selected.zone = q.Get("timezone")
	}
	if !validText(selected.zone, 128, true) || strings.TrimSpace(selected.zone) != selected.zone || selected.zone == "Local" {
		return invalid()
	}
	// Linux distributions may install TZif data for compatibility names
	// that are not IANA zone IDs. Do not accept those host-only aliases.
	root, _, _ := strings.Cut(selected.zone, "/")
	switch root {
	case "localtime", "posix", "posixrules", "right":
		return invalid()
	}
	// Zone names consist of named components, not filesystem path aliases.
	// Leave actual zone and link resolution to the installed/embedded tzdata.
	for component := range strings.SplitSeq(selected.zone, "/") {
		if component == "" || component == "." || component == ".." {
			return invalid()
		}
	}
	selected.location, err = time.LoadLocation(selected.zone)
	if err != nil {
		return invalid()
	}
	if _, ok := q["pull_number"]; ok {
		selected.pull, err = strconv.ParseInt(q.Get("pull_number"), 10, 32)
		if err != nil || selected.pull < 1 || strconv.FormatInt(selected.pull, 10) != q.Get("pull_number") {
			return invalid()
		}
	}
	_, hasSince := q["since"]
	_, hasUntil := q["until"]
	_, hasHours := q["hours"]
	if hasSince || hasUntil {
		if !hasSince || !hasUntil || hasHours {
			return invalid()
		}
		selected.since, err = parseActivityBound(q.Get("since"))
		if err != nil {
			return invalid()
		}
		selected.until, err = parseActivityBound(q.Get("until"))
		if err != nil {
			return invalid()
		}
	} else {
		hours := 24
		if hasHours {
			hours, err = strconv.Atoi(q.Get("hours"))
			if err != nil || strconv.Itoa(hours) != q.Get("hours") || hours < 1 || hours > 168 {
				return invalid()
			}
		}
		selected.until = asOf
		selected.since = asOf.Add(-time.Duration(hours) * time.Hour)
	}
	selected.since, selected.until = selected.since.UTC(), selected.until.UTC()
	if selected.since.Year() < 0 || selected.until.Year() > 9999 || !selected.since.Before(selected.until) || selected.until.Sub(selected.since) > 7*24*time.Hour || selected.until.After(asOf.Add(5*time.Second)) {
		return invalid()
	}
	return selected, nil
}

func newActivity(project string, asOf time.Time, w activityWindow) ActivityResponse {
	result := ActivityResponse{ProjectID: project, AsOf: asOf.Format(time.RFC3339Nano), Since: w.since.Format(time.RFC3339Nano), Until: w.until.Format(time.RFC3339Nano), Timezone: w.zone, PullNumber: w.pull, Buckets: []ActivityBucket{}, Coverage: ActivityCoverage{Basis: "current_retained_results", Limits: []string{
		"Current retained source records only; this is not an exhaustive provider inventory, quota measurement or native round credit.",
		"Original producer identities remain distinct; only existing proven native/observer reconciliation removes duplicate projections.",
		"Buckets use UTC-aligned elapsed hours with local timezone/offset labels. Complete source inventory may still have source-specific coverage limitations.",
	}}}
	for start := w.since.Truncate(time.Hour); start.Before(w.until); start = start.Add(time.Hour) {
		since, until := start, start.Add(time.Hour)
		if since.Before(w.since) {
			since = w.since
		}
		if until.After(w.until) {
			until = w.until
		}
		result.Buckets = append(result.Buckets, ActivityBucket{Since: since.Format(time.RFC3339Nano), Until: until.Format(time.RFC3339Nano), Label: activityBucketLabel(start.In(w.location)), Partial: !since.Equal(start) || !until.Equal(start.Add(time.Hour))})
	}
	return result
}

// Preserve historical IANA offsets with a seconds component. Labels are
// presentation only; bucket bounds remain RFC3339 UTC instants.
func activityBucketLabel(at time.Time) string {
	_, offset := at.Zone()
	if offset%60 != 0 {
		sign := "+"
		if offset < 0 {
			sign, offset = "-", -offset
		}
		return fmt.Sprintf("%s%s%02d:%02d:%02d", at.Format("2006-01-02T15:04:05"), sign, offset/3600, (offset/60)%60, offset%60)
	}
	return at.Format(time.RFC3339)
}

func activity(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		asOf := time.Now().UTC()
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		selected, err := activityQuery(r, asOf)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result := newActivity(scope.ProjectID, asOf, selected)
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_workspace WHERE project_id=?)`, scope.ProjectID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return nil
			}
			if err := activityRuns(ctx, tx, scope.ProjectID, selected, &result); err != nil {
				return err
			}
			return activityAttempts(ctx, tx, scope.ProjectID, selected, &result)
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		elapsed := selected.until.Sub(selected.since).Hours()
		result.AveragesPerHour = ActivityAverages{Hosted: float64(result.Totals.Hosted) / elapsed, CLI: float64(result.Totals.CLI) / elapsed}
		if result.Coverage.UndatedResults > 0 || result.Coverage.UndatedAttempts > 0 {
			result.Coverage.Limits = append(result.Coverage.Limits, "Undated counts cover the selected project's current records, not a known position in this time window; no snapshot or start date was substituted.")
		}
		core.WriteJSON(w, http.StatusOK, result)
	}
}

func activityUndated(ctx context.Context, tx *sql.Tx, project, kind string, pull int64, count *int64) error {
	return tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT count FROM review_activity_undated WHERE project_id=? AND kind=? AND pull_number=?),0)`, project, kind, pull).Scan(count)
}

// The partial compound indexes keep both queries bounded by the selected time
// range and candidate limit, independent of older current or historical rows.
func activityRange(project, kind string, w activityWindow) (string, []any) {
	table := "review_activity_current INDEXED BY review_activity_project_time"
	filter := " WHERE project_id=? AND kind=?"
	args := []any{project, kind}
	if w.pull != 0 {
		table = "review_activity_current INDEXED BY review_activity_pull_time"
		filter += " AND pull_number=?"
		args = append(args, w.pull)
	}
	args = append(args, w.since.Unix(), w.since.Nanosecond(), w.until.Unix(), w.until.Nanosecond(), activityRowLimit+1)
	return " FROM " + table + filter + ` AND finish_seconds IS NOT NULL
 AND (finish_seconds,finish_nanos)>=(?,?) AND (finish_seconds,finish_nanos)<(?,?) LIMIT ?`, args
}
func activityLimit() error {
	return core.Fail("review_activity_limit", "This activity window contains too many retained result or attempt candidates. Narrow the time window or select pull_number.", http.StatusConflict)
}
func activityRuns(ctx context.Context, tx *sql.Tx, project string, w activityWindow, result *ActivityResponse) error {
	if err := activityUndated(ctx, tx, project, "run", w.pull, &result.Coverage.UndatedResults); err != nil {
		return err
	}
	query, args := activityRange(project, "run", w)
	rows, err := tx.QueryContext(ctx, `SELECT channel,classification,finish_seconds,finish_nanos`+query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > activityRowLimit {
			return activityLimit()
		}
		var channel, class string
		var sec, nano int64
		if err := rows.Scan(&channel, &class, &sec, &nano); err != nil {
			return err
		}
		at := time.Unix(sec, nano).UTC()
		if at.Before(w.since) || !at.Before(w.until) {
			return historyInconsistent()
		}
		if class == "incomplete" {
			result.Coverage.ExcludedIncompleteResults++
			continue
		}
		if class != "complete" {
			return historyInconsistent()
		}
		index := int(at.Sub(w.since.Truncate(time.Hour)) / time.Hour)
		if channel == "hosted" {
			result.Totals.Hosted++
			result.Buckets[index].Hosted++
		} else if channel == "cli" {
			result.Totals.CLI++
			result.Buckets[index].CLI++
		} else {
			return historyInconsistent()
		}
	}
	return rows.Err()
}
func activityAttempts(ctx context.Context, tx *sql.Tx, project string, w activityWindow, result *ActivityResponse) error {
	if err := activityUndated(ctx, tx, project, "attempt", w.pull, &result.Coverage.UndatedAttempts); err != nil {
		return err
	}
	query, args := activityRange(project, "attempt", w)
	rows, err := tx.QueryContext(ctx, `SELECT classification`+query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > activityRowLimit {
			return activityLimit()
		}
		var class string
		if err := rows.Scan(&class); err != nil {
			return err
		}
		switch class {
		case "interrupted":
			result.Diagnostics.Interrupted++
		case "failed":
			result.Diagnostics.Failed++
		case "held":
			result.Diagnostics.Held++
		case "unproven":
			result.Diagnostics.Unproven++
		default:
			return historyInconsistent()
		}
	}
	return rows.Err()
}
