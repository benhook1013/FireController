package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/publicsite"
)

// NativeAdjudication projects authoritative ledger state inside its caller's
// serialized transaction. It cannot replace captured finding text or PR facts.
type NativeAdjudication struct {
	SourceRunID   string
	Finalized     bool
	UsablePartial bool
	FrozenCounts  *NativeCounts
	Findings      []NativeFindingUpdate
}

type NativeCounts struct{ Found, Accepted, Routed int64 }

type NativeFindingUpdate struct {
	OperationalProof                                               *OperationalProof `json:"operational_proof,omitempty"`
	Route                                                          *FindingRoute
	SourceFindingID, Disposition, DecisionReason, Actor, DecidedAt string
	FixSHA, ProofNote, ResolvedAt                                  string
}

// NativeFixCorrection pins the commit proof being retired from the current
// native finding. It is supplied only by the trusted ledger correction path.
type NativeFixCorrection struct {
	SourceFindingID, PreviousSHA, PreviousNote, PreviousResolvedAt string
}

func (permit NativeFixCorrection) matches(before, next NativeFindingUpdate) bool {
	return before.SourceFindingID == permit.SourceFindingID &&
		before.Disposition == "accepted" && before.Route == nil && before.OperationalProof == nil &&
		before.FixSHA == permit.PreviousSHA && len(before.FixSHA) == 40 && strings.ToLower(before.FixSHA) == before.FixSHA && validSHA(before.FixSHA) &&
		before.ProofNote == permit.PreviousNote && strings.TrimSpace(before.ProofNote) != "" && nativeAdjudicationText(before.ProofNote, 2048, true) &&
		before.ResolvedAt == permit.PreviousResolvedAt && nativeAdjudicationTime(before.ResolvedAt) &&
		next.Disposition == "rejected" && next.Route == nil && next.OperationalProof == nil &&
		next.FixSHA == "" && next.ProofNote == "" && next.ResolvedAt == ""
}

func nativeAdjudicationConflict() error {
	return core.Fail("observation_conflict", "Native adjudication cannot replace source identity, finalized counts or retained proof.", 409)
}

func nativeAdjudicationText(value string, maximum int, required bool) bool {
	return validText(value, maximum, required) && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r'
	}) < 0
}

func nativeAdjudicationTime(value string) bool {
	parsed, err := parseTimestamp(value, true)
	return err == nil && !parsed.IsZero()
}

func validateNativeAdjudication(input NativeAdjudication) (map[string]NativeFindingUpdate, NativeCounts, int64, error) {
	if !nativeAdjudicationText(input.SourceRunID, 256, true) || len(input.Findings) > maxRunFindings || input.Finalized != (input.FrozenCounts != nil) {
		return nil, NativeCounts{}, 0, validationError("Use one bounded native source run and explicit adjudication state.")
	}
	updates := make(map[string]NativeFindingUpdate, len(input.Findings))
	counts := NativeCounts{Found: int64(len(input.Findings))}
	var fixed int64
	for _, finding := range input.Findings {
		if !nativeAdjudicationText(finding.SourceFindingID, 256, true) || !oneOf(finding.Disposition, "unadjudicated", "accepted", "routed", "rejected") || !nativeAdjudicationText(finding.DecisionReason, 2048, false) || !nativeAdjudicationText(finding.Actor, 128, false) || !nativeAdjudicationText(finding.ProofNote, 2048, false) {
			return nil, counts, 0, validationError("Use valid native finding identities, decisions and bounded proof.")
		}
		if finding.Disposition == "routed" && !validFindingRoute(finding.Route, 0, true) || finding.Disposition != "routed" && finding.Route != nil {
			return nil, counts, 0, validationError("Native routed findings require their active receiving route.")
		}
		if _, duplicate := updates[finding.SourceFindingID]; duplicate {
			return nil, counts, 0, validationError("Native finding identities must be unique.")
		}
		if finding.Disposition == "unadjudicated" {
			if input.Finalized || finding.DecisionReason != "" || finding.Actor != "" || finding.DecidedAt != "" || finding.FixSHA != "" || finding.ProofNote != "" || finding.ResolvedAt != "" {
				return nil, counts, 0, validationError("Undecided native findings cannot carry decisions or proof.")
			}
		} else if strings.TrimSpace(finding.DecisionReason) == "" || strings.TrimSpace(finding.Actor) == "" || !nativeAdjudicationTime(finding.DecidedAt) {
			return nil, counts, 0, validationError("Native decisions require a reason, actor and timestamp.")
		}
		if finding.OperationalProof != nil {
			if finding.Disposition != "accepted" || finding.FixSHA != "" || finding.ProofNote != "" || finding.ResolvedAt != "" || !ValidOperationalProof(finding.OperationalProof) {
				return nil, counts, 0, validationError("Native operational proof requires an accepted finding and valid exclusive operational evidence.")
			}
			fixed++
		} else if finding.FixSHA == "" {
			if finding.ProofNote != "" || finding.ResolvedAt != "" {
				return nil, counts, 0, validationError("Native proof requires its exact fix SHA.")
			}
		} else if finding.Disposition != "accepted" || len(finding.FixSHA) != 40 || strings.ToLower(finding.FixSHA) != finding.FixSHA || !validSHA(finding.FixSHA) || strings.TrimSpace(finding.ProofNote) == "" || !nativeAdjudicationTime(finding.ResolvedAt) {
			return nil, counts, 0, validationError("Native proof requires an accepted finding, full lowercase fix SHA, note and timestamp.")
		} else {
			fixed++
		}
		if finding.Disposition == "accepted" {
			counts.Accepted++
		} else if finding.Disposition == "routed" {
			counts.Routed++
		}
		updates[finding.SourceFindingID] = finding
	}
	if frozen := input.FrozenCounts; frozen != nil && (frozen.Found != counts.Found || frozen.Accepted < 0 || frozen.Routed < 0 || frozen.Accepted > frozen.Found-frozen.Routed) {
		return nil, counts, 0, validationError("Native frozen counts must match the immutable finding count and supported dispositions.")
	}
	return updates, counts, fixed, nil
}

