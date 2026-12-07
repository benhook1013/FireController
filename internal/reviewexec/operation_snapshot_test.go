package reviewexec

import (
	"context"
	"database/sql"
	"errors"
)

// readOperationSnapshot reads an operation the way production does: inside
// one read transaction. readOperation issues several queries; through the
// pool each can run on a different connection, so a write that commits
// between them yields a mixed view that validation rightly rejects as
// unavailable. Tests that read while a supervisor runs must use a snapshot.
func readOperationSnapshot(ctx context.Context, db *sql.DB, project, id string) (Operation, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Operation{}, err
	}
	o, err := readOperation(ctx, tx, project, id)
	return o, errors.Join(err, tx.Rollback())
}
