package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/benhook1013/FireController/internal/reviews"
)

const maxExternalRoundMembers = 10

// creditExternalHostedRound counts one explicitly selected, finalized batch.
// The caller owns authentication and settlement in this same writer transaction.
func creditExternalHostedRound(ctx context.Context, tx *sql.Tx, project string, pull int64, batchID string, runIDs []string, accepted int64, at string) error {
	if !roundScope(project, pull, "hosted") || !identifier.MatchString(batchID) || len(runIDs) < 1 || len(runIDs) > maxExternalRoundMembers || accepted < 0 || accepted > 100 || !roundTime(at) {
		return invalid()
	}
	ids := slices.Clone(runIDs)
	slices.Sort(ids)
	for i, id := range ids {
		if !identifier.MatchString(id) || i > 0 && ids[i-1] == id {
			return invalid()
		}
	}
	var oldProject, oldAt string
	var oldPull, oldAccepted int64
	err := tx.QueryRowContext(ctx, `SELECT project_id,pull_number,accepted,completed_at FROM review_round_external_credits WHERE batch_id=?`, batchID).Scan(&oldProject, &oldPull, &oldAccepted, &oldAt)
	if err == nil {
		if oldProject != project || oldPull != pull || oldAccepted != accepted || oldAt != at {
			return externalRoundConflict()
		}
		members, readErr := externalRoundMembers(ctx, tx, project, batchID)
		if readErr != nil {
			return readErr
		}
		if !slices.Equal(members, ids) {
			return externalRoundConflict()
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	c, err := readRoundRecord(ctx, tx, project, pull, "hosted")
	if err != nil {
		return err
	}
	if !c.Configured {
		return roundDenied("review_round_unconfigured", "Configure additional Hosted rounds before counting an external batch.")
	}
	if err = checkRoundOpen(c.RoundControl); err != nil {
		return err
	}
	if _, err = readRoundGrant(ctx, tx, project, pull, "hosted", c.grantRevision, c.Epoch); err != nil {
		return err
	}
	var busy bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND pull_number=? AND channel='hosted' AND state IN ('preparing','posting','active','uncertain'))
 OR EXISTS(SELECT 1 FROM projects p JOIN review_execution_reservations r ON r.repository_id=p.github_repository_id WHERE p.id=? AND r.pull_number=? AND r.action_class='hosted')`, project, pull, project, pull).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return roundDenied("review_round_inflight", "Finish the Hosted work already underway before counting an external batch.")
	}
	queued, adjudication, err := roundOccupancyStages(ctx, tx, c, "")
	if err != nil {
		return err
	}
	if !c.cumulative {
		adjudication, err = roundUnfinalizedOccupancy(ctx, tx, c, "")
		if err != nil {
			return err
		}
	}
	if adjudication != 0 {
		return roundDenied("review_round_inflight", "Finalize the earlier native Hosted result before counting an external batch.")
	}
	used, err := roundCompletionCount(ctx, tx, project, pull, "hosted", c.Epoch)
	if err != nil {
		return err
	}
	if used != c.Used {
		return roundUnavailable()
	}
	if !roundHasCapacity(c.RoundControl, queued) {
		return roundDenied("review_round_capacity", "The remaining Hosted rounds are reserved by queued work.")
	}
	for _, id := range ids {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_round_external_members WHERE project_id=? AND run_id=?)`, project, id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return externalRoundConflict()
		}
	}
	if err = validateExternalRoundAccepted(ctx, tx, project, pull, ids, accepted); err != nil {
		return err
	}
	if err = validateExternalRoundProviderIDs(ctx, tx, project, pull, ids); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_round_external_credits(batch_id,project_id,pull_number,channel,epoch,revision,ordinal,accepted,completed_at) VALUES(?,?,?,'hosted',?,?,?,?,?)`, batchID, project, pull, c.Epoch, c.Revision, used+1, accepted, at); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = tx.ExecContext(ctx, `INSERT INTO review_round_external_members(project_id,run_id,batch_id) VALUES(?,?,?)`, project, id, batchID); err != nil {
			return err
		}
	}
	return writeRoundCompletionProgress(ctx, tx, &c, accepted, at)
}

// The observer can retain another publication for edited provider content.
// A credited round binds the provider reviews, not just the publication.
func validateExternalRoundProviderIDs(ctx context.Context, tx *sql.Tx, project string, pull int64, ids []string) error {
	var repository int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return err
	}
	selected := make(map[int64]struct{})
	for _, id := range ids {
		run := reviews.RunSummary{ID: id}
		if err := tx.QueryRowContext(ctx, `SELECT source_run_id,head_sha FROM review_run_versions
			WHERE project_id=? AND id=? ORDER BY version_revision DESC LIMIT 1`, project, id).Scan(&run.SourceRunID, &run.HeadSHA); err != nil {
			return err
		}
		identity, err := reviews.ReadExternalHostedIdentity(ctx, tx, project, repository, pull, run)
		if err != nil {
			return err
		}
		for _, n := range identity.ReviewIDs {
			if _, exists := selected[n]; exists {
				return externalRoundConflict()
			}
			selected[n] = struct{}{}
		}
	}
	if len(selected) == 0 {
		return nil
	}

	// Bound independent, indexed historical member reads. The canonical
	// observer identities outlive their run body; compare across all epochs.
	const maxPriorMembers = 256
	rows, err := tx.QueryContext(ctx, `SELECT m.run_id,
		 CASE WHEN x.repository_id=? AND x.pull_number=? THEN x.source_run_id END,
		 x.head_sha,x.provider_attempt_id,
		 CASE WHEN typeof(x.review_ids_json)='text' AND octet_length(x.review_ids_json)<=8192 THEN x.review_ids_json END
		 FROM review_round_external_credits c
		 CROSS JOIN review_round_external_members m INDEXED BY review_round_external_members_batch ON m.batch_id=c.batch_id
		 LEFT JOIN review_external_hosted_identities x ON x.project_id=m.project_id AND x.run_id=m.run_id AND m.project_id=c.project_id
		 WHERE c.project_id=? AND c.pull_number=? AND c.channel='hosted' LIMIT ?`,
		repository, pull, project, pull, maxPriorMembers+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for count := 0; rows.Next(); count++ {
		if count == maxPriorMembers {
			return roundUnavailable()
		}
		var id string
		var source, head, attempt, raw sql.NullString
		if err := rows.Scan(&id, &source, &head, &attempt, &raw); err != nil {
			return err
		}
		prior := reviews.ExternalHostedIdentityTuple{SourceRunID: source.String, HeadSHA: head.String, ProviderAttemptID: attempt.String}
		if !source.Valid || !head.Valid || !attempt.Valid || !raw.Valid ||
			len(raw.String) > reviews.ExternalHostedIdentityMaxReviewBytes ||
			json.Unmarshal([]byte(raw.String), &prior.ReviewIDs) != nil || !prior.Valid() ||
			reviews.ExternalHostedRunID(project, source.String) != id {
			return roundUnavailable()
		}
		canonical, _ := json.Marshal(prior.ReviewIDs)
		if string(canonical) != raw.String {
			return roundUnavailable()
		}
		for _, n := range prior.ReviewIDs {
			if _, exists := selected[n]; exists {
				return externalRoundConflict()
			}
		}
	}
	return rows.Err()
}

func externalRoundConflict() error {
	return roundDenied("review_round_external_conflict", "This external Hosted batch or one of its runs has already been counted.")
}

func roundCompletionCount(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string, epoch int64) (int64, error) {
	var count int64
	const native = `SELECT count(*) FROM review_round_completions WHERE project_id=? AND pull_number=? AND channel=? AND epoch=?`
	if channel != "hosted" {
		err := q.QueryRowContext(ctx, native, project, pull, channel, epoch).Scan(&count)
		return count, err
	}
	err := q.QueryRowContext(ctx, `SELECT (`+native+`) + (SELECT count(*) FROM review_round_external_credits WHERE project_id=? AND pull_number=? AND channel='hosted' AND epoch=?)`, project, pull, channel, epoch, project, pull, epoch).Scan(&count)
	return count, err
}

func externalRoundMembers(ctx context.Context, q EvidenceQuery, project, batchID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT project_id,run_id FROM review_round_external_members WHERE batch_id=? ORDER BY run_id LIMIT ?`, batchID, maxExternalRoundMembers+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var owner, id string
		if err = rows.Scan(&owner, &id); err != nil {
			return nil, err
		}
		if owner != project || !identifier.MatchString(id) {
			return nil, roundUnavailable()
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) < 1 || len(ids) > maxExternalRoundMembers {
		return nil, roundUnavailable()
	}
	return ids, nil
}

