package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

// ImportIdentitySchemaSQL is the canonical project_map v4 identity index.
func ImportIdentitySchemaSQL() string {
	return `CREATE TABLE project_map_import_identities (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,item_key),
 UNIQUE(project_id,entry_id),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 );`
}

const insertImportIdentity = `INSERT INTO project_map_import_identities(project_id,source_key,item_key,entry_id) VALUES(?,?,?,?)`

type importIdentityReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readImportIdentity(ctx context.Context, q importIdentityReader, project, source, key string) (string, bool, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT entry_id FROM project_map_import_identities WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !entryID.MatchString(id) {
		return "", false, unavailable()
	}
	return id, true, nil
}

// Only the exclusive migration reads history. Process one bounded canonical
// row at a time using its indexed key; live preview/apply never scan history.
func backfillImportIndexes(ctx context.Context, c *sql.Conn, requireIdentities bool) error {
	var project, source string
	var revision, repository int64
	var previousDoc ImportDocument
	for {
		var nextProject, nextSource string
		var nextRevision int64
		var storedActor, storedWorker, storedAt, raw sql.NullString
		err := c.QueryRowContext(ctx, `SELECT project_id,source_key,revision,
 CASE WHEN length(CAST(actor_id AS BLOB))<=128 THEN actor_id END,
 CASE WHEN length(CAST(worker_id AS BLOB))<=128 THEN worker_id END,
 CASE WHEN length(CAST(created_at AS BLOB))<=64 THEN created_at END,
 CASE WHEN length(CAST(record_json AS BLOB))<=? THEN record_json END
 FROM project_map_import_history WHERE (project_id,source_key,revision)>(?,?,?)
 ORDER BY project_id,source_key,revision LIMIT 1`, MaxImportRecordBytes, project, source, revision).Scan(&nextProject, &nextSource, &nextRevision, &storedActor, &storedWorker, &storedAt, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return verifyImportApprovalBackfill(ctx, c)
		}
		if err != nil {
			return err
		}
		if !storedActor.Valid || !storedWorker.Valid || !storedAt.Valid || !raw.Valid {
			return unavailable()
		}
		actor, worker, at := storedActor.String, storedWorker.String, storedAt.String
		// A source starts at revision one, and every subsequent retained
		// revision must follow it without gaps, as in snapshot inspection.
		expected := int64(1)
		sameSource := project == nextProject && source == nextSource
		if sameSource {
			expected = revision + 1
		}
		if nextRevision != expected {
			return unavailable()
		}
		record, err := decodeImportRecord(raw.String)
		if err != nil || record.SourceKey != nextSource || record.Revision != nextRevision || record.ActorID != actor || record.WorkerID != worker || record.CreatedAt != at {
			return unavailable()
		}
		if project != nextProject {
			err = c.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, nextProject).Scan(&repository)
			if errors.Is(err, sql.ErrNoRows) {
				return unavailable()
			}
			if err != nil {
				return err
			}
		}
		if record.Document.Source.RepositoryID != repository || sameSource && sameImportDocument(previousDoc, record.Document) {
			return unavailable()
		}
		if err := requireImportHistoryWorker(ctx, c, nextProject, worker); err != nil {
			return err
		}
		for n, m := range record.Mappings {
			captured, err := readCapturedEntryRevision(ctx, c, nextProject, m.EntryID, m.EntryRevision)
			if err != nil {
				return mappedEntryError(err)
			}
			if !equalEditable(editable(captured.State), record.Document.Entries[n].Entry) {
				return unavailable()
			}
			id, exists, err := readImportIdentity(ctx, c, nextProject, nextSource, m.SourceKey)
			if err != nil {
				return err
			}
			if exists && id != m.EntryID {
				return unavailable()
			}
			if !exists {
				if requireIdentities {
					return unavailable()
				}
				if _, err := c.ExecContext(ctx, insertImportIdentity, nextProject, nextSource, m.SourceKey, m.EntryID); err != nil {
					return err
				}
			}
			previous, approved, err := readImportApproval(ctx, c, nextProject, nextSource, m.SourceKey)
			if err != nil {
				return err
			}
			if !validImportCaptureTransition(previous, approved, m, record.Document.Entries[n].ExpectedRevision, actor, captured.ActorID) {
				return unavailable()
			}
			if err := advanceImportApproval(ctx, c, nextProject, nextSource, m); err != nil {
				return err
			}
		}
		project, source, revision = nextProject, nextSource, nextRevision
		previousDoc = record.Document
	}
}

// ImportMembershipSchemaSQL is the v6 witness derived from the first canonical
// source-history occurrence. It has no dependency on the mutable import catalog.
func ImportMembershipSchemaSQL() string {
	return `CREATE TABLE project_map_import_membership (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 UNIQUE(project_id,entry_id),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE
 );`
}

const insertImportMembership = `INSERT INTO project_map_import_membership(project_id,source_key,item_key,entry_id,source_revision) VALUES(?,?,?,?,?)`

func readImportMembership(ctx context.Context, q importIdentityReader, project, source, key string) (string, int64, bool, error) {
	var id string
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT entry_id,source_revision FROM project_map_import_membership WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&id, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	if !entryID.MatchString(id) || revision < 1 {
		return "", 0, false, unavailable()
	}
	return id, revision, true, nil
}
