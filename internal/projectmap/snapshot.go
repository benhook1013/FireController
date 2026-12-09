package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
)

// ValidateSnapshot checks retained logical bindings during operator backup and
// inspection. Ordinary map reads never scan archives. The caller owns a single
// read transaction and schema/foreign-key validation.
func ValidateSnapshot(ctx context.Context, tx *sql.Tx) error {
	if err := validateSectionSchema(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,id FROM project_map_entries ORDER BY project_id,id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var project, id string
		if err = rows.Scan(&project, &id); err != nil {
			return err
		}
		current, err := readEntry(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if err = validateEntryHistory(ctx, tx, current); err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	// Include explicit orphan checks so this helper also fails closed when its
	// caller has not enabled SQLite's foreign-key enforcement on that connection.
	var orphans int
	err = tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM project_map_entries e LEFT JOIN projects p ON p.id=e.project_id WHERE p.id IS NULL)+
 (SELECT count(*) FROM project_map_entry_history h LEFT JOIN project_map_entries e ON e.project_id=h.project_id AND e.id=h.entry_id WHERE e.id IS NULL)+
 (SELECT count(*) FROM job_workstreams a LEFT JOIN jobs j ON j.project_id=a.project_id AND j.id=a.job_id WHERE j.id IS NULL)+
 (SELECT count(*) FROM job_workstream_history h LEFT JOIN job_workstreams a ON a.project_id=h.project_id AND a.job_id=h.job_id WHERE a.job_id IS NULL)`).Scan(&orphans)
	if err != nil {
		return err
	}
	if orphans != 0 {
		return unavailable()
	}
	associations, err := tx.QueryContext(ctx, `SELECT project_id,job_id FROM job_workstreams ORDER BY project_id,job_id`)
	if err != nil {
		return err
	}
	defer associations.Close()
	for associations.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var project, job string
		if err = associations.Scan(&project, &job); err != nil {
			return err
		}
		if !validID(project) || !validID(job) {
			return unavailable()
		}
		if err = validateJobHistory(ctx, tx, project, job); err != nil {
			return err
		}
	}
	if err := associations.Err(); err != nil {
		return err
	}
	if err := associations.Close(); err != nil {
		return err
	}
	return validateImportSnapshot(ctx, tx)
}
func validateEntryHistory(ctx context.Context, tx *sql.Tx, current Entry) error {
	rows, err := tx.QueryContext(ctx, `SELECT `+entryRevisionColumns+` FROM project_map_entry_history WHERE project_id=? AND entry_id=? ORDER BY revision`, maxProjectMapIDBytes, maxEntryStampBytes, maxEntryBytes, current.ProjectID, current.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var previous Entry
	var count int64
	for rows.Next() {
		var projectedRevision sql.NullInt64
		var actor, at, raw sql.NullString
		if err = rows.Scan(&projectedRevision, &actor, &at, &raw); err != nil {
			return err
		}
		if !projectedRevision.Valid || !raw.Valid || !actor.Valid || !at.Valid || !validID(actor.String) || len(at.String) > maxEntryStampBytes {
			return unavailable()
		}
		rev := projectedRevision.Int64
		value, err := decodeEntry(raw.String)
		if err != nil {
			return err
		}
		if count == current.Revision || rev != count+1 || value.Revision != rev || value.ProjectID != current.ProjectID || value.ID != current.ID || value.Kind != current.Kind || value.CreatedAt != current.CreatedAt || value.UpdatedAt != at.String {
			return unavailable()
		}
		if rev == 1 && value.CreatedAt != at.String || rev > 1 && (!retainsPhases(editable(previous), editable(value)) || equalEditable(editable(previous), editable(value))) {
			return unavailable()
		}
		previous = value
		count = rev
	}
	if err = rows.Err(); err != nil {
		return err
	}
	a, _ := json.Marshal(previous)
	b, _ := json.Marshal(current)
	if count != current.Revision || string(a) != string(b) {
		return unavailable()
	}
	return nil
}
func validateJobHistory(ctx context.Context, tx *sql.Tx, project, job string) error {
	current, err := readAssociation(ctx, tx, project, job)
	if err != nil {
		return err
	}
	jobRev, err := jobRevision(ctx, tx, project, job)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision,COALESCE(workstream_id,''),workstream_title,job_revision,actor_id,created_at FROM job_workstream_history WHERE project_id=? AND job_id=? ORDER BY revision`, project, job)
	if err != nil {
		return err
	}
	defer rows.Close()
	var count int64
	var last JobWorkstreamHistory
	for rows.Next() {
		var h JobWorkstreamHistory
		if err = rows.Scan(&h.Revision, &h.WorkstreamID, &h.WorkstreamTitle, &h.JobRevision, &h.ActorID, &h.CreatedAt); err != nil {
			return err
		}
		if count == current.Revision || h.Revision != count+1 || h.JobRevision < 1 || h.JobRevision > jobRev || h.JobRevision < last.JobRevision || !validAssociation(h.WorkstreamID, h.WorkstreamTitle) || !validID(h.ActorID) || !validStamp(h.CreatedAt) {
			return unavailable()
		}
		if h.WorkstreamID != "" {
			e, err := readEntry(ctx, tx, project, h.WorkstreamID)
			if err != nil {
				return unavailable()
			}
			if e.Kind != "workstream" {
				return unavailable()
			}
		}
		if h.Revision == 1 && h.WorkstreamID == "" || h.Revision > 1 && last.WorkstreamID == h.WorkstreamID {
			return unavailable()
		}
		last = h
		count = h.Revision
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != current.Revision || last.WorkstreamID != current.WorkstreamID || last.WorkstreamTitle != current.WorkstreamTitle {
		return unavailable()
	}
	return nil
}

// The v3 CHECK and expression index are required for restored section writes
// and bounded editorial reads. Keep their authority with the migration DDL;
// the backup inventory independently validates columns, keys and foreign keys.
func validateSectionSchema(ctx context.Context, tx *sql.Tx) error {
	version, err := readImportSchemaVersion(ctx, tx)
	if err != nil {
		return err
	}
	if err := ValidateImportLatestOccurrenceCatalog(ctx, tx, version); err != nil {
		return err
	}
	if err := ValidateSectionCatalog(ctx, tx, version); err != nil {
		return err
	}
	if version >= 9 {
		ok, err := mapSchemaDefinitionMatches(ctx, tx, "project_map_import_source_proofs", "table", ImportSourceProofSchemaSQL())
		if err != nil {
			return err
		}
		if !ok {
			return unavailable()
		}
	}
	if version >= 10 {
		if err := requireImportFirstCaptureTable(ctx, tx); err != nil {
			return err
		}
	}
	if version >= 11 {
		return requireImportInitialCaptureTable(ctx, tx)
	}
	return nil
}

// ValidateSectionCatalog checks the version-selected section table and editorial
// index without scanning retained rows. Inactive-copy activation uses the same
// catalog proof as snapshot validation before allowing writes.
func ValidateSectionCatalog(ctx context.Context, q mapSchemaReader, version int) error {
	if version < 3 {
		return nil
	}
	index := editorialLegacyIndexDDL
	if version >= 8 {
		index = editorialIndexDDL
	}
	for _, object := range []struct{ name, kind, sql string }{
		{"project_map_entries", "table", mapEntriesSectionDDL()},
		{"project_map_entries_editorial_order", "index", index},
	} {
		ok, err := mapSchemaDefinitionMatches(ctx, q, object.name, object.kind, object.sql)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable()
		}
	}
	// The authenticated table DDL declares only its primary key as unique.
	// A separate unique constraint can reject future writes even when all
	// retained entries are consistent. Non-unique lookup indexes are harmless.
	extraUnique, err := mapExtraUnique(ctx, q, "project_map_entries")
	if err != nil {
		return err
	}
	if extraUnique {
		return unavailable()
	}
	if version >= 12 {
		extraUnique, err := mapExtraUnique(ctx, q, "project_map_entry_history")
		if err != nil {
			return err
		}
		if extraUnique {
			return unavailable()
		}
	}
	return nil
}

// Preserve the strict retained marker spelling while sharing the version
// checks between snapshot sections and import inventory.
func readImportSchemaVersion(ctx context.Context, q mapSchemaReader) (int, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&raw); err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(raw)
	if err != nil || strconv.Itoa(version) != raw || version < 1 || version > 12 {
		return 0, unavailable()
	}
	return version, nil
}
