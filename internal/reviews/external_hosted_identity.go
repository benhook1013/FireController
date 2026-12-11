package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

const (
	ExternalHostedIdentityMaxReviewIDs   = 200
	ExternalHostedIdentityMaxReviewBytes = 4096
)

const externalHostedIdentityActor = "service-hosted-observer"

// ExternalHostedIdentityTuple is the original private observer identity.
// Its review IDs are ordered, distinct provider IDs, not finding ordinals.
type ExternalHostedIdentityTuple struct {
	SourceRunID, HeadSHA, ProviderAttemptID string
	ReviewIDs                               []int64
}

func (x ExternalHostedIdentityTuple) Valid() bool {
	if !externalHostedIdentity.MatchString(x.SourceRunID) || !canonicalReviewSHA(x.HeadSHA) ||
		x.ReviewIDs == nil || len(x.ReviewIDs) > ExternalHostedIdentityMaxReviewIDs || !slices.IsSorted(x.ReviewIDs) {
		return false
	}
	if strings.HasPrefix(x.SourceRunID, "publication:") {
		if !externalHostedIdentity.MatchString("publication:"+x.ProviderAttemptID) || len(x.ReviewIDs) == 0 {
			return false
		}
	} else if x.ProviderAttemptID != "" || len(x.ReviewIDs) > 1 {
		return false
	}
	for i, id := range x.ReviewIDs {
		if id <= 0 || i > 0 && x.ReviewIDs[i-1] == id {
			return false
		}
	}
	return true
}

func externalHostedIdentityUnproven() error {
	return core.Fail("external_hosted_identity_unproven", "This external Hosted result has no trusted retained observer identity; it cannot be settled without proven custody.", 409)
}

func writeExternalHostedIdentity(ctx context.Context, tx *sql.Tx, project, snapshot string, revision, eventSequence, repository, pull int64, x ExternalHostedIdentityTuple) error {
	reviewIDs, err := json.Marshal(x.ReviewIDs)
	if !x.Valid() || err != nil || len(reviewIDs) > ExternalHostedIdentityMaxReviewBytes {
		return externalHostedIdentityUnproven()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO review_external_hosted_identities(project_id,run_id,origin_snapshot_id,origin_revision,origin_event_sequence,repository_id,pull_number,source_run_id,head_sha,provider_attempt_id,review_ids_json)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, project, ExternalHostedRunID(project, x.SourceRunID), snapshot, revision, eventSequence, repository, pull, x.SourceRunID, x.HeadSHA, x.ProviderAttemptID, string(reviewIDs))
	return err
}

// ReadExternalHostedIdentity views exactly the immutable origin of the already
// admitted archive run. Older archives remain readable with no settlement proof.
func ReadExternalHostedIdentity(ctx context.Context, tx *sql.Tx, project string, repository, pull int64, run RunSummary) (ExternalHostedIdentityTuple, error) {
	var tuple ExternalHostedIdentityTuple
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT x.source_run_id,x.head_sha,x.provider_attempt_id,
 CASE WHEN typeof(x.review_ids_json)='text' AND length(CAST(x.review_ids_json AS BLOB))<=8192 THEN x.review_ids_json END
 FROM review_external_hosted_identities x
 JOIN review_run_versions v ON v.project_id=x.project_id AND v.id=x.run_id AND v.version_revision=x.origin_revision
 JOIN review_snapshots s ON s.project_id=x.project_id AND s.snapshot_id=x.origin_snapshot_id AND s.revision=x.origin_revision
 WHERE x.project_id=? AND x.run_id=? AND x.repository_id=? AND x.pull_number=? AND x.source_run_id=? AND x.head_sha=?
 AND s.repository_id=x.repository_id AND s.source='github-hosted-observer'
 AND v.source=s.source AND v.source_run_id=x.source_run_id AND v.head_sha=x.head_sha AND v.pull_number=x.pull_number AND v.channel='hosted'
 AND v.version_revision=(SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 AND EXISTS(SELECT 1 FROM events e WHERE e.sequence=x.origin_event_sequence AND e.project_id=s.project_id AND e.resource_id=s.snapshot_id AND e.revision=s.revision
  AND e.event_type='review.observed' AND e.actor_id=?
  AND json_extract(e.payload_json,'$.snapshot_id')=s.snapshot_id
  AND json_extract(e.payload_json,'$.source')='github-hosted-observer' AND json_extract(e.payload_json,'$.pull_number')=x.pull_number
  AND json_type(e.payload_json,'$.native_coverage')='false')`,
		project, run.ID, repository, pull, run.SourceRunID, run.HeadSHA, externalHostedIdentityActor).
		Scan(&tuple.SourceRunID, &tuple.HeadSHA, &tuple.ProviderAttemptID, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ExternalHostedIdentityTuple{}, externalHostedIdentityUnproven()
	}
	if err != nil {
		return ExternalHostedIdentityTuple{}, err
	}
	if !raw.Valid || len(raw.String) > ExternalHostedIdentityMaxReviewBytes || json.Unmarshal([]byte(raw.String), &tuple.ReviewIDs) != nil || !tuple.Valid() {
		return ExternalHostedIdentityTuple{}, externalHostedIdentityUnproven()
	}
	canonical, _ := json.Marshal(tuple.ReviewIDs)
	if string(canonical) != raw.String {
		return ExternalHostedIdentityTuple{}, externalHostedIdentityUnproven()
	}
	return tuple, nil
}
