package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
)

// ValidateRoundSnapshot checks the retained acceptance graph, native completion
// authority and derived progress. It is maintenance validation, not a per-read
// scan or a defense against coherent rewriting of every authoritative row.
func ValidateRoundSnapshot(ctx context.Context, q EvidenceQuery) error {
	var version int
	if err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:review_rounds'`).Scan(&version); err != nil {
		return err
	}
	if version < 1 || version > roundSchemaVersion {
		return roundUnavailable()
	}
	if err := validateRoundPhysicalVersion(ctx, q, version); err != nil {
		return err
	}
	queries := []string{
		`SELECT EXISTS(SELECT 1 FROM review_round_changes h LEFT JOIN review_round_controls c USING(project_id,pull_number,channel) WHERE c.project_id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM review_round_operation_bindings b LEFT JOIN review_operations o ON o.id=b.operation_id LEFT JOIN review_round_controls c ON c.project_id=b.project_id AND c.pull_number=b.pull_number AND c.channel=b.channel LEFT JOIN review_round_changes g ON g.project_id=b.project_id AND g.pull_number=b.pull_number AND g.channel=b.channel AND g.revision=b.grant_revision AND g.epoch=b.epoch WHERE o.id IS NULL OR c.project_id IS NULL OR o.project_id!=b.project_id OR o.pull_number!=b.pull_number OR o.channel!=b.channel OR g.action IS NULL OR g.action!='grant')`,
		`SELECT EXISTS(SELECT 1 FROM review_round_completions c LEFT JOIN review_round_operation_bindings b ON b.operation_id=c.operation_id WHERE b.operation_id IS NULL OR b.project_id!=c.project_id OR b.pull_number!=c.pull_number OR b.channel!=c.channel OR b.epoch!=c.epoch)`,
	}
	if version >= 6 {
		// Legacy observer runs may have no identity; credited runs need one
		// to preserve the scope and future provider-overlap checks.
		var haveMembers bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_round_external_members)`).Scan(&haveMembers); err != nil {
			return err
		}
		if haveMembers {
			queries = append(queries, `SELECT EXISTS(
 SELECT 1 FROM review_round_external_members m
 JOIN review_round_external_credits c ON c.batch_id=m.batch_id
 JOIN projects p ON p.id=c.project_id
 LEFT JOIN review_external_hosted_identities x ON x.project_id=m.project_id AND x.run_id=m.run_id
  AND x.repository_id=p.github_repository_id AND x.pull_number=c.pull_number
 WHERE x.run_id IS NULL)`,
				// Only credited members participate. Use the same project,
				// repository and pull scope over all epochs as live counting.
				`SELECT EXISTS(
 SELECT 1 FROM review_round_external_members m
 JOIN review_round_external_credits c ON c.batch_id=m.batch_id
 JOIN review_external_hosted_identities x ON x.project_id=m.project_id AND x.run_id=m.run_id
 CROSS JOIN json_each(CASE WHEN typeof(x.review_ids_json)='text' AND octet_length(x.review_ids_json)<=8192
                          AND json_valid(x.review_ids_json) THEN x.review_ids_json ELSE '[null]' END) r
 GROUP BY c.project_id,x.repository_id,c.pull_number,r.value
 HAVING min(r.type='integer')=0 OR count(*)>1)`)
		}
		queries = append(queries,
			`SELECT EXISTS(SELECT 1 FROM review_round_external_credits x LEFT JOIN review_round_controls c USING(project_id,pull_number,channel) LEFT JOIN review_round_changes h ON h.project_id=x.project_id AND h.pull_number=x.pull_number AND h.channel=x.channel AND h.revision=x.revision AND h.epoch=x.epoch WHERE c.project_id IS NULL OR c.epoch<x.epoch OR h.project_id IS NULL OR h.action='close')`,
			`SELECT EXISTS(SELECT 1 FROM review_round_external_members m LEFT JOIN review_round_external_credits x USING(batch_id) WHERE x.batch_id IS NULL OR x.project_id!=m.project_id)`,
			`SELECT EXISTS(SELECT 1 FROM review_round_external_credits x JOIN review_round_completions n USING(project_id,pull_number,channel,epoch,ordinal))`,
		)
	}
	for _, query := range queries {
		var bad bool
		if err := q.QueryRowContext(ctx, query).Scan(&bad); err != nil {
			return err
		}
		if bad {
			return roundUnavailable()
		}
	}
	if version >= 6 {
		if err := validateExternalRoundSettlementEvents(ctx, q); err != nil {
			return err
		}
	}
	project, channel := "", ""
	var pull int64
	for {
		rows, err := q.QueryContext(ctx, `SELECT project_id,pull_number,channel FROM review_round_controls WHERE (project_id,pull_number,channel)>(?,?,?) ORDER BY project_id,pull_number,channel LIMIT 64`, project, pull, channel)
		if err != nil {
			return err
		}
		type scope struct {
			project, channel string
			pull             int64
		}
		page := []scope{}
		for rows.Next() {
			var v scope
			if err = rows.Scan(&v.project, &v.pull, &v.channel); err != nil {
				break
			}
			page = append(page, v)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, v := range page {
			if err := validateRoundHistory(ctx, q, v.project, v.pull, v.channel, version); err != nil {
				return err
			}
			project, pull, channel = v.project, v.pull, v.channel
		}
		if len(page) < 64 {
			break
		}
	}
	if err := validateRoundBindings(ctx, q, version); err != nil {
		return err
	}
	return validateRoundAdoptions(ctx, q)
}

// External credit and its settlement audit event commit together. Validate
// the exact member set from that event, never a reconstruction from today's
// repository. Scan a credited project's event range once, not once per
// credit. The grouped intermediate has at most one row per credited batch.
const externalRoundSettlementEventProofSQL = `WITH matched AS MATERIALIZED (
	SELECT c.batch_id, count(*) AS copies, min(
		CASE WHEN e.revision=1 AND json_type(e.body,'$')='object'
		AND (SELECT count(*) FROM json_each(e.body))=3
		AND json_type(e.body,'$.pull_number')='integer' AND json_extract(e.body,'$.pull_number')=c.pull_number
		AND json_type(e.body,'$.round_counted')='true'
		AND json_type(e.body,'$.run_ids')='array'
		AND json_array_length(e.body,'$.run_ids') BETWEEN 1 AND ?2
		AND json_array_length(e.body,'$.run_ids')=(
			SELECT count(*) FROM review_round_external_members m INDEXED BY review_round_external_members_batch
			WHERE m.batch_id=c.batch_id AND m.project_id=c.project_id)
		AND json_array_length(e.body,'$.run_ids')=(
			SELECT count(DISTINCT j.value) FROM json_each(e.body,'$.run_ids') j
			WHERE j.type='text' AND EXISTS(
				SELECT 1 FROM review_round_external_members m
				WHERE m.project_id=c.project_id AND m.run_id=j.value AND m.batch_id=c.batch_id))
		THEN 1 ELSE 0 END) AS valid
	FROM (
		SELECT project_id,resource_id,revision,
		 CASE WHEN typeof(payload_json)='text' AND octet_length(payload_json)<=?3
		      THEN CASE WHEN json_valid(payload_json) THEN payload_json ELSE '{}' END
		      ELSE '{}' END AS body
		FROM events INDEXED BY events_project_sequence
		WHERE project_id=?1 AND event_type='reviews.external_hosted_settled'
	) e CROSS JOIN review_round_external_credits c ON c.batch_id=e.resource_id AND c.project_id=e.project_id
	GROUP BY c.batch_id
)
SELECT EXISTS(
	SELECT 1 FROM review_round_external_credits c LEFT JOIN matched m ON m.batch_id=c.batch_id
	WHERE c.project_id=?1 AND (m.batch_id IS NULL OR m.copies<>1 OR m.valid<>1)
)`

func validateExternalRoundSettlementEvents(ctx context.Context, q EvidenceQuery) error {
	var after string
	for {
		var project string
		err := q.QueryRowContext(ctx, `SELECT project_id FROM review_round_external_credits
			WHERE project_id>? ORDER BY project_id LIMIT 1`, after).Scan(&project)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var invalid bool
		// The stored TEXT byte count can double in a UTF-16 image.
		if err := q.QueryRowContext(ctx, externalRoundSettlementEventProofSQL, project, maxExternalRoundMembers, 2*core.MaxEventPayloadBytes).Scan(&invalid); err != nil {
			return err
		}
		if invalid {
			return roundUnavailable()
		}
		after = project
	}
}

// Physical validation precedes keyset traversal: SQLite TEXT affinity alone
// permits BLOB keys that cannot be resumed using a scanned Go string cursor.
func validateRoundPhysical(ctx context.Context, q EvidenceQuery) error {
	return validateRoundPhysicalVersion(ctx, q, roundSchemaVersion)
}
func validateRoundPhysicalVersion(ctx context.Context, q EvidenceQuery, version int) error {
	expected := map[string]string{}
	definitions := RoundSchemaSQL()
	if version == 1 {
		definitions = RoundSchemaV1SQL()
	} else if version == 2 {
		definitions = RoundSchemaV2SQL()
	} else if version == 3 {
		definitions = RoundSchemaV3SQL()
	} else if version == 4 {
		definitions = RoundSchemaV4SQL()
	} else if version == 5 {
		definitions = RoundSchemaV5SQL()
	}
	for _, statement := range definitions {
		fields := strings.Fields(statement)
		if len(fields) < 3 {
			return roundUnavailable()
		}
		name := strings.Split(fields[2], "(")[0]
		expected[name] = strings.TrimSuffix(strings.TrimSpace(statement), ";")
	}
	rows, err := q.QueryContext(ctx, `SELECT CASE WHEN length(name)<=128 THEN name END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE (tbl_name IN ('review_round_controls','review_round_changes','review_round_operation_bindings','review_round_completions','review_round_external_credits','review_round_external_members') AND (type='table' OR sql IS NOT NULL)) OR name='review_round_operations_scope' LIMIT ?`, len(expected)+1)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var name, definition string
		if err = rows.Scan(&name, &definition); err != nil {
			break
		}
		want, ok := expected[name]
		if !ok || seen[name] || want != strings.TrimSuffix(strings.TrimSpace(definition), ";") {
			err = roundUnavailable()
			break
		}
		seen[name] = true
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if len(seen) != len(expected) {
		return roundUnavailable()
	}
	type roundTable struct{ name, integers, text string }
	tables := []roundTable{
		{"review_round_controls", "pull_number revision epoch grant_revision closed minimum maximum taper used dry tapered", "project_id actor_id created_at updated_at channel"},
		{"review_round_changes", "pull_number revision epoch", "project_id channel action body_json worker_id"},
		{"review_round_operation_bindings", "pull_number epoch grant_revision", "operation_id project_id channel"},
		{"review_round_completions", "pull_number epoch ordinal accepted", "operation_id evidence_id project_id channel completed_at"},
	}
	if version >= 6 {
		tables = append(tables,
			roundTable{"review_round_external_credits", "pull_number epoch revision ordinal accepted", "batch_id project_id channel completed_at"},
			roundTable{"review_round_external_members", "", "batch_id project_id run_id"},
		)
	}
	for _, table := range tables {
		if table.name == "review_round_controls" && version >= 2 {
			table.integers += " initial_dry initially_tapered"
			table.text += " origin_source origin_key origin_sha256"
		}
		if table.name == "review_round_controls" && version >= 3 {
			table.integers += " maximum_unbounded"
		}
		checks := []string{}
		for _, column := range strings.Fields(table.integers) {
			checks = append(checks, "typeof("+column+")!='integer'")
		}
		for _, column := range strings.Fields(table.text) {
			if column == "operation_id" || column == "evidence_id" || column == "project_id" || column == "batch_id" || column == "run_id" {
				checks = append(checks, column+"=''")
			}
			limit := 128
			if column == "origin_source" || column == "origin_key" {
				limit = 200
			}
			if column == "body_json" {
				limit = 4096
			}
			if column == "created_at" || column == "updated_at" || column == "completed_at" {
				limit = 64
			}
			checks = append(checks, fmt.Sprintf("typeof(%s)!='text' OR length(CAST(%s AS BLOB))>%d", column, column, limit))
		}
		var bad bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table.name+" WHERE "+strings.Join(checks, " OR ")+")").Scan(&bad); err != nil {
			return err
		}
		if bad {
			return roundUnavailable()
		}
	}
	return nil
}

type roundProgress struct {
	dry     int64
	tapered bool
	at      string
}

func roundCompletionAuthority(ctx context.Context, q EvidenceQuery, project, operationID string, external bool) (string, int64, error) {
	op, err := readOperation(ctx, q, project, operationID)
	if err != nil {
		return "", 0, err
	}
	if op.State != "completed" {
		return "", 0, nil
	}
	proof, err := deriveComparisonProof(ctx, q, project, operationID)
	if err != nil || proof.evidence == "" {
		return "", 0, err
	}
	evidence, state, err := loadReviewAdjudication(ctx, q, project, proof.evidence)
	if err != nil {
		return "", 0, err
	}
	if !state.Finalized {
		return "", 0, nil
	}
	if state.FrozenCounts == nil || evidence.OperationID != operationID || evidence.AttemptID != op.AttemptID || !evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != "completed" {
		return "", 0, roundUnavailable()
	}
	if external {
		credited, err := hasCreditedNativeHostedAlias(ctx, q, project, op.PullNumber, evidence.Capture.Hosted)
		if err != nil || credited {
			return "", 0, err
		}
	}
	return evidence.ID, state.FrozenCounts.Accepted, nil
}

// Only scalar progress for one grant is retained, including unbounded grants. Capture
// bodies are loaded one operation at a time by the existing authority validator.
type roundEpochState struct {
	used   int64
	latest roundProgress
}

func roundEpochProgress(ctx context.Context, q EvidenceQuery, grant RoundControl, action string, through int64) (roundEpochState, error) {
	progress := roundEpochState{latest: roundProgress{dry: grant.InitialDry, tapered: grant.InitiallyTapered && grant.Minimum == 0}}
	if through == 0 {
		return progress, nil
	}
	last := int64(0)
	for {
		rows, err := q.QueryContext(ctx, `SELECT operation_id,evidence_id,ordinal,accepted,completed_at FROM review_round_completions WHERE project_id=? AND pull_number=? AND channel=? AND epoch=? AND ordinal>? ORDER BY ordinal LIMIT 64`, grant.ProjectID, grant.PullNumber, grant.Channel, grant.Epoch, last)
		if err != nil {
			return roundEpochState{}, err
		}
		type completion struct {
			op, evidence, at  string
			ordinal, accepted int64
		}
		page := []completion{}
		for rows.Next() {
			var v completion
			if err = rows.Scan(&v.op, &v.evidence, &v.ordinal, &v.accepted, &v.at); err != nil {
				break
			}
			page = append(page, v)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return roundEpochState{}, err
		}
		for _, v := range page {
			if action != "grant" || v.ordinal != last+1 || v.ordinal > roundSafeInteger || !grant.MaximumUnbounded && v.ordinal > grant.Maximum || !identifier.MatchString(v.op) || !identifier.MatchString(v.evidence) || !roundTime(v.at) {
				return roundEpochState{}, roundUnavailable()
			}
			evidence, accepted, err := roundCompletionAuthority(ctx, q, grant.ProjectID, v.op, false)
			if err != nil {
				return roundEpochState{}, err
			}
			if evidence != v.evidence || accepted != v.accepted {
				return roundEpochState{}, roundUnavailable()
			}
			next := progress.latest
			if !next.tapered {
				if accepted == 0 {
					if next.dry >= roundSafeInteger {
						return roundEpochState{}, roundUnavailable()
					}
					next.dry++
				} else {
					next.dry = 0
				}
				if v.ordinal >= grant.Minimum && (grant.InitiallyTapered || next.dry >= grant.Taper) {
					next.tapered = true
				}
			}
			next.at = v.at
			progress = roundEpochState{used: v.ordinal, latest: next}
			last = v.ordinal
			if through >= 0 && last == through {
				return progress, nil
			}
		}
		if len(page) < 64 {
			break
		}
	}
	return progress, nil
}

func validateRoundHistory(ctx context.Context, q EvidenceQuery, project string, pull int64, channel string, version int) error {
	if version >= 4 {
		return validateCumulativeRoundHistory(ctx, q, project, pull, channel, version)
	}
	current, err := readRoundRecordVersion(ctx, q, project, pull, channel, version)
	if err != nil {
		return err
	}
	var last RoundControl
	var revision, grantRevision int64
	var progress roundEpochState
	var grant RoundControl
	var grantAction string
	for {
		rows, err := q.QueryContext(ctx, `SELECT revision,epoch,action,body_json,worker_id FROM review_round_changes WHERE project_id=? AND pull_number=? AND channel=? AND revision>? ORDER BY revision LIMIT 64`, project, pull, channel, revision)
		if err != nil {
			return err
		}
		type change struct {
			revision, epoch      int64
			action, body, worker string
		}
		page := []change{}
		for rows.Next() {
			var v change
			if err = rows.Scan(&v.revision, &v.epoch, &v.action, &v.body, &v.worker); err != nil {
				break
			}
			page = append(page, v)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, v := range page {
			var c RoundControl
			if v.revision != revision+1 || strictjson.Decode([]byte(v.body), &c) != nil || encoded(c) != v.body || !validLegacyRoundControl(c) || version < 3 && c.MaximumUnbounded || c.ProjectID != project || c.PullNumber != pull || c.Channel != channel || c.Revision != v.revision || c.Epoch != v.epoch || v.worker != "" && !identifier.MatchString(v.worker) {
				return roundUnavailable()
			}
			if revision == 0 {
				if c.Epoch != 1 {
					return roundUnavailable()
				}
			} else if c.CreatedAt != last.CreatedAt {
				return roundUnavailable()
			}
			if v.action == "grant" {
				if hasRoundOrigin(c) && c.InitialDry >= c.Taper && !c.InitiallyTapered || (!hasRoundOrigin(c) && c.Closed) || c.Used != 0 || c.Dry != c.InitialDry || c.Tapered != (c.InitiallyTapered && c.Minimum == 0) || revision > 0 && (c.Epoch != last.Epoch+1 || hasRoundOrigin(c)) {
					return roundUnavailable()
				}
				grantRevision = c.Revision
				grant, grantAction = c, v.action
				progress, err = roundEpochProgress(ctx, q, c, v.action, -1)
			} else if v.action == "close" {
				if !c.Closed {
					return roundUnavailable()
				}
				if revision == 0 {
					if c.Minimum != 0 || c.Maximum != 1 {
						return roundUnavailable()
					}
					grantRevision = 1
					grant, grantAction = c, v.action
					progress, err = roundEpochProgress(ctx, q, c, v.action, -1)
				} else if c.Epoch != last.Epoch || c.Minimum != last.Minimum || c.Maximum != last.Maximum || c.MaximumUnbounded != last.MaximumUnbounded || c.Taper != last.Taper || c.InitialDry != last.InitialDry || c.InitiallyTapered != last.InitiallyTapered || c.OriginSource != last.OriginSource || c.OriginKey != last.OriginKey || c.OriginSHA256 != last.OriginSHA256 {
					return roundUnavailable()
				}
				if err == nil {
					checkpoint, readErr := roundEpochProgress(ctx, q, grant, grantAction, c.Used)
					if readErr != nil {
						return readErr
					}
					if c.Used > progress.used || c.Used != checkpoint.used || c.Used < last.Used || c.Dry != checkpoint.latest.dry || c.Tapered != checkpoint.latest.tapered {
						return roundUnavailable()
					}
				}
			} else {
				return roundUnavailable()
			}
			if err != nil {
				return err
			}
			revision, last = c.Revision, c
		}
		if len(page) < 64 {
			break
		}
	}
	if revision == 0 || current.Revision != revision || current.Epoch != last.Epoch || current.grantRevision != grantRevision {
		return roundUnavailable()
	}
	used := progress.used
	if last.Used > used {
		return roundUnavailable()
	}
	expected := last
	expected.Used, expected.Dry, expected.Tapered = used, progress.latest.dry, progress.latest.tapered
	if used > last.Used {
		expected.UpdatedAt = progress.latest.at
	}
	if current.RoundControl != expected {
		return roundUnavailable()
	}
	return nil
}

func validateRoundBindings(ctx context.Context, q EvidenceQuery, version int) error {
	last := ""
	for {
		rows, err := q.QueryContext(ctx, `SELECT operation_id,project_id,pull_number,channel,epoch,grant_revision FROM review_round_operation_bindings WHERE operation_id>? ORDER BY operation_id LIMIT 64`, last)
		if err != nil {
			return err
		}
		type binding struct {
			id, project, channel string
			pull, epoch, grant   int64
		}
		page := []binding{}
		for rows.Next() {
			var b binding
			if err = rows.Scan(&b.id, &b.project, &b.pull, &b.channel, &b.epoch, &b.grant); err != nil {
				break
			}
			page = append(page, b)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, b := range page {
			if !identifier.MatchString(b.id) || !roundScope(b.project, b.pull, b.channel) {
				return roundUnavailable()
			}
			original, err := readRoundGrant(ctx, q, b.project, b.pull, b.channel, b.grant, b.epoch)
			if err != nil {
				return err
			}
			expected, _, err := roundCompletionAuthority(ctx, q, b.project, b.id, version >= 6)
			if err != nil {
				return err
			}
			var actual string
			var ordinal int64
			err = q.QueryRowContext(ctx, `SELECT evidence_id,ordinal FROM review_round_completions WHERE operation_id=?`, b.id).Scan(&actual, &ordinal)
			if expected == "" {
				if !errors.Is(err, sql.ErrNoRows) {
					if err != nil {
						return err
					}
					return roundUnavailable()
				}
			} else if err != nil || actual != expected || ordinal <= original.Used {
				if err != nil {
					return err
				}
				return roundUnavailable()
			}
			last = b.id
		}
		if len(page) < 64 {
			break
		}
	}
	return nil
}