// UpdateNativeAdjudication updates only an already projected native run. The
// caller owns authorization and ledger revisions in this same transaction.
// Missing projections and exact unchanged state produce no snapshot or event.
func UpdateNativeAdjudication(ctx context.Context, tx *sql.Tx, scope core.Scope, input NativeAdjudication) (Receipt, bool, error) {
	return updateSourceAdjudication(ctx, tx, scope, nativeSource, input)
}

// UpdateNativeAdjudicationCorrection projects one audited commit-fix correction
// on an already finalized native run. Trusted callers own authorization, the
// ledger transition and audit, and must roll back the transaction on error.
// An absent current projection of the specified run produces no write.
func UpdateNativeAdjudicationCorrection(ctx context.Context, tx *sql.Tx, scope core.Scope, input NativeAdjudication, permit NativeFixCorrection) (Receipt, bool, error) {
	return updateSourceAdjudicationWithCorrection(ctx, tx, scope, nativeSource, input, &permit)
}

// updateSourceAdjudication preserves one history/projection implementation for
// trusted native evidence and explicitly worker-reported independent reviews.
func updateSourceAdjudication(ctx context.Context, tx *sql.Tx, scope core.Scope, source string, input NativeAdjudication) (Receipt, bool, error) {
	return updateSourceAdjudicationWithCorrection(ctx, tx, scope, source, input, nil)
}

