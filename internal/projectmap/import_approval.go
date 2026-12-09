package projectmap

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
)

// ImportApprovalSchemaSQL is the canonical v5 latest approval inventory. It is
// derived independently from the immutable source history, not the mutable
// pointer it protects. Omission from one revision does not erase an approval.
func ImportApprovalSchemaSQL() string {
	return `CREATE TABLE project_map_import_approvals (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key,item_key) REFERENCES project_map_import_identities(project_id,source_key,item_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 );`
}

const importApprovalEntryIDProjection = `CASE WHEN typeof(entry_id)='text' AND octet_length(entry_id)<=?*` + importTextStorageScale + ` THEN entry_id END`
const importEntryRevisionProjection = `CASE WHEN typeof(entry_revision)='integer' THEN entry_revision END`
const importSourceRevisionProjection = `CASE WHEN typeof(source_revision)='integer' THEN source_revision END`
const importApprovalRevisionsProjection = importEntryRevisionProjection + "," + importSourceRevisionProjection
const importApprovalEntryIDBytes = len("map_entry_") + 32

func readImportApproval(ctx context.Context, q importIdentityReader, project, source, key string) (ImportMapping, bool, error) {
	return decodeImportMapping(key, q.QueryRowContext(ctx, `SELECT `+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+` FROM project_map_import_approvals WHERE project_id=? AND source_key=? AND item_key=?`, importApprovalEntryIDBytes, project, source, key))
}

func decodeImportMapping(key string, row *sql.Row) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: key}
	var id sql.NullString
	var entryRev, sourceRev sql.NullInt64
	err := row.Scan(&id, &entryRev, &sourceRev)
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if !id.Valid || !entryID.MatchString(id.String) || !entryRev.Valid || entryRev.Int64 < 1 || !sourceRev.Valid || sourceRev.Int64 < 1 {
		return m, false, unavailable()
	}
	m.EntryID, m.EntryRevision, m.SourceRevision = id.String, entryRev.Int64, sourceRev.Int64
	return m, true, nil
}

type importApprovalWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func advanceImportApproval(ctx context.Context, q importApprovalWriter, project, source string, m ImportMapping) error {
	result, err := q.ExecContext(ctx, `INSERT INTO project_map_import_approvals(project_id,source_key,item_key,entry_id,entry_revision,source_revision) VALUES(?,?,?,?,?,?)
 ON CONFLICT(project_id,source_key,item_key) DO UPDATE SET entry_revision=excluded.entry_revision,source_revision=excluded.source_revision
 WHERE entry_id=excluded.entry_id AND source_revision<excluded.source_revision AND entry_revision<=excluded.entry_revision`, project, source, m.SourceKey, m.EntryID, m.EntryRevision, m.SourceRevision)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return unavailable()
	}
	return nil
}

