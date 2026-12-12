package backup

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const maxRecoveryGenerations = 1000
const maxRecoveryHistoryBytes = 4096

func readRestoreFields(ctx context.Context, db sqlReader) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(key AS BLOB))<=128 THEN key END,CASE WHEN length(CAST(value AS BLOB))<=4096 THEN value END FROM metadata WHERE key GLOB 'restore:*' LIMIT 11`)
	if err != nil {
		return nil, unavailable()
	}
	fields := map[string]string{}
	for rows.Next() {
		var key, value string
		if rows.Scan(&key, &value) != nil {
			rows.Close()
			return nil, invalid()
		}
		fields[key] = value
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, unavailable()
	}
	return fields, nil
}

// validateRecoveryHistory proves one connected predecessor chain. It never
// refreshes timestamps, adopts unrelated rows or rewrites retained JSON bytes.
func validateRecoveryHistory(ctx context.Context, db sqlReader, current RecoveryStatus, sequence int64) error {
	present, err := restoreHistoryPresent(ctx, db)
	if err != nil || !present {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT instance_id,CASE WHEN length(CAST(body_json AS BLOB))<=4096 THEN body_json ELSE NULL END FROM restore_history ORDER BY instance_id LIMIT 1001`)
	if err != nil {
		return invalid()
	}
	bodies := map[string]string{}
	for rows.Next() {
		var id string
		var body sql.NullString
		if rows.Scan(&id, &body) != nil || !instanceID.MatchString(id) || id == current.InstanceID || !body.Valid || len(bodies) >= maxRecoveryGenerations {
			rows.Close()
			return invalid()
		}
		if _, exists := bodies[id]; exists {
			rows.Close()
			return invalid()
		}
		bodies[id] = body.String
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return invalid()
	}
	if len(bodies) == 0 {
		return nil
	}
	if current.State == "ordinary" {
		return invalid()
	}
	visited := map[string]bool{current.InstanceID: true}
	credentials := map[string]bool{}
	if current.CredentialID != "" {
		credentials[current.CredentialID] = true
	}
	next := current.SourceInstanceID
	count := 0
	for {
		if visited[next] {
			return invalid()
		}
		body, ok := bodies[next]
		if !ok {
			break
		}
		visited[next] = true
		count++
		var fields map[string]string
		if json.Unmarshal([]byte(body), &fields) != nil {
			return invalid()
		}
		canonical, err := json.Marshal(fields)
		if err != nil || string(canonical) != body {
			return invalid()
		}
		prior, priorSequence, err := recoveryStatusFields(ctx, db, next, fields, sequence)
		if err != nil || prior.State != "coordination_active" || credentials[prior.CredentialID] {
			return invalid()
		}
		var revoked int
		if db.QueryRowContext(ctx, `SELECT revoked FROM credentials WHERE id=?`, prior.CredentialID).Scan(&revoked) != nil || revoked != 1 {
			return invalid()
		}
		credentials[prior.CredentialID] = true
		next = prior.SourceInstanceID
		sequence = priorSequence
	}
	if count != len(bodies) {
		return invalid()
	}
	return nil
}

// Only Restore calls this inside its copied destination transaction, before
// replacing current metadata and revoking every credential in the new instance.
func archiveRecoveryGeneration(ctx context.Context, tx *sql.Tx, current RecoveryStatus) error {
	present, err := restoreHistoryPresent(ctx, tx)
	if err != nil {
		return err
	}
	if present {
		var count int
		if tx.QueryRowContext(ctx, `SELECT count(*) FROM restore_history`).Scan(&count) != nil || count >= maxRecoveryGenerations {
			return invalid()
		}
	} else {
		if _, err = tx.ExecContext(ctx, core.RestoreHistorySchema); err != nil {
			return unavailable()
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,'1')`, "schema:"+core.RestoreHistoryDomain); err != nil {
			return unavailable()
		}
	}
	fields, err := readRestoreFields(ctx, tx)
	if err != nil {
		return err
	}
	body, err := json.Marshal(fields)
	if err != nil || len(body) > maxRecoveryHistoryBytes || len(fields) != 9 && len(fields) != 10 {
		return invalid()
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO restore_history(instance_id,body_json) VALUES(?,?)`, current.InstanceID, string(body)); err != nil {
		return unavailable()
	}
	return nil
}

// restoreHistoryPresent reports whether an earlier restore created the table.
// validateSchema has already checked its definition and stamp.
func restoreHistoryPresent(ctx context.Context, db sqlReader) (bool, error) {
	// The table and its domain stamp appear together at the first restore,
	// with exactly the shape that restore creates.
	var stamp, table sql.NullString
	if db.QueryRowContext(ctx, `SELECT (SELECT value FROM metadata WHERE key='schema:'||?),(SELECT sql FROM sqlite_schema WHERE type='table' AND name='restore_history')`, core.RestoreHistoryDomain).Scan(&stamp, &table) != nil {
		return false, invalid()
	}
	if !stamp.Valid && !table.Valid {
		return false, nil
	}
	if stamp.String != "1" || table.String != core.RestoreHistorySchema {
		return false, invalid()
	}
	return true, nil
}