func updateSourceAdjudicationWithCorrection(ctx context.Context, tx *sql.Tx, scope core.Scope, source string, input NativeAdjudication, permit *NativeFixCorrection) (Receipt, bool, error) {
	updates, decisions, fixed, err := validateNativeAdjudication(input)
	if err != nil {
		return Receipt{}, false, err
	}
	var revision, repositoryID, number, found, accepted, routed, oldFixed int64
	var previous, observed, runID, outcome string
	var finalized, complete bool
	err = tx.QueryRowContext(ctx, `SELECT w.revision,w.snapshot_id,s.repository_id,s.observed_at,r.pull_number,r.id,r.found,r.accepted,r.routed,r.finalized,r.fixed,r.complete,r.outcome
		FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id
		JOIN review_runs r ON r.project_id=w.project_id AND r.snapshot_id=w.snapshot_id
		WHERE w.project_id=? AND r.source=? AND r.source_run_id=?`, scope.ProjectID, source, input.SourceRunID).Scan(&revision, &previous, &repositoryID, &observed, &number, &runID, &found, &accepted, &routed, &finalized, &oldFixed, &complete, &outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	if permit != nil && (source != nativeSource || !finalized || !input.Finalized) {
		return Receipt{}, false, nativeAdjudicationConflict()
	}
	current := Receipt{ID: previous, Revision: revision, Outcome: "observed"}
	rows, err := tx.QueryContext(ctx, `SELECT source_finding_id,disposition,decision_reason,actor,decided_at,fix_sha,proof_note,resolved_at,route_json,operational_proof_json FROM review_findings WHERE project_id=? AND snapshot_id=? AND run_id=? ORDER BY position`, scope.ProjectID, previous, runID)
	if err != nil {
		return Receipt{}, false, err
	}
	ordered := make([]NativeFindingUpdate, 0, len(input.Findings))
	changed := finalized != input.Finalized || oldFixed != fixed
	usedPermit := false
	for rows.Next() {
		var before NativeFindingUpdate
		var routeJSON, operationalProofJSON string
		if err = rows.Scan(&before.SourceFindingID, &before.Disposition, &before.DecisionReason, &before.Actor, &before.DecidedAt, &before.FixSHA, &before.ProofNote, &before.ResolvedAt, &routeJSON, &operationalProofJSON); err != nil {
			break
		}
		before.OperationalProof, err = decodeOperationalProof(operationalProofJSON, before.Disposition, before.FixSHA, before.ProofNote, before.ResolvedAt)
		if err != nil {
			break
		}
		before.Route, err = decodeFindingRoute(routeJSON, number)
		if err != nil {
			break
		}
		next, exists := updates[before.SourceFindingID]
		if !exists || len(ordered) >= maxRunFindings {
			err = nativeAdjudicationConflict()
			break
		}
		correcting := permit != nil && before.SourceFindingID == permit.SourceFindingID
		if correcting {
			if usedPermit || !permit.matches(before, next) {
				err = nativeAdjudicationConflict()
				break
			}
			usedPermit = true
		}
		if (!correcting && before.FixSHA != "" && (next.Disposition != "accepted" || next.FixSHA == "")) ||
			(before.OperationalProof != nil && (next.Disposition != "accepted" || next.OperationalProof == nil)) {
			err = nativeAdjudicationConflict()
			break
		}
		if before.Route != nil && before.Route.FixSHA != "" && (next.Route == nil || next.Route.ID != before.Route.ID || next.Route.TargetPullNumber != before.Route.TargetPullNumber || next.Route.Disposition != "accepted" || next.Route.FixSHA == "") {
			err = nativeAdjudicationConflict()
			break
		}
		if next.Route != nil && !validFindingRoute(next.Route, number, true) {
			err = nativeAdjudicationConflict()
			break
		}
		different := !reflect.DeepEqual(before, next)
		// An audited correction covers the selected transition only.
		if permit != nil && !correcting && different {
			err = nativeAdjudicationConflict()
			break
		}
		changed = changed || different
		ordered = append(ordered, next)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return Receipt{}, false, err
	}
	if (permit != nil && !usedPermit) || len(ordered) != len(input.Findings) || found < int64(len(ordered)) {
		return Receipt{}, false, nativeAdjudicationConflict()
	}
	if finalized {
		if !input.Finalized || *input.FrozenCounts != (NativeCounts{Found: found, Accepted: accepted, Routed: routed}) {
			return Receipt{}, false, nativeAdjudicationConflict()
		}
	} else if input.Finalized {
		partial := input.UsablePartial && source == "native-executor" && !complete && outcome == "failed"
		if (!complete || outcome != "completed") && !partial || found != decisions.Found || *input.FrozenCounts != decisions {
			return Receipt{}, false, nativeAdjudicationConflict()
		}
		accepted, routed = decisions.Accepted, decisions.Routed
	} else {
		changed = changed || accepted != decisions.Accepted || routed != decisions.Routed
		accepted, routed = decisions.Accepted, decisions.Routed
	}
	if !changed {
		return current, false, nil
	}
	if revision == math.MaxInt64 {
		return Receipt{}, false, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", 409)
	}
	input.Findings = ordered
	digest := sha256.Sum256([]byte(previous + "\x00" + mustJSON(input)))
	id := core.NewID("review_snapshot")
	next := revision + 1
	recordedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err = preflightNativeAdjudicationDetail(ctx, tx, scope.ProjectID, previous, runID, snapshotMeta{ProjectID: scope.ProjectID, Revision: next, SnapshotID: id, Source: source, ObservedAt: observed, RecordedAt: recordedAt}, updates, accepted, routed, input.Finalized, fixed); err != nil {
		return Receipt{}, false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, repositoryID, source, observed, recordedAt, hex.EncodeToString(digest[:])); err != nil {
		return Receipt{}, false, err
	}
	write := newHistorySnapshotWrite(scope.ProjectID, next)
	detail, err := readRunDetail(ctx, tx, snapshotMeta{ProjectID: scope.ProjectID, SnapshotID: previous}, runID)
	if err != nil {
		return Receipt{}, false, err
	}
	findings := make([]Finding, len(detail.Findings))
	for i, finding := range detail.Findings {
		findings[i] = finding.Finding
	}
	run := RunInput{SourceRunID: detail.Run.SourceRunID, Channel: detail.Run.Channel, HeadSHA: detail.Run.HeadSHA, Reviewer: detail.Run.Reviewer, Scope: detail.Run.Scope, Outcome: detail.Run.Outcome, Attributable: detail.Run.Attributable, Complete: detail.Run.Complete, StartedAt: detail.Run.StartedAt, FinishedAt: detail.Run.FinishedAt, Found: found, Accepted: accepted, Routed: routed, Finalized: input.Finalized, CoverageLimits: detail.Run.CoverageLimits, Findings: findings}
	for i := range run.Findings {
		finding := &run.Findings[i]
		update := updates[finding.SourceFindingID]
		finding.Disposition, finding.DecisionReason, finding.Actor, finding.DecidedAt = update.Disposition, update.DecisionReason, update.Actor, update.DecidedAt
		finding.OperationalProof = update.OperationalProof
		finding.FixSHA, finding.ProofNote, finding.ResolvedAt, finding.Route = update.FixSHA, update.ProofNote, update.ResolvedAt, update.Route
	}
	var order int
	if err = tx.QueryRowContext(ctx, "SELECT run_order FROM review_runs WHERE project_id=? AND snapshot_id=? AND id=?", scope.ProjectID, previous, runID).Scan(&order); err != nil {
		return Receipt{}, false, err
	}
	if err = write.run(ctx, tx, source, number, order, run); err != nil {
		return Receipt{}, false, err
	}
	if err = checkNativeRunDetail(ctx, tx, scope.ProjectID, id, runID); err != nil {
		return Receipt{}, false, err
	}
	body, position, err := retainedPullBody(ctx, tx, scope.ProjectID, previous, number)
	if err != nil {
		return Receipt{}, false, err
	}
	totals, err := write.prospectiveTotals(ctx, tx, number)
	if err != nil {
		return Receipt{}, false, err
	}
	// Updating a subagent report does not change the Delivery observation.
	if err = rebuildCurrentSummary(ctx, tx, write, id, number, position, body, totals, source == subagentSource); err != nil {
		return Receipt{}, false, err
	}
	if err = write.applyCurrent(ctx, tx, id, revision); err != nil {
		return Receipt{}, false, err
	}
	if err = core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "pull_number": number, "source": source}); err != nil {
		return Receipt{}, false, err
	}
	if err = publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return Receipt{}, false, err
	}
	return Receipt{ID: id, Revision: next, Outcome: "observed"}, true, nil
}