func verifyImportApprovalBackfill(ctx context.Context, c *sql.Conn) error {
	// Require exact coincidence with both retained indexes after rebuilding
	// from history rather than copying potentially stale live bindings.
	var matches bool
	err := c.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM project_map_import_sources s
 LEFT JOIN project_map_import_history h ON h.project_id=s.project_id AND h.source_key=s.source_key AND h.revision=s.revision
 WHERE h.record_json IS NOT s.record_json OR EXISTS (
 SELECT 1 FROM project_map_import_history newer WHERE newer.project_id=s.project_id AND newer.source_key=s.source_key AND newer.revision>s.revision
 )
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_items i LEFT JOIN project_map_import_approvals a USING(project_id,source_key,item_key)
 WHERE a.entry_id IS NOT i.entry_id OR a.entry_revision IS NOT i.entry_revision OR a.source_revision IS NOT i.source_revision
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_approvals a LEFT JOIN project_map_import_items i USING(project_id,source_key,item_key)
 WHERE i.item_key IS NULL
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_identities i LEFT JOIN project_map_import_approvals a USING(project_id,source_key,item_key)
 WHERE a.entry_id IS NOT i.entry_id
 )`).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return unavailable()
	}
	return nil
}

const importApprovalRevisionIndexDDL = `CREATE INDEX project_map_approval_source_revision ON project_map_import_approval_history(project_id,source_key,source_revision)`

// ImportApprovalHistorySchemaSQL is the canonical v7 immutable per-item view
// of the mappings in each retained source revision. The key also serves the
// runtime latest-approval seek without loading an old source document.
func ImportApprovalHistorySchemaSQL() string {
	return `CREATE TABLE project_map_import_approval_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key,source_revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision)
 );`
}

func recordImportApprovalHistory(ctx context.Context, q importApprovalWriter, project, source string, m ImportMapping) error {
	_, err := q.ExecContext(ctx, `INSERT INTO project_map_import_approval_history(project_id,source_key,item_key,source_revision,entry_id,entry_revision) VALUES(?,?,?,?,?,?)`, project, source, m.SourceKey, m.SourceRevision, m.EntryID, m.EntryRevision)
	return err
}

func verifyFirstImportApproval(ctx context.Context, q importIdentityReader, project, source, key, entry string, revision int64) error {
	var firstEntry sql.NullString
	var firstRevision, entryRevision sql.NullInt64
	var sameActor bool
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(a.entry_id)='text' AND octet_length(a.entry_id)<=?*`+importTextStorageScale+` THEN a.entry_id END,
		CASE WHEN typeof(a.source_revision)='integer' THEN a.source_revision END,
		CASE WHEN typeof(a.entry_revision)='integer' THEN a.entry_revision END,
		CASE WHEN typeof(h.actor_id)='text' AND octet_length(h.actor_id)<=128*`+importTextStorageScale+`
			AND typeof(e.actor_id)='text' AND octet_length(e.actor_id)<=128*`+importTextStorageScale+`
			THEN h.actor_id=e.actor_id ELSE 0 END
		FROM project_map_import_approval_history a
		LEFT JOIN project_map_import_history h ON h.project_id=a.project_id AND h.source_key=a.source_key AND h.revision=a.source_revision
		LEFT JOIN project_map_entry_history e ON e.project_id=a.project_id AND e.entry_id=a.entry_id AND e.revision=a.entry_revision
		WHERE a.project_id=? AND a.source_key=? AND a.item_key=? ORDER BY a.source_revision LIMIT 1`, importApprovalEntryIDBytes, project, source, key).Scan(&firstEntry, &firstRevision, &entryRevision, &sameActor)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailable()
	}
	if err != nil {
		return err
	}
	if !firstEntry.Valid || firstEntry.String != entry || !firstRevision.Valid || firstRevision.Int64 != revision || !entryRevision.Valid || entryRevision.Int64 != 1 || !sameActor {
		return unavailable()
	}
	return nil
}

func readImportApprovalHistory(ctx context.Context, q importIdentityReader, project, source, key string, revision int64) (ImportMapping, bool, error) {
	if revision == 0 {
		return decodeImportMapping(key, q.QueryRowContext(ctx, `SELECT `+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+` FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? ORDER BY source_revision DESC LIMIT 1`, importApprovalEntryIDBytes, project, source, key))
	}
	return decodeImportMapping(key, q.QueryRowContext(ctx, `SELECT `+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+` FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=?`, importApprovalEntryIDBytes, project, source, key, revision))
}

// readImportApprovalHistoryBefore seeks the preceding decision for one item,
// using the same exact project/source/item key as its current binding.
func readImportApprovalHistoryBefore(ctx context.Context, q importIdentityReader, project, source, key string, before int64) (ImportMapping, bool, error) {
	return decodeImportMapping(key, q.QueryRowContext(ctx, `SELECT `+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+`
		FROM project_map_import_approval_history
		WHERE project_id=? AND source_key=? AND item_key=? AND source_revision<?
		ORDER BY source_revision DESC LIMIT 1`, importApprovalEntryIDBytes, project, source, key, before))
}

// ImportSourceProofSchemaSQL separates canonical history bytes from their
// transactionally maintained integrity witness. Mapping and entry witnesses
// still have their own exact indexes and corresponding foreign keys.
func ImportSourceProofSchemaSQL() string {
	return `CREATE TABLE project_map_import_source_proofs (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 record_sha256 TEXT NOT NULL CHECK(length(record_sha256)=64),
 PRIMARY KEY(project_id,source_key,revision),
 FOREIGN KEY(project_id,source_key,revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE
 );`
}

func importSourceProof(raw, actor, worker, at string) string {
	h := sha256.New()
	for _, field := range []string{raw, actor, worker, at} {
		io.WriteString(h, strconv.Itoa(len(field)))
		io.WriteString(h, ":")
		io.WriteString(h, field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func insertImportSourceProof(ctx context.Context, q importApprovalWriter, project, source string, rev int64, proof string) error {
	// Preserve the pinned v9 physical layout. New writes and both verifier
	// projections impose the byte-exact digest bound independently.
	if len(proof) != 64 {
		return unavailable()
	}
	_, err := q.ExecContext(ctx, `INSERT INTO project_map_import_source_proofs(project_id,source_key,revision,record_sha256) VALUES(?,?,?,?)`, project, source, rev, proof)
	return err
}
