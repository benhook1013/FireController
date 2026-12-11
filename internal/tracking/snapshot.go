package tracking

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"
)

// ValidateSnapshot checks retained tracking records inside a backup or restore
// transaction: every current record decodes canonically, its history is
// contiguous and ends at the current snapshot, and the link index matches.
func ValidateSnapshot(ctx context.Context, tx *sql.Tx) error {
	if err := validateMilestones(ctx, tx); err != nil {
		return err
	}
	return validateItems(ctx, tx)
}

type recordKey struct{ project, key string }

func visitSnapshotKeys(ctx context.Context, tx *sql.Tx, table string, visit func(recordKey) error) error {
	const pageSize = 128
	page := make([]recordKey, 0, pageSize)
	var last recordKey
	for {
		// Allow both SQLite UTF-8 and UTF-16 encodings; validate the exact
		// UTF-8 limits in Go after bounding what the driver materializes.
		query := `SELECT
 CASE WHEN typeof(project_id)='text' AND length(CAST(project_id AS BLOB))<=256 THEN project_id END,
 CASE WHEN typeof(key)='text' AND length(CAST(key AS BLOB))<=128 THEN key END
 FROM ` + table
		var args []any
		if len(page) != 0 {
			query += ` WHERE (project_id,key) > (?,?)`
			args = append(args, last.project, last.key)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY project_id,key LIMIT ?`, append(args, pageSize)...)
		if err != nil {
			return err
		}
		page = page[:0]
		for rows.Next() {
			var project, key sql.NullString
			if err := rows.Scan(&project, &key); err != nil {
				rows.Close()
				return err
			}
			if !project.Valid || !key.Valid || !validProjectID(project.String) || !validKey(key.String) {
				rows.Close()
				return unavailable()
			}
			page = append(page, recordKey{project.String, key.String})
		}
		// Keep paging and validation in the same snapshot, but release the
		// result set before validation issues nested queries on this tx.
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range page {
			if err := visit(k); err != nil {
				return err
			}
		}
		if len(page) < pageSize {
			return nil
		}
		last = page[len(page)-1]
	}
}

func validHistoryActor(actor sql.NullString) bool {
	return actor.Valid && actor.String != "" && len(actor.String) <= 128 && utf8.ValidString(actor.String)
}

// Generated principal IDs are 42 ASCII bytes. The wider bound leaves room
// for retained identities and accepts SQLite UTF-8 and UTF-16 storage.
const historyActorColumn = `CASE WHEN typeof(actor_id)='text' AND length(CAST(actor_id AS BLOB))<=256 THEN actor_id END`
const historyCreatedColumn = `CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=128 THEN created_at END`

func validateHistory(ctx context.Context, tx *sql.Tx, table, column, project, key string, revision int64, current func(int64, string) (string, error)) error {
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN typeof(revision)='integer' THEN revision END,`+historyActorColumn+`,`+historyCreatedColumn+`,`+recordColumn+` FROM `+table+` WHERE project_id=? AND `+column+`=? ORDER BY revision`, project, key)
	if err != nil {
		return err
	}
	defer rows.Close()
	var want int64 = 1
	for rows.Next() {
		var rev sql.NullInt64
		var actor, created sql.NullString
		var raw sql.NullString
		if err = rows.Scan(&rev, &actor, &created, &raw); err != nil {
			return err
		}
		if !rev.Valid || rev.Int64 != want || !validHistoryActor(actor) || !created.Valid || !raw.Valid {
			return unavailable()
		}
		stamp, err := current(rev.Int64, raw.String)
		if err != nil || stamp != created.String {
			return unavailable()
		}
		want++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if want-1 != revision {
		return unavailable()
	}
	return nil
}

func validateMilestones(ctx context.Context, tx *sql.Tx) error {
	return visitSnapshotKeys(ctx, tx, "tracking_milestones", func(k recordKey) error {
		m, ok, err := readMilestone(ctx, tx, k.project, k.key)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable()
		}
		var last string
		err = validateHistory(ctx, tx, "tracking_milestone_history", "milestone_key", k.project, k.key, m.Revision, func(rev int64, raw string) (string, error) {
			h, err := decodeMilestone(raw)
			if err != nil || h.Revision != rev || h.Key != k.key || h.ProjectID != k.project || h.CreatedAt != m.CreatedAt {
				return "", unavailable()
			}
			last = raw
			return h.UpdatedAt, nil
		})
		if err != nil {
			return err
		}
		if h, _ := decodeMilestone(last); h != m {
			return unavailable()
		}
		return nil
	})
}

func validateItems(ctx context.Context, tx *sql.Tx) error {
	err := visitSnapshotKeys(ctx, tx, "tracking_items", func(k recordKey) error {
		item, ok, err := readItem(ctx, tx, k.project, k.key)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable()
		}
		if item.Parent != "" {
			if err := checkParentChain(ctx, tx, k.project, k.key, item.Parent, 0); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return unavailable()
			}
		}
		var last Item
		err = validateHistory(ctx, tx, "tracking_item_history", "item_key", k.project, k.key, item.Revision, func(rev int64, raw string) (string, error) {
			h, err := decodeItem(raw)
			if err != nil || h.Revision != rev || h.Key != k.key || h.ProjectID != k.project || h.CreatedAt != item.CreatedAt {
				return "", unavailable()
			}
			last = h
			return h.UpdatedAt, nil
		})
		if err != nil {
			return err
		}
		if !sameJSON(last, item) {
			return unavailable()
		}
		if err := validateLinkIndex(ctx, tx, k, item.Links); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The existing-item walk above applies the write depth limit without
	// treating each item as the ancestor of a synthetic extra child.
	var dangling int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tracking_item_links l WHERE l.target_type='item' AND NOT EXISTS(SELECT 1 FROM tracking_items i WHERE i.project_id=l.project_id AND i.key=l.target_ref)`).Scan(&dangling); err != nil {
		return err
	}
	if dangling != 0 {
		return unavailable()
	}
	var orphans int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tracking_item_links l WHERE NOT EXISTS(SELECT 1 FROM tracking_items i WHERE i.project_id=l.project_id AND i.key=l.item_key)`).Scan(&orphans); err != nil {
		return err
	}
	if orphans != 0 {
		return unavailable()
	}
	return nil
}

