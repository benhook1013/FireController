package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

// SourceMetadataPin binds an already visible PR to its display facts before
// provider I/O. Attempts and findings may advance independently of this pin.
// Its private fields prevent an in-process caller from inventing a baseline.
type SourceMetadataPin struct {
	project         string
	number          int64
	fingerprint     string
	start, revision int64
	causal          sourceMetadataCausal
}

// Present reports whether the pin represents a visible retained PR.
func (p SourceMetadataPin) Present() bool { return p.project != "" }

type sourceMetadataCausal struct {
	state, head, baseRef, baseSHA string
	deliverySelected              int64
	branches                      PullBranches
	hasBranches                   bool
}

func newSourceMetadataCausal(state, head, baseRef, baseSHA, raw string, deliverySelected int64) (sourceMetadataCausal, error) {
	m, err := ReadPullMetadata(raw, state)
	c := sourceMetadataCausal{state: state, head: head, baseRef: baseRef, baseSHA: baseSHA, deliverySelected: deliverySelected}
	if m.Branches != nil {
		c.branches, c.hasBranches = *m.Branches, true
	}
	return c, err
}

// CheckSourceMetadataPin checks the original pre-I/O comparison against an
// indexed, bounded slice of this PR's retained membership history. The returned
// pin can refresh display-only facts (such as CI) only after continuity is proved.
// A false continuity result grants no permission to publish the old read.
func CheckSourceMetadataPin(ctx context.Context, tx *sql.Tx, pin SourceMetadataPin) (SourceMetadataPin, bool, bool, error) {
	return checkSourceMetadataPin(ctx, tx, pin, false)
}

// CheckEnrichmentSourceMetadataPin additionally requires uninterrupted display
// custody. Metadata refreshes may still rebase display-only changes.
func CheckEnrichmentSourceMetadataPin(ctx context.Context, tx *sql.Tx, pin SourceMetadataPin) (SourceMetadataPin, bool, bool, error) {
	return checkSourceMetadataPin(ctx, tx, pin, true)
}

func checkSourceMetadataPin(ctx context.Context, tx *sql.Tx, pin SourceMetadataPin, requireDisplayContinuity bool) (current SourceMetadataPin, continuous, sameDisplay bool, err error) {
	if pin.project == "" || pin.number < 1 {
		return current, false, false, nil
	}
	pins, err := PinSourceMetadata(ctx, tx, pin.project, []int64{pin.number})
	if err != nil {
		return current, false, false, err
	}
	current, ok := pins[pin.number]
	if !ok {
		return current, false, false, nil
	}
	sameDisplay = current.fingerprint == pin.fingerprint
	continuous, err = sourceMetadataContinuous(ctx, tx, pin, current, requireDisplayContinuity, &sameDisplay)
	return current, continuous, sameDisplay, err
}

const maxSourceMetadataIntervals = 64

