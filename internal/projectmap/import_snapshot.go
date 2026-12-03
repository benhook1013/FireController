package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

// validateImportSnapshot runs only during operator snapshot inspection. Runtime
// reads and imports never scan all retained source revisions.
func validateImportSnapshot(ctx context.Context, tx *sql.Tx) error {
	var version string
	err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version)
	if err != nil {
		return err
	}
	if version == "1" {
		return nil
	}
	if version != "2" && version != "3" && version != "4" && version != "5" {
		return unavailable()
	}
	var orphans int
	if err = tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM project_map_import_sources s LEFT JOIN projects p ON p.id=s.project_id WHERE p.id IS NULL)+
 (SELECT count(*) FROM project_map_import_history h LEFT JOIN project_map_import_sources s ON s.project_id=h.project_id AND s.source_key=h.source_key WHERE s.source_key IS NULL)+
 (SELECT count(*) FROM project_map_import_items i LEFT JOIN project_map_import_sources s ON s.project_id=i.project_id AND s.source_key=i.source_key WHERE s.source_key IS NULL)`).Scan(&orphans); err != nil {
		return err
	}
	if orphans != 0 {
		return unavailable()
	}

	if version == "4" || version == "5" {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_identities i LEFT JOIN project_map_import_sources s ON s.project_id=i.project_id AND s.source_key=i.source_key WHERE s.source_key IS NULL`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	if version == "5" {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_approvals a LEFT JOIN project_map_import_identities i USING(project_id,source_key,item_key) WHERE i.item_key IS NULL`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	// A destination entry is created for one source item, never rebound to a
	// second identity. Check this once across the inventory, not per source.
	var duplicate int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM project_map_import_items GROUP BY project_id,entry_id HAVING count(*)>1 LIMIT 1`).Scan(&duplicate)
	if err == nil {
		return unavailable()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,source_key FROM project_map_import_sources ORDER BY project_id,source_key`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var project, source string
		if err = rows.Scan(&project, &source); err != nil {
			return err
		}
		if !validID(project) || !importKey.MatchString(source) {
			return unavailable()
		}
		if err = validateImportHistory(ctx, tx, project, source, version == "4" || version == "5", version == "5"); err != nil {
			return err
		}
	}
	return rows.Err()
}
func validateImportHistory(ctx context.Context, tx *sql.Tx, project, source string, requireIdentities, requireApprovals bool) error {
	current, err := readImportRecord(ctx, tx, project, source, 0)
	if err != nil {
		return err
	}
	var repository int64
	if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision,actor_id,worker_id,created_at,CASE WHEN length(CAST(record_json AS BLOB))<=? THEN record_json ELSE NULL END FROM project_map_import_history WHERE project_id=? AND source_key=? ORDER BY revision`, MaxImportRecordBytes, project, source)
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := map[string]ImportMapping{}
	previousDoc := ImportDocument{}
	var count int64
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rev int64
		var actor, worker, at string
		var raw sql.NullString
		if err = rows.Scan(&rev, &actor, &worker, &at, &raw); err != nil {
			return err
		}
		if !raw.Valid {
			return unavailable()
		}
		record, err := decodeImportRecord(raw.String)
		if err != nil {
			return err
		}
		if count == current.Revision || rev != count+1 || record.Revision != rev || record.SourceKey != source || record.ActorID != actor || record.WorkerID != worker || record.CreatedAt != at || record.Document.Source.RepositoryID != repository || count > 0 && sameImportDocument(previousDoc, record.Document) {
			return unavailable()
		}
		var exists int
		if err = tx.QueryRowContext(ctx, `SELECT 1 FROM workers WHERE project_id=? AND id=?`, project, worker).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return unavailable()
			}
			return err
		}
		for n, m := range record.Mappings {
			item := record.Document.Entries[n]
			previous, existed := latest[m.SourceKey]
			if !existed {
				if item.ExpectedRevision != 0 || m.EntryRevision != 1 {
					return unavailable()
				}
			} else {
				if m.EntryID != previous.EntryID || m.EntryRevision < previous.EntryRevision {
					return unavailable()
				}
				if item.ExpectedRevision == 0 {
					if m.EntryRevision != previous.EntryRevision {
						return unavailable()
					}
				} else if item.ExpectedRevision < previous.EntryRevision || m.EntryRevision != item.ExpectedRevision && m.EntryRevision != item.ExpectedRevision+1 {
					return unavailable()
				}
			}
			var captured sql.NullString
			var entryActor string
			err = importCapturedEntryRow(ctx, tx, project, m.EntryID, m.EntryRevision).Scan(&captured, &entryActor)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !captured.Valid {
				return unavailable()
			}
			if err != nil {
				return err
			}
			// First mappings create the target; a guarded revision increment
			// writes an update. Provenance-only imports can instead capture a
			// revision written by another actor.
			wroteEntry := !existed || item.ExpectedRevision > 0 && m.EntryRevision == item.ExpectedRevision+1
			if wroteEntry && entryActor != actor {
				return unavailable()
			}
			e, err := decodeEntry(captured.String)
			if err != nil || e.ProjectID != project || e.ID != m.EntryID || e.Revision != m.EntryRevision || !equalEditable(editable(e), item.Entry) {
				return unavailable()
			}
			latest[m.SourceKey] = m
		}
		previousDoc = record.Document
		count = rev
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if count != current.Revision {
		return unavailable()
	}
	bindings, err := tx.QueryContext(ctx, `SELECT item_key,entry_id,entry_revision,source_revision FROM project_map_import_items WHERE project_id=? AND source_key=? ORDER BY item_key`, project, source)
	if err != nil {
		return err
	}
	defer bindings.Close()
	seen := 0
	for bindings.Next() {
		var m ImportMapping
		if err = bindings.Scan(&m.SourceKey, &m.EntryID, &m.EntryRevision, &m.SourceRevision); err != nil {
			return err
		}
		expected, exists := latest[m.SourceKey]
		if !exists || m != expected {
			return unavailable()
		}
		seen++
	}
	if err = bindings.Err(); err != nil {
		return err
	}
	if seen != len(latest) {
		return unavailable()
	}
	if requireIdentities {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_identities WHERE project_id=? AND source_key=?`, project, source).Scan(&seen); err != nil {
			return err
		}
		if seen != len(latest) {
			return unavailable()
		}
		for key, expected := range latest {
			id, exists, err := readImportIdentity(ctx, tx, project, source, key)
			if err != nil {
				return err
			}
			if !exists || id != expected.EntryID {
				return unavailable()
			}
		}
	}
	if requireApprovals {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_approvals WHERE project_id=? AND source_key=?`, project, source).Scan(&seen); err != nil {
			return err
		}
		if seen != len(latest) {
			return unavailable()
		}
		for key, expected := range latest {
			got, exists, err := readImportApproval(ctx, tx, project, source, key)
			if err != nil {
				return err
			}
			if !exists || got != expected {
				return unavailable()
			}
		}
	}

	return nil
}

func importCapturedEntryRow(ctx context.Context, tx importIdentityReader, project, entry string, revision int64) *sql.Row {
	return tx.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(state_json AS BLOB))<=? THEN state_json ELSE NULL END, actor_id FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`, maxEntryBytes, project, entry, revision)
}
