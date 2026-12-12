package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/publicsite"
)

// SourceMetadataPin binds an already visible PR to its display facts before
// provider I/O. Attempts and findings may advance independently of this pin.
// Its private fields prevent an in-process caller from inventing a baseline.
type SourceMetadataPin struct {
	project     string
	number      int64
	fingerprint string
}

func sourceMetadataFingerprint(body []any) string {
	// Exclude completeness, run/attempt counts and summaries: this publication
	// must preserve concurrent evidence while rejecting changed display facts.
	sum := sha256.Sum256([]byte(mustJSON([]any{body[:7], body[12]})))
	return hex.EncodeToString(sum[:])
}

// PinSourceMetadata uses indexed current references only. Missing/retired PRs
// are deliberately omitted; a provider read cannot reactivate queue entries.
func PinSourceMetadata(ctx context.Context, tx *sql.Tx, project string, numbers []int64) (map[int64]SourceMetadataPin, error) {
	pins := make(map[int64]SourceMetadataPin, len(numbers))
	if len(numbers) == 0 {
		return pins, nil
	}
	columns := make([]string, len(historyPullFactsRecord.body))
	body := make([]any, len(columns))
	targets := make([]any, 1, len(columns)+1)
	var number int64
	targets[0] = &number
	for i, column := range historyPullFactsRecord.body {
		columns[i] = "v." + column
		targets = append(targets, &body[i])
	}
	rows, err := tx.QueryContext(ctx, "SELECT c.number,"+strings.Join(columns, ",")+`
 FROM json_each(?) q
 CROSS JOIN review_current_pulls c ON c.project_id=? AND c.number=q.value
 CROSS JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision AND m.position=c.position
 CROSS JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 WHERE NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=c.project_id AND r.number=c.number)`, mustJSON(numbers), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		if err := validateSourceMetadataBody(project, number, body); err != nil {
			return nil, err
		}
		pins[number] = SourceMetadataPin{project, number, sourceMetadataFingerprint(body)}
	}
	return pins, rows.Err()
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
	var actualRepo int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&actualRepo); err != nil {
		return SourcePublication{}, err
	}
	if actualRepo != repositoryID {
		return SourcePublication{}, validationError("Source repository identity changed.")
	}
	type change struct {
		number          int64
		position        int
		body            []any
		notice          bool
		ciNotice        bool
		mergeNotice     bool
		stateTransition string
	}
	changes := []change{}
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
		var retired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?)`, scope.ProjectID, pull.Number).Scan(&retired); err != nil {
			return SourcePublication{}, err
		}
		if retired {
			continue
		}
		old, position, err := retainedTransferPullBody(ctx, tx, scope.ProjectID, pull.Number)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return SourcePublication{}, err
		}
		if err := validateSourceMetadataBody(scope.ProjectID, pull.Number, old); err != nil {
			return SourcePublication{}, err
		}
		if sourceMetadataFingerprint(old) != pin.fingerprint {
			continue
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
			pull.autoMerge, pull.autoMergeObserved = status.AutoMerge, status.AutoMergeObserved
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
		if !reflect.DeepEqual(old, body) {
			c := change{number: pull.Number, position: position, body: body}
			if statuses != nil && old[1] != pull.State {
				c.stateTransition = pull.State
				c.notice = old[1] == "open" && (pull.State == "merged" || pull.State == "closed") || old[1] == "closed" && pull.State == "merged"
			}
			// Required CI finishing on a head (pass or fail) wakes its owner once.
			if status, ok := statuses[pull.Number]; ok && pull.State == "open" && (status.CIState == "success" || status.CIState == "failure") && (old[2] != pull.HeadSHA || old[5] != status.CIState) {
				c.ciNotice = true
			}
			// With required CI passed, GitHub first reporting the head mergeable
			// (conversations resolved, rules met) wakes its owner once too.
			oldState, _ := old[1].(string)
			if _, ok := statuses[pull.Number]; ok && !c.ciNotice && pull.State == "open" && pull.CIState == "success" && mergeableState(metadataMergeState(metadata, pull.State)) && (old[2] != pull.HeadSHA || !mergeableState(metadataMergeState(old[12], oldState))) {
				c.mergeNotice = true
			}
			changes = append(changes, c)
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
	if err := core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "source": nativeSource, "source_status_verified": true}); err != nil {
		return SourcePublication{}, err
	}
	for _, c := range changes {
		switch c.stateTransition {
		case "closed", "merged":
			if err := inbox.ClosePullAttention(ctx, tx, scope.ProjectID, c.number); err != nil {
				return SourcePublication{}, err
			}
			if err := inbox.RefreshPullEvidenceAttention(ctx, tx, scope.ProjectID, c.number); err != nil {
				return SourcePublication{}, err
			}
		case "open":
			if err := inbox.ReopenPullAttention(ctx, tx, scope.ProjectID, c.number); err != nil {
				return SourcePublication{}, err
			}
			if err := inbox.RefreshPullEvidenceAttention(ctx, tx, scope.ProjectID, c.number); err != nil {
				return SourcePublication{}, err
			}
		}
		if c.ciNotice {
			if err := publishCINotice(ctx, tx, scope, c.number, c.body[2].(string), c.body[5].(string), metadataMergeState(c.body[12], c.body[1].(string))); err != nil {
				return SourcePublication{}, err
			}
		}
		if c.mergeNotice {
			if err := publishMergeableNotice(ctx, tx, scope, c.number, c.body[2].(string)); err != nil {
				return SourcePublication{}, err
			}
		}
		if c.notice {
			if err := publishTerminalNotices(ctx, tx, scope, id, previous, c.number, c.body[1].(string), c.body[0].(string)); err != nil {
				return SourcePublication{}, err
			}
		}
	}
	if err := publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return SourcePublication{}, err
	}
	return SourcePublication{Receipt: Receipt{ID: id, Revision: next, Outcome: "source_observed"}, InvalidPulls: invalid}, nil
}