func sourceMetadataContinuous(ctx context.Context, tx *sql.Tx, pin, current SourceMetadataPin, requireDisplayContinuity bool, sameDisplay *bool) (bool, error) {
	if pin.causal != current.causal || pin.start > current.start || pin.revision < pin.start || pin.revision > current.revision {
		return false, nil
	}
	var rawFloor string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM metadata WHERE key=?), '1')`, core.ReviewHistoryFloorPrefix+pin.project).Scan(&rawFloor); err != nil {
		return false, err
	}
	floor, parseErr := strconv.ParseInt(rawFloor, 10, 64)
	if parseErr != nil || strconv.FormatInt(floor, 10) != rawFloor || floor < 1 || floor > current.revision {
		return false, historyInconsistent()
	}
	if pin.revision < floor {
		return false, nil
	}
	var retired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_retired_memberships
 WHERE project_id=? AND number=? AND start_revision>? AND start_revision<=?)`, pin.project, pin.number, pin.revision, current.revision).Scan(&retired); err != nil || retired {
		return false, err
	}
	// Same-project global revisions are deliberately not scanned: unrelated PR
	// activity cannot invalidate this observation or increase the work here.
	rows, err := tx.QueryContext(ctx, `SELECT m.start_revision,m.end_revision,v.state,v.head_sha,v.base_ref,v.base_sha,v.metadata_json,v.delivery_selected,v.title,v.ci_state,v.mergeability
 FROM review_pull_memberships m CROSS JOIN review_pull_versions v
 ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 WHERE m.project_id=? AND m.number=? AND m.start_revision BETWEEN ? AND ?
 ORDER BY m.start_revision LIMIT ?`, pin.project, pin.number, pin.start, current.revision, maxSourceMetadataIntervals+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	expected := pin.start
	count := 0
	proven := false
	for rows.Next() {
		var start, selected int64
		var end sql.NullInt64
		var state, head, baseRef, baseSHA, raw, title, ci, mergeability string
		if err := rows.Scan(&start, &end, &state, &head, &baseRef, &baseSHA, &raw, &selected, &title, &ci, &mergeability); err != nil {
			return false, err
		}
		causal, err := newSourceMetadataCausal(state, head, baseRef, baseSHA, raw, selected)
		if err != nil {
			return false, &SourceMetadataError{ProjectID: pin.project, PullNumber: pin.number, cause: err}
		}
		if !validText(title, 500, true) || !oneOf(state, "open", "merged", "closed", "unknown") ||
			!validSHA(head) || !validText(baseRef, 256, false) || !validSHA(baseSHA) ||
			!oneOf(ci, "unknown", "pending", "success", "failure", "not_required") ||
			!oneOf(mergeability, "unknown", "mergeable", "conflicting") {
			return false, &SourceMetadataError{ProjectID: pin.project, PullNumber: pin.number, cause: historyInconsistent()}
		}
		if count >= maxSourceMetadataIntervals || proven || start != expected || causal != pin.causal || (count == 0 && end.Valid && end.Int64 <= pin.revision) {
			return false, nil
		}
		if requireDisplayContinuity && *sameDisplay &&
			fingerprintSourceDisplay([]any{title, state, head, baseRef, baseSHA, ci, mergeability}, raw) != pin.fingerprint {
			*sameDisplay = false
		}
		count++
		if !end.Valid {
			proven = start == current.start
			if !proven {
				return false, nil
			}
		} else {
			expected = end.Int64
		}
	}
	return proven, rows.Err()
}

func sourceMetadataFingerprint(body []any) string {
	// Exclude completeness, run/attempt counts and summaries: this publication
	// must preserve concurrent evidence while rejecting changed display facts.
	return fingerprintSourceDisplay(body[:7], body[12])
}

func fingerprintSourceDisplay(fields []any, metadata any) string {
	sum := sha256.Sum256([]byte(mustJSON([]any{fields, metadata})))
	return hex.EncodeToString(sum[:])
}

