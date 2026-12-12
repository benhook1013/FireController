package reviewexec

import (
	"context"
	"database/sql"
	"errors"
)

// ValidateRoundSnapshot checks the retained acceptance graph, native completion
// authority and derived progress. It is maintenance validation, not a per-read
// scan or a defense against coherent rewriting of every authoritative row.
func ValidateRoundSnapshot(ctx context.Context, q EvidenceQuery) error {
	q, closeQueries := snapshotQueries(q)
	defer closeQueries()
	version := roundSchemaVersion
	queries := []string{
		`SELECT EXISTS(SELECT 1 FROM review_round_changes h LEFT JOIN review_round_controls c USING(project_id,pull_number,channel) WHERE c.project_id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM review_round_operation_bindings b LEFT JOIN review_operations o ON o.id=b.operation_id LEFT JOIN review_round_controls c ON c.project_id=b.project_id AND c.pull_number=b.pull_number AND c.channel=b.channel LEFT JOIN review_round_changes g ON g.project_id=b.project_id AND g.pull_number=b.pull_number AND g.channel=b.channel AND g.revision=b.grant_revision AND g.epoch=b.epoch WHERE o.id IS NULL OR c.project_id IS NULL OR o.project_id!=b.project_id OR o.pull_number!=b.pull_number OR o.channel!=b.channel OR g.action IS NULL OR g.action!='grant')`,
		`SELECT EXISTS(SELECT 1 FROM review_round_completions c LEFT JOIN review_round_operation_bindings b ON b.operation_id=c.operation_id WHERE b.operation_id IS NULL OR b.project_id!=c.project_id OR b.pull_number!=c.pull_number OR b.channel!=c.channel OR b.epoch!=c.epoch)`,
	}
	queries = append(queries,
		`SELECT EXISTS(SELECT 1 FROM review_round_external_credits x LEFT JOIN review_round_controls c USING(project_id,pull_number,channel) LEFT JOIN review_round_changes h ON h.project_id=x.project_id AND h.pull_number=x.pull_number AND h.channel=x.channel AND h.revision=x.revision AND h.epoch=x.epoch WHERE c.project_id IS NULL OR c.epoch<x.epoch OR h.project_id IS NULL OR h.action='close')`,
		`SELECT EXISTS(SELECT 1 FROM review_round_external_members m LEFT JOIN review_round_external_credits x USING(batch_id) WHERE x.batch_id IS NULL OR x.project_id!=m.project_id)`,
		`SELECT EXISTS(SELECT 1 FROM review_round_external_credits x JOIN review_round_completions n USING(project_id,pull_number,channel,epoch,ordinal))`,
	)
	for _, query := range queries {
		var bad bool
		if err := q.QueryRowContext(ctx, query).Scan(&bad); err != nil {
			return err
		}
		if bad {
			return roundUnavailable()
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
			if err := validateCumulativeRoundHistory(ctx, q, v.project, v.pull, v.channel, version); err != nil {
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

func roundCompletionAuthority(ctx context.Context, q EvidenceQuery, project, operationID string, external bool) (string, int64, error) {
	op, err := readOperation(ctx, q, project, operationID)
	if err != nil {
		return "", 0, err
	}
	partial := usablePartialOperation(op)
	if op.State != "completed" && !partial {
		return "", 0, nil
	}
	var proof comparisonProof
	var evidence ReviewEvidence
	var state ReviewAdjudication
	if _, sameTransaction := q.(*occupancyQueries); sameTransaction {
		proof, evidence, state, err = deriveComparisonProofFromOperation(ctx, q, project, operationID, op)
		if err == nil {
			err = ctx.Err()
		}
	} else {
		proof, err = deriveComparisonProof(ctx, q, project, operationID)
		if err == nil && proof.evidence != "" {
			evidence, state, err = loadReviewAdjudication(ctx, q, project, proof.evidence)
		}
	}
	if err != nil || proof.evidence == "" {
		return "", 0, err
	}
	if !state.Finalized {
		return "", 0, nil
	}
	if state.FrozenCounts == nil || evidence.OperationID != operationID || evidence.AttemptID != op.AttemptID || (!evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != "completed") && !partial {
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
			} else if errors.Is(err, sql.ErrNoRows) {
				// A recovered Hosted review finalizes without credit when its
				// rounds had no room left (completeRoundControl), so it has no
				// completion row. Any other finalized binding must have one.
				operation, err := readOperation(ctx, q, b.project, b.id)
				if err != nil {
					return err
				}
				if operation.Reason != hostedRecoveredReason {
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
