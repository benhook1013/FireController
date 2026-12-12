package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

const inboxAttentionBackfillKey = "inbox_attention:legacy_v1"

type legacyControllerNotice struct {
	sequence                     int64
	project, recipient, id, body string
}

type legacyEvidenceSubject struct{ project, evidence string }

// BackfillInboxAttention reconstructs only known Controller notice identities.
// It runs after the review schemas are installed. Small committed batches and
// a durable cursor let a restarted migration resume without touching receipts.
func BackfillInboxAttention(ctx context.Context, store *core.Store) error {
	if err := backfillLegacyInboxAttention(ctx, store); err != nil {
		return err
	}
	if err := BackfillCaptureAttention(ctx, store); err != nil {
		return err
	}
	if err := backfillRoutineStopAttention(ctx, store); err != nil {
		return err
	}
	return backfillRoutedEvidenceAttention(ctx, store)
}

func backfillLegacyInboxAttention(ctx context.Context, store *core.Store) error {
	var checkpoint string
	err := store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, inboxAttentionBackfillKey).Scan(&checkpoint)
	if err == nil && checkpoint == "done" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	done := false
	for !done {
		err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var cursor int64
			var value string
			err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, inboxAttentionBackfillKey).Scan(&value)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			case value == "done":
				done = true
				return nil
			default:
				cursor, err = strconv.ParseInt(value, 10, 64)
				if err != nil || cursor < 0 {
					return core.Fail("storage_unavailable", "Stored inbox attention migration progress is invalid.", 500)
				}
			}

			rows, err := tx.QueryContext(ctx, `SELECT sequence,project_id,recipient_worker_id,id,body
 FROM inbox_messages WHERE sequence>? AND origin_kind='controller' ORDER BY sequence LIMIT 48`, cursor)
			if err != nil {
				return err
			}
			var notices []legacyControllerNotice
			for rows.Next() {
				var n legacyControllerNotice
				if err = rows.Scan(&n.sequence, &n.project, &n.recipient, &n.id, &n.body); err != nil {
					rows.Close()
					return err
				}
				notices = append(notices, n)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}

			evidence := make(map[legacyEvidenceSubject]struct{})
			for _, n := range notices {
				typed, err := backfillLegacyControllerNotice(ctx, tx, n)
				if err != nil {
					return err
				}
				if typed != "" {
					evidence[legacyEvidenceSubject{n.project, typed}] = struct{}{}
				}
				cursor = n.sequence
			}
			for target := range evidence {
				if err := inbox.RefreshEvidenceAttention(ctx, tx, target.project, target.evidence); err != nil {
					return err
				}
			}
			value = strconv.FormatInt(cursor, 10)
			if len(notices) < 48 {
				if err := inbox.RankLegacyAttention(ctx, tx); err != nil {
					return err
				}
				done = true
				value = "done"
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, inboxAttentionBackfillKey, value)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

const legacyCaptureReason = "hosted_finished_inventory_unproven"

func backfillLegacyControllerNotice(ctx context.Context, tx *sql.Tx, n legacyControllerNotice) (string, error) {
	if tail, ok := strings.CutPrefix(n.body, "PR #"); ok {
		number, stateTitle, ok := strings.Cut(tail, " was ")
		if !ok {
			return "", nil
		}
		state, _, _ := strings.Cut(stateTitle, ": ")
		pull, err := strconv.ParseInt(number, 10, 32)
		if err != nil || pull <= 0 || state != "merged" && state != "closed" {
			return "", nil
		}
		return "", backfillLegacyTerminalNotice(ctx, tx, n, pull, state)
	}
	var operation, evidence string
	for _, line := range strings.Split(n.body, "\n") {
		if value, ok := strings.CutPrefix(line, "Operation: "); ok {
			operation = value
		}
		if value, ok := strings.CutPrefix(line, "Evidence: "); ok {
			evidence = value
		}
	}
	if !hostedObservationID(operation, "review_operation_") {
		return "", nil
	}
	var key, kind string
	if inbox.MatchesLegacyControllerMessage(n.project, n.id, n.recipient, "review-stopped:"+operation) {
		key, kind = "review-stopped:"+operation, inbox.AttentionStop
	} else if inbox.MatchesLegacyControllerMessage(n.project, n.id, n.recipient, "review-capture-attention:"+operation+":"+legacyCaptureReason) {
		key, kind = "review-capture-attention:"+operation+":"+legacyCaptureReason, inbox.AttentionCapture
	} else if hostedObservationID(evidence, "review_evidence_") {
		for _, prefix := range []string{"review-ready:", "review-partial-findings:"} {
			if inbox.MatchesLegacyControllerMessage(n.project, n.id, n.recipient, prefix+evidence) {
				key, kind = prefix+evidence, inbox.AttentionEvidence
				break
			}
		}
	}
	if kind == "" {
		return "", nil
	}
	subject, known, err := readLegacyReviewAttention(ctx, tx, n.project, operation, kind, evidence)
	if err != nil || !known {
		return "", err
	}
	if err = inbox.RegisterLegacyControllerAttention(ctx, tx, n.project, n.id, n.recipient, key, subject); err != nil {
		return "", err
	}
	return subject.EvidenceID, nil
}