// PinSourceMetadata uses indexed current references only. Missing/retired PRs
// are deliberately omitted; a provider read cannot reactivate queue entries.
func PinSourceMetadata(ctx context.Context, tx *sql.Tx, project string, numbers []int64) (map[int64]SourceMetadataPin, error) {
	if len(numbers) > maxQueuePulls {
		return nil, validationError("Select a bounded source prefix.")
	}
	pins := make(map[int64]SourceMetadataPin, len(numbers))
	for _, n := range numbers {
		var retired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?)`, project, n).Scan(&retired); err != nil {
			return nil, err
		}
		if retired {
			continue
		}
		body, _, err := retainedTransferPullBody(ctx, tx, project, n)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := validateSourceMetadataBody(project, n, body); err != nil {
			return nil, err
		}
		pin := SourceMetadataPin{project: project, number: n, fingerprint: sourceMetadataFingerprint(body)}
		if err := tx.QueryRowContext(ctx, `SELECT c.start_revision,w.revision FROM review_current_pulls c
 JOIN review_workspace w ON w.project_id=c.project_id WHERE c.project_id=? AND c.number=?`, project, n).Scan(&pin.start, &pin.revision); err != nil {
			return nil, err
		}
		state, stateOK := body[1].(string)
		head, headOK := body[2].(string)
		baseRef, refOK := body[3].(string)
		baseSHA, baseOK := body[4].(string)
		raw, rawOK := body[12].(string)
		selected, selectedOK := body[13].(int64)
		if !stateOK || !headOK || !refOK || !baseOK || !rawOK || !selectedOK {
			return nil, historyInconsistent()
		}
		pin.causal, err = newSourceMetadataCausal(state, head, baseRef, baseSHA, raw, selected)
		if err != nil {
			return nil, err
		}
		pins[n] = pin
	}
	return pins, nil
}

// SourcePublication reports invalid provider display records separately from
// committed valid peers. An empty receipt alone must not imply every PR was read.
type SourcePublication struct {
	Receipt
	InvalidPulls []int64
}

// ValidSourceDisplayMetadata checks provider display fields without permitting
// them to hide mandatory comparison facts. Identity and retained-state checks
// remain the publisher's responsibility.
func ValidSourceDisplayMetadata(pull PullInput) bool {
	return validText(pull.Title, 500, true) && validText(pull.BaseRef, 256, false) && pullMetadata(pull).Validate(pull.State) == nil
}

// PublishSourceMetadata reuses fresh, already-read source facts. It performs no
// provider work and grants no review permission. Only existing visible entries
// whose display facts still match their pre-I/O pin can change. Every evidence
// record, queue position, retirement and historical snapshot remains retained.
func PublishSourceMetadata(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, pulls []PullInput) (SourcePublication, error) {
	return publishSourceMetadata(ctx, tx, scope, repositoryID, pins, pulls, nil)
}

func publishSourceMetadata(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, pulls []PullInput, statuses map[int64]SourceStatus) (SourcePublication, error) {
	return publishSourceMetadataWithTerminal(ctx, tx, scope, repositoryID, pins, pulls, statuses, nil)
}

// PublishVerifiedSourceStatus can deliver a terminal notice backed by the
// timestamp in the same verified provider observation. Missing proof can still
// settle display and CI without creating an inferred event.
func PublishVerifiedSourceStatus(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, status SourceStatus, terminalAt string) (SourcePublication, error) {
	if !oneOf(status.CIState, "", "unknown", "pending", "success", "failure", "not_required") || !oneOf(status.Mergeability, "", "unknown", "mergeable", "conflicting") || !oneOf(status.MergeStateStatus, "", "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE") {
		return SourcePublication{}, validationError("Source status contains an unsupported observation.")
	}
	return publishSourceMetadataWithTerminal(ctx, tx, scope, repositoryID, pins, []PullInput{status.Pull}, map[int64]SourceStatus{status.Pull.Number: status}, map[int64]string{status.Pull.Number: terminalAt})
}

func publishSourceMetadataWithTerminal(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, pulls []PullInput, statuses map[int64]SourceStatus, providerTimes map[int64]string) (SourcePublication, error) {
	if len(pulls) > maxQueuePulls {
		return SourcePublication{}, validationError("Select a bounded source prefix.")
	}
	var actualRepo int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&actualRepo); err != nil {
		return SourcePublication{}, err
	}
	if actualRepo != repositoryID {
		return SourcePublication{}, validationError("Source repository identity changed.")
	}
	type change struct {
		number   int64
		position int
		body     []any
		notice   bool
	}
	changes := []change{}
	type terminalNotice struct {
		number     int64
		state      string
		title      string
		at         time.Time
		repository string
	}
	verifiedNotices := []terminalNotice{}
	invalid := []int64{}
	seen := map[int64]bool{}
	for _, pull := range pulls {
		if pull.Number < 1 || pull.Number > 2147483647 || !validSHA(pull.HeadSHA) || !validSHA(pull.BaseSHA) || !oneOf(pull.State, "open", "merged", "closed", "unknown") {
			return SourcePublication{}, validationError("Source metadata contains invalid pull identity or state.")
		}
		if seen[pull.Number] || len(pull.Runs) != 0 || len(pull.Attempts) != 0 || pull.Complete || pull.CIState != "" || pull.Mergeability != "" || pull.MergeStateStatus != "" {
			return SourcePublication{}, validationError("Source metadata contains unsupported evidence or summary fields.")
		}
		seen[pull.Number] = true
		pin, ok := pins[pull.Number]
		if !ok {
			continue
		}
		if pin.project != scope.ProjectID || pin.number != pull.Number {
			return SourcePublication{}, validationError("Source baseline belongs to another project or PR.")
		}
		_, continuous, sameDisplay, err := CheckSourceMetadataPin(ctx, tx, pin)
		if err != nil {
			return SourcePublication{}, err
		}
		if !continuous || !sameDisplay {
			continue
		}
		old, position, err := retainedTransferPullBody(ctx, tx, scope.ProjectID, pull.Number)
		if err != nil {
			return SourcePublication{}, err
		}
		if pull.Title == "" {
			pull.Title, _ = old[0].(string)
		}
		// Invalid optional provider display facts must not prevent the source
		// worker from settling. Validate retained same-head metadata first so
		// omitting a candidate cannot conceal corrupt inherited facts.
		if _, err := inheritedPullMetadata(old, PullInput{HeadSHA: pull.HeadSHA, State: pull.State}); err != nil {
			return SourcePublication{}, err
		}
		if !ValidSourceDisplayMetadata(pull) {
			invalid = append(invalid, pull.Number)
			continue
		}
		pull.CIState, pull.Mergeability = "unknown", "unknown"
		if old[2] == pull.HeadSHA && old[3] == pull.BaseRef && old[4] == pull.BaseSHA {
			pull.CIState, _ = old[5].(string)
			pull.Mergeability, _ = old[6].(string)
		}
		if status, ok := statuses[pull.Number]; ok {
			if status.Mergeability != "" {
				pull.Mergeability = status.Mergeability
			}
			pull.MergeStateStatus = status.MergeStateStatus
			if status.CIState != "" {
				pull.CIState = status.CIState
			}
		}
		if err = validateObservationContent([]PullInput{pull}, nil, true); err != nil {
			return SourcePublication{}, err
		}
		metadata, err := inheritedPullMetadata(old, pull)
		if err != nil {
			return SourcePublication{}, err
		}
		body := append([]any(nil), old...)
		body[0], body[1], body[2], body[3], body[4], body[5], body[6], body[12] = pull.Title, pull.State, pull.HeadSHA, pull.BaseRef, pull.BaseSHA, pull.CIState, pull.Mergeability, metadata
		if old[2] != pull.HeadSHA {
			body[7] = int64(0)
		}
		status, hasStatus := statuses[pull.Number]
		terminalAt, providerTerminal := providerTimes[pull.Number]
		terminal := pull.State == "merged" || pull.State == "closed"
		legacyNotice := hasStatus && !providerTerminal && old[1] == "open" && terminal
		if !reflect.DeepEqual(old, body) {
			changes = append(changes, change{pull.Number, position, body, legacyNotice})
		}
		repo := status.VerifiedRepository
		if providerTerminal && terminal && len(terminalAt) <= 64 &&
			repo.ID == repositoryID && reviewprovider.ValidGitHubRepositoryFullName(repo.FullName) {
			at, err := time.Parse(time.RFC3339Nano, terminalAt)
			if err != nil || at.IsZero() {
				continue // Metadata can settle without proof of a terminal event.
			}
			eligible := old[1] == "open"
			if !eligible && (old[1] == "unknown" || old[1] == pull.State || old[1] == "closed" && pull.State == "merged") {
				// A display-only read may clear or advance the state, or
				// the PR may have reopened and merged between polls. Require
				// tracked open history; imported terminal baselines stay quiet.
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_pull_versions
 WHERE project_id=? AND number=? AND state='open' AND version_revision<=?)`, scope.ProjectID, pull.Number, pin.revision).Scan(&eligible)
				if err != nil {
					return SourcePublication{}, err
				}
			}
			if eligible {
				verifiedNotices = append(verifiedNotices, terminalNotice{pull.Number, pull.State, pull.Title, at.UTC(), repo.FullName})
			}
		}
	}
	for _, notice := range verifiedNotices {
		if err := publishProviderTerminalNotice(ctx, tx, scope, repositoryID, notice.number, notice.state, notice.title, notice.at, notice.repository); err != nil {
			return SourcePublication{}, err
		}
	}
	if len(changes) == 0 {
		return SourcePublication{InvalidPulls: invalid}, nil
	}
	var previous, observed string
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT w.snapshot_id,w.revision,s.observed_at FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE w.project_id=?`, scope.ProjectID).Scan(&previous, &revision, &observed); err != nil {
		return SourcePublication{}, err
	}
	if revision == int64(^uint64(0)>>1) {
		return SourcePublication{}, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", 409)
	}
	id := core.NewID("review_snapshot")
	next := revision + 1
	fingerprint := sha256.Sum256([]byte(previous + "\x00" + mustJSON(pulls)))
	// A partial source refresh does not refresh other rows' observation age.
	if _, err := tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, repositoryID, nativeSource, observed, time.Now().UTC().Format(time.RFC3339Nano), hex.EncodeToString(fingerprint[:])); err != nil {
		return SourcePublication{}, err
	}
	write := newHistorySnapshotWrite(scope.ProjectID, next)
	for _, c := range changes {
		if err := write.pull(ctx, tx, c.number, c.position, c.body); err != nil {
			return SourcePublication{}, err
		}
	}
	if err := write.applyCurrent(ctx, tx, id, revision); err != nil {
		return SourcePublication{}, err
	}
	for _, c := range changes {
		if c.notice {
			if err := publishTerminalNotices(ctx, tx, scope, id, c.number, c.body[1].(string), c.body[0].(string)); err != nil {
				return SourcePublication{}, err
			}
		}
	}
	if err := core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "source": nativeSource}); err != nil {
		return SourcePublication{}, err
	}
	if err := publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return SourcePublication{}, err
	}
	return SourcePublication{Receipt: Receipt{ID: id, Revision: next, Outcome: "source_observed"}, InvalidPulls: invalid}, nil
}

// NotificationSchemaSQL owns current worker preferences, independently of the
// immutable review-history schema and its expensive startup backfill.
func NotificationSchemaSQL() []string {
	return []string{`CREATE TABLE review_pr_followers (
 project_id TEXT NOT NULL REFERENCES projects(id),
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 worker_id TEXT NOT NULL,
 mode TEXT NOT NULL CHECK(mode IN ('auto','follow','muted')),
 revision INTEGER NOT NULL CHECK(revision>=1),
 updated_at TEXT NOT NULL,
 PRIMARY KEY(project_id,pull_number,worker_id),
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)
);`}
}

func EnsureNotificationSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_notifications", NotificationSchemaSQL())
}

type Following struct {
	ProjectID  string `json:"project_id"`
	PullNumber int64  `json:"pull_number"`
	WorkerID   string `json:"worker_id"`
	Mode       string `json:"mode"`
	Revision   int64  `json:"revision"`
	Tracked    bool   `json:"tracked"`
}

func ReadFollowing(ctx context.Context, q HistoryQuery, project, worker string, number int64) (Following, error) {
	v := Following{ProjectID: project, PullNumber: number, WorkerID: worker, Mode: "none"}
	err := q.QueryRowContext(ctx, `SELECT mode,revision FROM review_pr_followers WHERE project_id=? AND pull_number=? AND worker_id=?`, project, number, worker).Scan(&v.Mode, &v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err == nil && (!oneOf(v.Mode, "auto", "follow", "muted") || v.Revision < 1) {
		err = historyInconsistent()
	}
	return v, err
}

// AutoFollow records actual explicit participation and refreshes its time. An existing explicit mute
// wins permanently until that worker deliberately follows again.
func AutoFollow(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64) error {
	if scope.WorkerID == "" {
		return nil
	}
	if number < 1 || number > 2147483647 {
		return validationError("Select a positive 32-bit PR number.")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO review_pr_followers(project_id,pull_number,worker_id,mode,revision,updated_at)
 SELECT ?,?,w.id,'auto',1,? FROM workers w WHERE w.project_id=? AND w.id=?
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)
 ON CONFLICT(project_id,pull_number,worker_id) DO UPDATE SET updated_at=excluded.updated_at WHERE mode<>'muted'`, scope.ProjectID, number, time.Now().UTC().Format(time.RFC3339Nano), scope.ProjectID, scope.WorkerID)
	return err
}

