package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const selectionCustodyReceiptPageSize = 64

// All pages and matching receipts must be read in the caller's transaction.
// A receipt is negative custody evidence only, never permission to admit work.
func projectCustodyConflictsWithDirectReceipt(ctx context.Context, tx *sql.Tx, project string) (bool, error) {
	const candidates = `SELECT d.original_operation_id FROM review_selection_quarantine d
	JOIN review_selections s ON s.id=d.selection_id AND s.project_id=d.project_id
	JOIN review_operations o ON o.id=d.original_operation_id AND o.project_id=d.project_id
	WHERE d.project_id=? AND s.reason='linked_selection_quarantined' AND d.original_operation_id>?
	ORDER BY d.original_operation_id LIMIT ?`
	var first string
	if err := tx.QueryRowContext(ctx, candidates, project, "", 1).Scan(&first); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	order, limit, err := operationFlagColumns(ctx, tx)
	if err != nil {
		return false, err
	}
	var origins string
	after := ""
	for {
		rows, err := tx.QueryContext(ctx, `SELECT `+operationIdentityColumns+order+`,`+limit+
			` FROM review_operations WHERE project_id=? AND id IN (`+candidates+`) ORDER BY id`,
			project, project, after, selectionCustodyReceiptPageSize)
		if err != nil {
			return false, err
		}
		batch := make([]Operation, 0, selectionCustodyReceiptPageSize)
		var decodeErr error
		for rows.Next() {
			var o Operation
			o, decodeErr = scanOperationIdentity(rows)
			if decodeErr != nil {
				break
			}
			batch = append(batch, o)
		}
		rowErr := errors.Join(rows.Err(), rows.Close())
		if len(batch) > 0 {
			if origins == "" {
				origins, err = operationReceiptOrigins(ctx, tx)
				if err != nil {
					return false, err
				}
			}
			if conflict, err := matchesDirectCustodyReceiptPage(ctx, tx, project, origins, batch); err != nil || conflict {
				return conflict, err
			}
		}
		if err := errors.Join(decodeErr, rowErr); err != nil {
			return false, err
		}
		if len(batch) < selectionCustodyReceiptPageSize {
			return false, nil
		}
		after = batch[len(batch)-1].ID
	}
}

// The bounded tuple join retains the exact actor, accepted input fingerprint
// and canonical queued receipt from the single-operation check.
func matchesDirectCustodyReceiptPage(ctx context.Context, tx *sql.Tx, project, origins string, batch []Operation) (bool, error) {
	if len(batch) == 0 {
		return false, nil
	}
	args := make([]any, 0, 1+3*len(batch))
	for _, o := range batch {
		fingerprint, err := directOperationReceiptFingerprint(o, o.ConfigurationRevision)
		if err != nil {
			return false, err
		}
		args = append(args, o.ActorID, fingerprint, encoded(Receipt{ID: o.ID, State: "queued", Revision: 1}))
	}
	args = append(args, project)
	var conflict bool
	err := tx.QueryRowContext(ctx, `WITH wanted(actor_id,fingerprint,response_json) AS (VALUES (?,?,?)`+
		strings.Repeat(",(?,?,?)", len(batch)-1)+`)
	  SELECT EXISTS(SELECT 1 FROM receipts r JOIN wanted w ON
	  r.principal_id=w.actor_id AND r.fingerprint=w.fingerprint AND r.response_json=w.response_json
	  WHERE r.instance_id IN (`+origins+`) AND r.project_id=? AND r.operation='reviews.request' AND r.target='requests')`, args...).Scan(&conflict)
	return conflict, err
}