func readLegacyReviewAttention(ctx context.Context, tx *sql.Tx, project, operation, kind, evidence string) (inbox.Attention, bool, error) {
	a := inbox.Attention{OperationID: operation, Kind: kind}
	if kind == inbox.AttentionEvidence {
		a.EvidenceID = evidence
		err := tx.QueryRowContext(ctx, `SELECT o.pull_number,o.channel FROM review_operations o
 JOIN review_execution_evidence e ON e.project_id=o.project_id AND e.operation_id=o.id
 WHERE o.project_id=? AND o.id=? AND e.id=?`, project, operation, evidence).Scan(&a.PullNumber, &a.Lane)
		if errors.Is(err, sql.ErrNoRows) {
			return a, false, nil
		}
		return a, err == nil, err
	}
	var state, reason string
	var exactEnded, hasEvidence, complete, automatic bool
	err := tx.QueryRowContext(ctx, `SELECT o.pull_number,o.channel,o.state,o.reason,
 EXISTS(SELECT 1 FROM review_execution_attempts a JOIN review_execution_transitions t ON t.attempt_id=a.id AND t.revision=a.revision
  WHERE a.project_id=o.project_id AND a.id=o.attempt_id AND a.operation_id=o.id AND a.state=o.state AND t.state=o.state AND t.reason=o.reason),
 EXISTS(SELECT 1 FROM review_execution_evidence e WHERE e.project_id=o.project_id AND e.operation_id=o.id),
 EXISTS(SELECT 1 FROM review_execution_evidence e WHERE e.project_id=o.project_id AND e.operation_id=o.id AND e.attempt_id=o.attempt_id AND CASE WHEN json_valid(e.body_json) THEN
    json_type(e.body_json,'$.capture.review.Complete')='true' AND json_extract(e.body_json,'$.capture.review.Outcome')='completed'
    AND json_extract(e.body_json,'$.id')=e.id AND json_extract(e.body_json,'$.project_id')=o.project_id
    AND json_extract(e.body_json,'$.operation_id')=o.id AND json_extract(e.body_json,'$.attempt_id')=o.attempt_id
   ELSE 0 END),
 EXISTS(SELECT 1 FROM review_selections s JOIN review_automatic_selections x ON x.project_id=s.project_id AND x.selection_id=s.id
  WHERE s.project_id=o.project_id AND s.operation_id=o.id)
 FROM review_operations o WHERE o.project_id=? AND o.id=?`, project, operation).Scan(
		&a.PullNumber, &a.Lane, &state, &reason, &exactEnded, &hasEvidence, &complete, &automatic)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	if exactEnded && (state == "completed" && complete || state == "cancelled" && reason == "operator_verified_external_stop") {
		a.Inactive = true
	} else if kind == inbox.AttentionStop && automatic && !hasEvidence && (state == "held" || state == "failed" || state == "rate_limited") {
		var routine bool
		routine, err = routineAutomaticStop(ctx, tx, project, operation, a.Lane, state, reason)
		if err == nil && routine {
			a.Kind = inbox.AttentionAutomaticStop
			a.Inactive, err = inbox.VerifiedPullState(ctx, tx, project, a.PullNumber, "terminal")
		}
	}
	return a, err == nil, err
}

func backfillLegacyTerminalNotice(ctx context.Context, tx *sql.Tx, n legacyControllerNotice, pull int64, state string) error {
	rows, err := tx.QueryContext(ctx, `SELECT s.snapshot_id FROM review_pull_versions v
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision
 WHERE v.project_id=? AND v.number=? AND v.state=?`, n.project, pull, state)
	if err != nil {
		return err
	}
	key := ""
	for rows.Next() {
		var snapshot string
		if err = rows.Scan(&snapshot); err != nil {
			rows.Close()
			return err
		}
		candidate := fmt.Sprintf("pr-terminal:%s:%d:%s", snapshot, pull, state)
		if inbox.MatchesLegacyControllerMessage(n.project, n.id, n.recipient, candidate) {
			key = candidate
			break
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || key == "" {
		return err
	}
	reopened, err := inbox.VerifiedPullState(ctx, tx, n.project, pull, "open")
	if err != nil {
		return err
	}
	return inbox.RegisterLegacyControllerAttention(ctx, tx, n.project, n.id, n.recipient, key,
		inbox.Attention{PullNumber: pull, Kind: inbox.AttentionTerminal, Inactive: reopened})
}