// ValidateNotificationPreferences is a read-only backup boundary; exact schema
// definitions and ordinary foreign keys remain the inspection owner's checks.
func ValidateNotificationPreferences(ctx context.Context, q HistoryQuery) error {
	var seeded sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND value='1' THEN value END FROM metadata WHERE key='review_notifications:manual_seed_v1'`).Scan(&seeded); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else if !seeded.Valid {
		return historyInconsistent()
	}
	rows, err := q.QueryContext(ctx, `SELECT
 CASE WHEN typeof(f.project_id)='text' AND length(CAST(f.project_id AS BLOB)) BETWEEN 1 AND 128 THEN f.project_id END,
 CASE WHEN typeof(f.pull_number)='integer' AND f.pull_number BETWEEN 1 AND 2147483647 THEN f.pull_number END,
 CASE WHEN typeof(f.worker_id)='text' AND length(CAST(f.worker_id AS BLOB)) BETWEEN 1 AND 128 THEN f.worker_id END,
 CASE WHEN typeof(f.mode)='text' AND f.mode IN ('auto','follow','muted') THEN f.mode END,
 CASE WHEN typeof(f.revision)='integer' AND f.revision>=1 THEN f.revision END,
 CASE WHEN typeof(f.updated_at)='text' AND length(CAST(f.updated_at AS BLOB)) BETWEEN 1 AND 64 THEN f.updated_at END,
 w.id IS NOT NULL
 FROM review_pr_followers f LEFT JOIN workers w ON w.project_id=f.project_id AND w.id=f.worker_id ORDER BY f.project_id,f.pull_number,f.worker_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var project, worker, mode, updated sql.NullString
		var number, revision sql.NullInt64
		var owner bool
		if err := rows.Scan(&project, &number, &worker, &mode, &revision, &updated, &owner); err != nil {
			return err
		}
		// Each SQL projection admits only supported values. A NULL from
		// that check is retained-state inconsistency, not a driver error.
		if !project.Valid || !worker.Valid || !mode.Valid || !updated.Valid || !number.Valid || !revision.Valid || !owner {
			return historyInconsistent()
		}
		if at, err := time.Parse(time.RFC3339Nano, updated.String); err != nil || at.IsZero() {
			return historyInconsistent()
		}
	}
	return rows.Err()
}

