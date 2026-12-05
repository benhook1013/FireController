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

func readImportApproval(ctx context.Context, q importIdentityReader, project, source, key string) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: key}
	err := q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approvals WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if !entryID.MatchString(m.EntryID) || m.EntryRevision < 1 || m.SourceRevision < 1 {
		return m, false, unavailable()
	}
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
	var firstEntry string
	var firstRevision, entryRevision int64
	var sameActor bool
	err := q.QueryRowContext(ctx, `SELECT a.entry_id,a.source_revision,a.entry_revision,
		h.actor_id IS NOT NULL AND e.actor_id IS NOT NULL AND h.actor_id=e.actor_id
		FROM project_map_import_approval_history a
		LEFT JOIN project_map_import_history h ON h.project_id=a.project_id AND h.source_key=a.source_key AND h.revision=a.source_revision
		LEFT JOIN project_map_entry_history e ON e.project_id=a.project_id AND e.entry_id=a.entry_id AND e.revision=a.entry_revision
		WHERE a.project_id=? AND a.source_key=? AND a.item_key=? ORDER BY a.source_revision LIMIT 1`, project, source, key).Scan(&firstEntry, &firstRevision, &entryRevision, &sameActor)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailable()
	}
	if err != nil {
		return err
	}
	if firstEntry != entry || firstRevision != revision || entryRevision != 1 || !sameActor {
		return unavailable()
	}
	return nil
}

func readImportApprovalHistory(ctx context.Context, q importIdentityReader, project, source, key string, revision int64) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: key}
	var err error
	if revision == 0 {
		err = q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? ORDER BY source_revision DESC LIMIT 1`, project, source, key).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	} else {
		err = q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=?`, project, source, key, revision).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if !entryID.MatchString(m.EntryID) || m.EntryRevision < 1 || m.SourceRevision < 1 {
		return m, false, unavailable()
	}
	return m, true, nil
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

func verifyImportSourceProof(ctx context.Context, q importIdentityReader, project, source string, rev int64) error {
	var raw, actor, worker, at, digest sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(h.record_json AS BLOB))<=? THEN h.record_json END,CASE WHEN length(CAST(h.actor_id AS BLOB))<=128 THEN h.actor_id END,CASE WHEN length(CAST(h.worker_id AS BLOB))<=128 THEN h.worker_id END,CASE WHEN length(CAST(h.created_at AS BLOB))<=64 THEN h.created_at END,CASE WHEN length(CAST(p.record_sha256 AS BLOB))=64 THEN p.record_sha256 END
 FROM project_map_import_history h LEFT JOIN project_map_import_source_proofs p USING(project_id,source_key,revision)
 WHERE h.project_id=? AND h.source_key=? AND h.revision=?`, MaxImportRecordBytes, project, source, rev).Scan(&raw, &actor, &worker, &at, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailable()
	}
	if err != nil {
		return err
	}
	if !raw.Valid || !actor.Valid || !worker.Valid || !at.Valid || !digest.Valid || digest.String != importSourceProof(raw.String, actor.String, worker.String, at.String) {
		return unavailable()
	}
	return nil
}