// validateLinkIndex reads at most one row beyond the bounded retained record.
func validateLinkIndex(ctx context.Context, tx *sql.Tx, k recordKey, links []Link) error {
	// Bound bytes before the Go driver materializes them. Allow UTF-16
	// storage for a valid reference (up to 2048 UTF-8 bytes); the exact
	// canonical tuple is still checked against the retained item.
	rows, err := tx.QueryContext(ctx, `SELECT
 CASE WHEN typeof(target_type)='text' AND length(CAST(target_type AS BLOB))<=32 THEN target_type END,
 CASE WHEN typeof(target_ref)='text' AND length(CAST(target_ref AS BLOB))<=4096 THEN target_ref END,
 CASE WHEN typeof(role)='text' AND length(CAST(role AS BLOB))<=32 THEN role END
 FROM tracking_item_links WHERE project_id=? AND item_key=? ORDER BY target_type,target_ref,role LIMIT ?`, k.project, k.key, len(links)+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	expected := make(map[[3]string]bool, len(links))
	for _, l := range links {
		expected[[3]string{l.Type, l.Ref, l.Role}] = true
	}
	for rows.Next() {
		var kind, ref, role sql.NullString
		if err := rows.Scan(&kind, &ref, &role); err != nil {
			return err
		}
		key := [3]string{kind.String, ref.String, role.String}
		if !kind.Valid || !ref.Valid || !role.Valid || !expected[key] {
			return unavailable()
		}
		delete(expected, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return unavailable()
	}
	return rows.Close()
}