// The provider instant identifies the event, not its mutable display title or
// repository slug. Replays leave the first message and link intact.
func publishProviderTerminalNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID, number int64, state, title string, at time.Time, repository string) error {
	key := fmt.Sprintf("pr-provider-terminal:%s:%d:%d:%s:%s", scope.ProjectID, repositoryID, number, state, at.Format(time.RFC3339Nano))
	body := fmt.Sprintf("PR #%d was %s: %s\nhttps://github.com/%s/pull/%d", number, state, title, repository, number)
	worker, err := followerNoticeRecipient(ctx, tx, scope.ProjectID, number, true)
	if err != nil || worker == "" {
		return err
	}
	_, err = inbox.PublishControllerMessageOnce(ctx, tx, scope, key, worker, body)
	return err
}

func publishTerminalNotices(ctx context.Context, tx *sql.Tx, scope core.Scope, snapshot string, number int64, state, title string) error {
	project := scope.ProjectID
	var repository string
	if err := tx.QueryRowContext(ctx, `SELECT repository FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return err
	}
	body := fmt.Sprintf("PR #%d was %s: %s\nhttps://github.com/%s/pull/%d", number, state, title, repository, number)
	key := fmt.Sprintf("pr-terminal:%s:%d:%s", snapshot, number, state)
	return publishFollowerNotice(ctx, tx, scope, number, key, body, true)
}

// PublishFollowerNotice notifies the one owner of a nonterminal review event.
// Unowned review work can reach the project contact; merge and close never do.
func PublishFollowerNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, key, body string) error {
	return publishFollowerNotice(ctx, tx, scope, number, key, body, false)
}

func publishFollowerNotice(ctx context.Context, tx *sql.Tx, scope core.Scope, number int64, key, body string, terminal bool) error {
	if number < 1 || number > 2147483647 {
		return validationError("Select a positive 32-bit PR number.")
	}
	_, err := inbox.PublishControllerMessageForEvent(ctx, tx, scope, key, body, func() (string, error) {
		return followerNoticeRecipient(ctx, tx, scope.ProjectID, number, terminal)
	})
	return err
}

func followerNoticeRecipient(ctx context.Context, tx *sql.Tx, project string, number int64, terminal bool) (string, error) {
	roles, err := noticeRolesInstalled(ctx, tx)
	if err != nil {
		return "", err
	}
	if roles {
		if worker, err := noticeRoleHolder(ctx, tx, project, "review-queue-owner"); err != nil || worker != "" {
			return worker, err
		}
	}
	worker, err := latestNoticeFollower(ctx, tx, project, number)
	if err != nil || worker != "" || terminal || !roles {
		return worker, err
	}
	worker, err = noticeRoleHolder(ctx, tx, project, "contact")
	if err != nil || worker == "" {
		return worker, err
	}
	preference, err := ReadFollowing(ctx, tx, project, worker, number)
	if err != nil || preference.Mode == "muted" {
		return "", err
	}
	return worker, nil
}

// The release stack predates installing project_roles. Recognize the exact
// canonical v1 ledger when present; never treat a partial or unknown ledger as
// vacant. Its owning slice can replace this bridge with the native accessor.
const noticeRoleTableV1 = `CREATE TABLE project_roles (project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL CHECK(length(role) BETWEEN 1 AND 63),worker_id TEXT,revision INTEGER NOT NULL CHECK(revision>=1),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL,PRIMARY KEY(project_id,role),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`
const noticeRoleHistoryV1 = `CREATE TABLE project_role_history (sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),role TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>=1),worker_id TEXT,actor_id TEXT NOT NULL,actor_worker_id TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(project_id,role,revision),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`

func noticeRolesInstalled(ctx context.Context, tx *sql.Tx) (bool, error) {
	var stamp, roles, history sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT
 (SELECT CASE WHEN typeof(value)='text' THEN value ELSE '' END FROM metadata WHERE key='schema:project_roles'),
 (SELECT CASE WHEN type='table' THEN sql ELSE '' END FROM main.sqlite_schema WHERE name='project_roles'),
 (SELECT CASE WHEN type='table' THEN sql ELSE '' END FROM main.sqlite_schema WHERE name='project_role_history')`).Scan(&stamp, &roles, &history)
	if err != nil {
		return false, err
	}
	if !stamp.Valid && !roles.Valid && !history.Valid {
		return false, nil
	}
	if stamp.String != "1" || roles.String != noticeRoleTableV1 || history.String != noticeRoleHistoryV1 {
		return false, core.Fail("schema_invalid", "The project-role ledger is not a recognized v1 layout.", 500)
	}
	return true, nil
}