// OperationalProof attests an external remediation without identifying a code commit.
type OperationalProof struct {
	Digest     string `json:"digest"`
	Note       string `json:"note"`
	ActorID    string `json:"actor_id"`
	RecordedAt string `json:"recorded_at"`
}

// ValidOperationalProof checks the durable proof's shape and note integrity.
func ValidOperationalProof(p *OperationalProof) bool {
	if p == nil {
		return false
	}
	digest := sha256.Sum256([]byte(p.Note))
	return p.Digest == hex.EncodeToString(digest[:]) && nativeAdjudicationText(p.Note, 2048, true) && nativeAdjudicationText(p.ActorID, 128, true) && nativeAdjudicationTime(p.RecordedAt)
}

func decodeOperationalProof(raw, disposition, sha, note, at string) (*OperationalProof, error) {
	var p *OperationalProof
	if err := strictStoredJSON(raw, &p); err != nil {
		return nil, err
	}
	if p != nil && (disposition != "accepted" || sha != "" || note != "" || at != "" || !ValidOperationalProof(p)) {
		return nil, core.Fail("storage_unavailable", "Stored operational proof is invalid.", 500)
	}
	return p, nil
}

// ValidateOperationalProofHistory checks retained proof bodies without a provider read.
func ValidateOperationalProofHistory(ctx context.Context, q HistoryQuery) error {
	rows, err := q.QueryContext(ctx, `SELECT CASE WHEN length(CAST(operational_proof_json AS BLOB))<=16384 THEN operational_proof_json END,disposition,fix_sha,proof_note,resolved_at FROM review_finding_versions WHERE operational_proof_json != 'null'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.NullString
		var disposition, sha, note, at string
		if err := rows.Scan(&raw, &disposition, &sha, &note, &at); err != nil {
			return err
		}
		if !raw.Valid {
			return core.Fail("storage_unavailable", "Stored operational proof is invalid.", 500)
		}
		proof, err := decodeOperationalProof(raw.String, disposition, sha, note, at)
		if err != nil {
			return err
		}
		if proof == nil {
			return core.Fail("storage_unavailable", "Stored operational proof must use its canonical absent value.", 500)
		}
	}
	return rows.Err()
}