func validateExternalRoundAccepted(ctx context.Context, q EvidenceQuery, project string, pull int64, ids []string, accepted int64) error {
	var repository, sum int64
	for _, id := range ids {
		proof, err := reviews.ReadExternalHostedFinalizedRunProof(ctx, q, project, pull, id)
		if err != nil {
			return err
		}
		if repository != 0 && repository != proof.RepositoryID || proof.Accepted < 0 || proof.Accepted > 100-sum {
			return roundUnavailable()
		}
		repository = proof.RepositoryID
		sum += proof.Accepted
	}
	if sum != accepted {
		return roundUnavailable()
	}
	return nil
}

// A native alias found after external settlement can still finalize its own
// evidence, but the underlying provider result cannot earn another round.
func hasCreditedNativeHostedAlias(ctx context.Context, q EvidenceQuery, project string, pull int64, hosted *HostedEvidenceMetadata) (bool, error) {
	source := nativeHostedExternalSourceID(hosted)
	if source == "" {
		return false, nil
	}
	var owner string
	var number int64
	err := q.QueryRowContext(ctx, `SELECT c.project_id,c.pull_number FROM review_round_external_members m JOIN review_round_external_credits c USING(batch_id) WHERE m.project_id=? AND m.run_id=?`, project, reviews.ExternalHostedRunID(project, source)).Scan(&owner, &number)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != project || number != pull {
		return false, roundUnavailable()
	}
	return true, nil
}