func noticeRoleHolder(ctx context.Context, tx *sql.Tx, project, role string) (string, error) {
	var worker string
	err := tx.QueryRowContext(ctx, `SELECT r.worker_id FROM main.project_roles r
 JOIN main.workers w ON w.project_id=r.project_id AND w.id=r.worker_id
 WHERE r.project_id=? AND r.role=?
 AND NOT EXISTS(SELECT 1 FROM main.worker_retirements x WHERE x.project_id=r.project_id AND x.worker_id=r.worker_id)`, project, role).Scan(&worker)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return worker, err
}

func latestNoticeFollower(ctx context.Context, tx *sql.Tx, project string, number int64) (string, error) {
	// SQLite date functions round away sub-millisecond ownership ordering.
	rows, err := tx.QueryContext(ctx, `SELECT f.worker_id,f.updated_at FROM review_pr_followers f
 WHERE f.project_id=? AND f.pull_number=? AND f.mode IN ('auto','follow')
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=f.project_id AND r.worker_id=f.worker_id)`, project, number)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var worker string
	var latest time.Time
	for rows.Next() {
		var id, stamp string
		if err := rows.Scan(&id, &stamp); err != nil {
			return "", err
		}
		at, _ := time.Parse(time.RFC3339Nano, stamp) // An invalid legacy time ranks oldest.
		if worker == "" || at.After(latest) || at.Equal(latest) && id < worker {
			worker, latest = id, at
		}
	}
	return worker, rows.Err()
}
