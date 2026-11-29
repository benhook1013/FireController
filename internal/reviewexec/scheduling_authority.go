package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
)

const schedulingAuthorityBoundEvent = "review.scheduling_authority_bound"

type schedulingAuthorityPayload struct {
	Generation int64 `json:"generation"`
}

func decodeSchedulingAuthorityGeneration(payload sql.NullString, revision int64) (int64, bool) {
	var proof schedulingAuthorityPayload
	if !payload.Valid || len(payload.String) > 4096 || json.Unmarshal([]byte(payload.String), &proof) != nil ||
		proof.Generation < 1 || proof.Generation > revision || encoded(proof) != payload.String {
		return 0, false
	}
	return proof.Generation, true
}

// This journal proves the settings writer retained the same authority tuple.
// It is not a history of credential activation or grant state. Callers still
// verify the original tuple against current live authority.
func schedulingAuthorityContinuity(ctx context.Context, tx *sql.Tx, project, actor string, first, last int64, stableHostedBasis bool) (int64, error) {
	if first < 1 || last < first || last-first > 10000 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `WITH settings AS (
		SELECT resource_id,revision,count(*) AS copies,max(actor_id) AS actor_id,max(sequence) AS sequence,
			max(CASE WHEN typeof(event_type)='text' AND typeof(payload_json)='text' AND length(CAST(payload_json AS BLOB))<=4096 THEN payload_json END) AS body
		FROM events WHERE project_id=? AND resource_id=? AND (event_type='review.scheduling_updated' OR (typeof(event_type)='blob' AND CAST(event_type AS TEXT)='review.scheduling_updated')) AND revision BETWEEN ? AND ?
		GROUP BY resource_id,revision
	)
	SELECT w.resource_id,w.actor_id,w.revision,w.sequence,u.sequence,
		CASE WHEN typeof(w.event_type)='text' AND typeof(w.payload_json)='text' AND length(CAST(w.payload_json AS BLOB))<=4096 THEN w.payload_json END,
		CASE WHEN u.copies=1 AND typeof(u.actor_id)='text' AND u.actor_id=w.actor_id AND u.sequence<w.sequence THEN u.body END
	FROM events w LEFT JOIN settings u ON u.resource_id=w.resource_id AND u.revision=w.revision
	WHERE w.project_id=? AND (w.event_type=? OR (typeof(w.event_type)='blob' AND CAST(w.event_type AS TEXT)=?)) AND w.revision BETWEEN ? AND ?
	ORDER BY w.revision,w.sequence LIMIT 10002`, project, project, first, last, project, schedulingAuthorityBoundEvent, schedulingAuthorityBoundEvent, first, last)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var generation, hostedBasis, seen, previousSequence int64
	for rows.Next() {
		var resource, owner, revision, sequence, settingsSequence any
		var witness, settingsBody sql.NullString
		if err = rows.Scan(&resource, &owner, &revision, &sequence, &settingsSequence, &witness, &settingsBody); err != nil {
			return 0, err
		}
		rev, validRevision := revision.(int64)
		ord, validSequence := sequence.(int64)
		settingsOrd, validSettingsSequence := settingsSequence.(int64)
		if resource != project || owner != actor || !validRevision || !validSequence || !validSettingsSequence || settingsOrd <= previousSequence || settingsOrd >= ord || seen > last-first || rev != first+seen {
			return 0, nil
		}
		value, valid := decodeSchedulingAuthorityGeneration(witness, rev)
		settings, basis, _, validSettings := readSchedulingEventPayload(settingsBody, rev)
		if !valid || !validSettings || seen > 0 && value != generation {
			return 0, nil
		}
		if stableHostedBasis {
			if len(settings.HostedBasis) == 0 || settings.Hosted == nil || !*settings.Hosted || seen > 0 && hostedBasis != basis {
				return 0, nil
			}
			hostedBasis = basis
		}
		generation = value
		previousSequence = ord
		seen++
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	if seen != last-first+1 {
		return 0, nil
	}
	return generation, nil
}

// Backups preserve evidence immutably. A legacy settings event may have no
// witness, but a present witness must pair uniquely with its original event.
func validateSchedulingAuthoritySnapshot(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `WITH witnesses AS (
  SELECT e.*, count(*) OVER (PARTITION BY project_id,resource_id,revision) AS copies
  FROM events e WHERE event_type=? OR (typeof(event_type)='blob' AND CAST(event_type AS TEXT)=?)
 ) SELECT w.project_id,w.actor_id,w.revision, CASE WHEN
  typeof(w.event_type)='text' AND typeof(w.project_id)='text' AND typeof(w.resource_id)='text'
  AND w.resource_id=w.project_id AND typeof(w.actor_id)='text'
  AND typeof(w.sequence)='integer' AND w.sequence>0 AND typeof(w.revision)='integer' AND w.revision>0 AND w.copies=1
  AND typeof(w.payload_json)='text' AND length(CAST(w.payload_json AS BLOB))<=4096
  AND (SELECT count(*) FROM events u WHERE u.project_id=w.project_id AND u.resource_id=w.resource_id
   AND (u.event_type='review.scheduling_updated' OR (typeof(u.event_type)='blob' AND CAST(u.event_type AS TEXT)='review.scheduling_updated')) AND u.revision=w.revision)=1
  AND EXISTS(SELECT 1 FROM events u WHERE u.project_id=w.project_id AND u.resource_id=w.resource_id
   AND u.event_type='review.scheduling_updated' AND u.revision=w.revision AND u.actor_id=w.actor_id AND u.sequence<w.sequence)
  THEN w.payload_json END,
  (SELECT CASE WHEN typeof(u.payload_json)='text' AND length(CAST(u.payload_json AS BLOB))<=4096 THEN u.payload_json END FROM events u
   WHERE u.project_id=w.project_id AND u.resource_id=w.resource_id
   AND u.event_type='review.scheduling_updated' AND u.revision=w.revision LIMIT 1)
  FROM witnesses w`, schedulingAuthorityBoundEvent, schedulingAuthorityBoundEvent)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var project, actor string
		var revision int64
		var witness, settings sql.NullString
		if err = rows.Scan(&project, &actor, &revision, &witness, &settings); err != nil {
			return schedulingUnavailable()
		}
		if _, ok := decodeSchedulingAuthorityGeneration(witness, revision); !ok || !identifier.MatchString(project) || !identifier.MatchString(actor) {
			return schedulingUnavailable()
		}
		if _, _, _, ok := readSchedulingEventPayload(settings, revision); !ok {
			return schedulingUnavailable()
		}
	}
	return rows.Err()
}
