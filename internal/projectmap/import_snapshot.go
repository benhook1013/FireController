package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

// validateImportSnapshot runs only during operator snapshot inspection. Runtime
// reads and imports never scan all retained source revisions.
func validateImportSnapshot(ctx context.Context, tx *sql.Tx) error {
	return validateImportInventory(ctx, tx, nil, false, nil, nil, nil, nil)
}

type importInventoryReader interface {
	importIdentityReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// seed is non-nil only during the v7 migration; older predecessors may
// also need their first-seen membership seeded.
func validateImportInventory(ctx context.Context, tx importInventoryReader, seed *sql.Conn, seedMembership bool, seedProofs, seedFirstCaptures, seedInitialCaptures, seedLatestOccurrences *sql.Conn) error {
	version, err := readImportSchemaVersion(ctx, tx)
	if err != nil {
		return err
	}
	if version == 1 {
		return nil
	}
	requireMembership := version >= 6
	requireApprovalHistory := version >= 7
	requireInitialCaptures := version >= 11
	requireLatestOccurrences := version >= 12
	var orphans int
	if seed != nil {
		// The newly installed projection is an exact transaction-local
		// replay index. Refuse to treat any preexisting row as history.
		if !requireApprovalHistory {
			return unavailable()
		}
		if err := seed.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_approval_history)`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM project_map_import_sources s LEFT JOIN projects p ON p.id=s.project_id WHERE p.id IS NULL)+
 (SELECT count(*) FROM project_map_import_history h LEFT JOIN project_map_import_sources s ON s.project_id=h.project_id AND s.source_key=h.source_key WHERE s.source_key IS NULL)+
 (SELECT count(*) FROM project_map_import_items i LEFT JOIN project_map_import_sources s ON s.project_id=i.project_id AND s.source_key=i.source_key WHERE s.source_key IS NULL)`).Scan(&orphans); err != nil {
		return err
	}
	if orphans != 0 {
		return unavailable()
	}

	if version >= 4 {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_identities i LEFT JOIN project_map_import_sources s ON s.project_id=i.project_id AND s.source_key=i.source_key WHERE s.source_key IS NULL`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	if version >= 5 {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_approvals a LEFT JOIN project_map_import_identities i USING(project_id,source_key,item_key) WHERE i.item_key IS NULL`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	if requireMembership && !seedMembership {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_membership m
 LEFT JOIN project_map_import_history h ON h.project_id=m.project_id AND h.source_key=m.source_key AND h.revision=m.source_revision
 WHERE h.project_id IS NULL)`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	if requireApprovalHistory && seed == nil {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_approval_history a
 LEFT JOIN project_map_import_history h ON h.project_id=a.project_id AND h.source_key=a.source_key AND h.revision=a.source_revision
 WHERE h.project_id IS NULL)`).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	requireFirstCaptures := version >= 10
	if requireFirstCaptures {
		check := `SELECT EXISTS(SELECT 1 FROM project_map_import_first_captures w
			LEFT JOIN project_map_import_history h ON h.project_id=w.project_id AND h.source_key=w.source_key AND h.revision=w.source_revision
			WHERE h.revision IS NULL)`
		if seedFirstCaptures != nil {
			check = `SELECT EXISTS(SELECT 1 FROM project_map_import_first_captures)`
		}
		if err := tx.QueryRowContext(ctx, check).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}

	if requireInitialCaptures {
		check := `SELECT EXISTS(SELECT 1 FROM project_map_import_initial_captures w
			LEFT JOIN project_map_import_history h ON h.project_id=w.project_id AND h.source_key=w.source_key AND h.revision=w.source_revision
			WHERE h.revision IS NULL)`
		if seedInitialCaptures != nil {
			check = `SELECT EXISTS(SELECT 1 FROM project_map_import_initial_captures)`
		}
		if err := tx.QueryRowContext(ctx, check).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}
	if requireLatestOccurrences {
		check := `SELECT EXISTS(SELECT 1 FROM project_map_import_latest_occurrences w
 LEFT JOIN project_map_import_history h ON h.project_id=w.project_id AND h.source_key=w.source_key AND h.revision=w.source_revision
 WHERE h.revision IS NULL)`
		if seedLatestOccurrences != nil {
			check = `SELECT EXISTS(SELECT 1 FROM project_map_import_latest_occurrences)`
		}
		if err := tx.QueryRowContext(ctx, check).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}
	requireSourceProofs := version >= 9
	if requireSourceProofs {
		check := `SELECT count(*) FROM project_map_import_source_proofs p LEFT JOIN project_map_import_history h USING(project_id,source_key,revision) WHERE h.source_key IS NULL`
		if seedProofs != nil {
			check = `SELECT count(*) FROM project_map_import_source_proofs`
		}
		if err := tx.QueryRowContext(ctx, check).Scan(&orphans); err != nil {
			return err
		}
		if orphans != 0 {
			return unavailable()
		}
	}
	if err := validateImportBindingUniqueness(ctx, tx, (seedProofs != nil || seedFirstCaptures != nil) && requireApprovalHistory); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT
 CASE WHEN typeof(project_id)='text' AND length(CAST(project_id AS BLOB))<=?*`+importTextStorageScale+` THEN project_id END,
 CASE WHEN typeof(source_key)='text' AND length(CAST(source_key AS BLOB))<=128*`+importTextStorageScale+` THEN source_key END
 FROM project_map_import_sources ORDER BY project_id,source_key`, maxProjectMapIDBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var project, source sql.NullString
		if err = rows.Scan(&project, &source); err != nil {
			return err
		}
		if !project.Valid || !validID(project.String) || !source.Valid || !importKey.MatchString(source.String) {
			return unavailable()
		}
		if err = validateImportHistory(ctx, tx, project.String, source.String, version >= 4, version >= 5, requireMembership, requireApprovalHistory, seed, seedMembership, requireSourceProofs, seedProofs, requireFirstCaptures, seedFirstCaptures, requireInitialCaptures, seedInitialCaptures, requireLatestOccurrences, seedLatestOccurrences); err != nil {
			return err
		}
	}
	return rows.Err()
}

// A canonical identity table enforces uniqueness across source keys within
// each project. Startup also checks every live binding against its exact
// identity, so only that combination can replace a catalog-wide duplicate scan.
func validateImportBindingUniqueness(ctx context.Context, tx importInventoryReader, startupWithBindingChecks bool) error {
	if startupWithBindingChecks {
		exact, err := mapSchemaDefinitionMatches(ctx, tx, "project_map_import_identities", "table", ImportIdentitySchemaSQL())
		if err != nil {
			return err
		}
		if exact {
			return nil
		}
	}
	var duplicate int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM project_map_import_items GROUP BY project_id,entry_id HAVING count(*)>1 LIMIT 1`).Scan(&duplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		return unavailable()
	}
	return err
}

func validateImportHistory(ctx context.Context, tx importInventoryReader, project, source string, requireIdentities, requireApprovals, requireMembership, requireApprovalHistory bool, seed *sql.Conn, seedMembership, requireSourceProofs bool, seedProofs *sql.Conn, requireFirstCaptures bool, seedFirstCaptures *sql.Conn, requireInitialCaptures bool, seedInitialCaptures *sql.Conn, requireLatestOccurrences bool, seedLatestOccurrences *sql.Conn) error {
	current, err := readImportRecord(ctx, tx, project, source, 0)
	if err != nil {
		return err
	}
	var repository int64
	if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision,
 CASE WHEN typeof(actor_id)='text' AND length(CAST(actor_id AS BLOB))<=128*`+importTextStorageScale+` THEN actor_id END,
 CASE WHEN typeof(worker_id)='text' AND length(CAST(worker_id AS BLOB))<=128*`+importTextStorageScale+` THEN worker_id END,
 CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=64*`+importTextStorageScale+` THEN created_at END,
 CASE WHEN typeof(record_json)='text' AND octet_length(record_json)<=?*`+importTextStorageScale+` THEN record_json END FROM project_map_import_history WHERE project_id=? AND source_key=? ORDER BY revision`, MaxImportRecordBytes, project, source)
	if err != nil {
		return err
	}
	defer rows.Close()
	latest := map[string]ImportMapping{}
	var firstOrder []ImportMapping
	previousDoc := ImportDocument{}
	var count, expectedApprovals, expectedFirstCaptures, expectedInitialCaptures int64
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rev int64
		var storedActor, storedWorker, storedAt, raw sql.NullString
		if err = rows.Scan(&rev, &storedActor, &storedWorker, &storedAt, &raw); err != nil {
			return err
		}
		if !storedActor.Valid || !storedWorker.Valid || !storedAt.Valid || !raw.Valid {
			return unavailable()
		}
		actor, worker, at := storedActor.String, storedWorker.String, storedAt.String
		record, err := decodeImportRecord(raw.String)
		if err != nil {
			return err
		}
		if count == current.Revision || rev != count+1 || record.Revision != rev || record.SourceKey != source || record.ActorID != actor || record.WorkerID != worker || record.CreatedAt != at || record.Document.Source.RepositoryID != repository || count > 0 && sameImportDocument(previousDoc, record.Document) {
			return unavailable()
		}
		if err := requireImportHistoryWorker(ctx, tx, project, worker); err != nil {
			return err
		}
		var latestPredecessors []int64
		if seedLatestOccurrences != nil {
			latestPredecessors = make([]int64, len(record.Mappings))
		}
		for n, m := range record.Mappings {
			item := record.Document.Entries[n]
			previous, existed := latest[m.SourceKey]
			switch {
			case seed != nil:
				previous, existed, err = readImportApprovalHistory(ctx, tx, project, source, m.SourceKey, 0)
			case requireApprovalHistory:
				previous, existed, err = readImportApprovalHistoryBefore(ctx, tx, project, source, m.SourceKey, rev)
			}
			if err != nil {
				return err
			}
			captured, err := readCapturedEntryRevision(ctx, tx, project, m.EntryID, m.EntryRevision)
			if err != nil {
				return mappedEntryError(err)
			}
			if !validImportCaptureTransition(previous, existed, m, item.ExpectedRevision, actor, captured.ActorID) ||
				!equalEditable(editable(captured.State), item.Entry) {
				return unavailable()
			}
			// The first capture of a noninitial revision must have an exact
			// predecessor, whether an import or an editor authored it. A
			// later provenance-only capture does not repeat its transition.
			if m.EntryRevision > 1 && (!existed || previous.EntryRevision != m.EntryRevision) {
				if err := verifyCapturedEntryPredecessor(ctx, tx, project, m, captured.State); err != nil {
					return err
				}
			}
			if requireInitialCaptures && !existed {
				if seedInitialCaptures != nil {
					if err := insertImportInitialCapture(ctx, seedInitialCaptures, project, source, m); err != nil {
						return err
					}
				} else {
					initial, found, err := readImportInitialCapture(ctx, tx, project, source, m.SourceKey)
					if err != nil {
						return err
					}
					if !found || initial != m {
						return unavailable()
					}
					expectedInitialCaptures++
				}
			}
			if requireMembership && !existed {
				switch {
				case seed != nil && seedMembership:
					if _, err := seed.ExecContext(ctx, insertImportMembership, project, source, m.SourceKey, m.EntryID, m.SourceRevision); err != nil {
						return err
					}
				case requireApprovalHistory:
					if err := verifyImportMembership(ctx, tx, project, source, m); err != nil {
						return err
					}
				default:
					firstOrder = append(firstOrder, m)
				}
			}
			if requireApprovalHistory {
				if seed != nil {
					if err := recordImportApprovalHistory(ctx, seed, project, source, m); err != nil {
						return err
					}
				} else {
					got, exists, err := readImportApprovalHistory(ctx, tx, project, source, m.SourceKey, rev)
					if err != nil {
						return err
					}
					if !exists || got != m {
						return unavailable()
					}
					expectedApprovals++
				}
			}
			if requireFirstCaptures && m.EntryRevision > 1 {
				if seedFirstCaptures != nil {
					if !existed || previous.EntryRevision != m.EntryRevision {
						if err := insertImportFirstCapture(ctx, seedFirstCaptures, project, source, m); err != nil {
							return err
						}
					}
				} else {
					first, err := readImportFirstCapture(ctx, tx, project, source, m)
					if err != nil {
						return err
					}
					if first.SourceRevision == m.SourceRevision {
						expectedFirstCaptures++
					}
				}
			}
			if latestPredecessors != nil && existed {
				latestPredecessors[n] = previous.SourceRevision
			}
			if !requireApprovalHistory {
				latest[m.SourceKey] = m
			}
		}
		if requireSourceProofs {
			proof := importSourceProof(raw.String, actor, worker, at)
			if seedProofs != nil {
				if err := insertImportSourceProof(ctx, seedProofs, project, source, rev, proof); err != nil {
					return err
				}
			} else {
				var digest sql.NullString
				err := tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(record_sha256)='text' AND octet_length(record_sha256)=64*`+importTextStorageScale+` THEN record_sha256 END FROM project_map_import_source_proofs WHERE project_id=? AND source_key=? AND revision=?`, project, source, rev).Scan(&digest)
				if errors.Is(err, sql.ErrNoRows) {
					return unavailable()
				}
				if err != nil {
					return err
				}
				if !digest.Valid || digest.String != proof {
					return unavailable()
				}
			}
		}
		if seedLatestOccurrences != nil {
			for n, m := range record.Mappings {
				if err := advanceImportLatestOccurrence(ctx, seedLatestOccurrences, project, source, m.SourceKey, latestPredecessors[n], m.SourceRevision); err != nil {
					return err
				}
			}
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
	if requireApprovalHistory && seed == nil {
		var actualApprovals int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_approval_history WHERE project_id=? AND source_key=?`, project, source).Scan(&actualApprovals); err != nil {
			return err
		}
		if actualApprovals != expectedApprovals {
			return unavailable()
		}
	}
	if requireFirstCaptures && seedFirstCaptures == nil {
		var actual int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_first_captures WHERE project_id=? AND source_key=?`, project, source).Scan(&actual); err != nil {
			return err
		}
		if actual != expectedFirstCaptures {
			return unavailable()
		}
	}
	if requireInitialCaptures && seedInitialCaptures == nil {
		var actual int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_initial_captures WHERE project_id=? AND source_key=?`, project, source).Scan(&actual); err != nil {
			return err
		}
		if actual != expectedInitialCaptures {
			return unavailable()
		}
	}
	bindings, err := tx.QueryContext(ctx, `SELECT CASE WHEN typeof(item_key)='text' AND length(CAST(item_key AS BLOB))<=128*`+importTextStorageScale+` THEN item_key END,
		`+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+`
		FROM project_map_import_items WHERE project_id=? AND source_key=? ORDER BY item_key COLLATE BINARY`, importApprovalEntryIDBytes, project, source)
	if err != nil {
		return err
	}
	defer bindings.Close()
	seen := 0
	var previousItem string
	for bindings.Next() {
		var key, id sql.NullString
		var entryRev, sourceRev sql.NullInt64
		if err = bindings.Scan(&key, &id, &entryRev, &sourceRev); err != nil {
			return err
		}
		if !key.Valid || !importKey.MatchString(key.String) || !id.Valid || !entryID.MatchString(id.String) ||
			!entryRev.Valid || entryRev.Int64 < 1 || !sourceRev.Valid || sourceRev.Int64 < 1 {
			return unavailable()
		}
		m := ImportMapping{SourceKey: key.String, EntryID: id.String, EntryRevision: entryRev.Int64, SourceRevision: sourceRev.Int64}
		// Count distinct bindings even if a retained table does not enforce
		// its canonical key. Require strictly ascending binary item keys.
		if seen > 0 && m.SourceKey <= previousItem {
			return unavailable()
		}
		previousItem = m.SourceKey
		expected, exists := latest[m.SourceKey]
		if requireApprovalHistory {
			expected, exists, err = readImportApprovalHistory(ctx, tx, project, source, m.SourceKey, 0)
			if err != nil {
				return err
			}
			if err := verifyImportBindingIndexes(ctx, tx, project, source, m); err != nil {
				return err
			}
		}
		if !exists || m != expected {
			return unavailable()
		}
		if requireLatestOccurrences {
			// The history rows and their cardinality were proved against
			// every canonical record. Seek the latest; never accumulate
			// all accepted items in memory.
			got, present, err := readImportLatestOccurrence(ctx, tx, project, source, expected.SourceKey)
			if err != nil {
				return err
			}
			if !present || got != expected.SourceRevision {
				return unavailable()
			}
		}
		if _, _, err := readCoherentMappedEntry(ctx, tx, project, m); err != nil {
			return err
		}
		seen++
	}
	if err = bindings.Err(); err != nil {
		return err
	}
	if requireLatestOccurrences {
		var actual int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_latest_occurrences WHERE project_id=? AND source_key=?`, project, source).Scan(&actual); err != nil {
			return err
		}
		if actual != seen {
			return unavailable()
		}
	}
	if requireApprovalHistory {
		return verifySeededImportCardinality(ctx, tx, project, source, seen)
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

	if requireMembership {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM project_map_import_membership WHERE project_id=? AND source_key=?`, project, source).Scan(&seen); err != nil {
			return err
		}
		if seen != len(firstOrder) {
			return unavailable()
		}
		for _, expected := range firstOrder {
			if err := verifyImportMembership(ctx, tx, project, source, expected); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyImportMembership(ctx context.Context, tx importInventoryReader, project, source string, expected ImportMapping) error {
	id, rev, exists, err := readImportMembership(ctx, tx, project, source, expected.SourceKey)
	if err != nil {
		return err
	}
	if !exists || id != expected.EntryID || rev != expected.SourceRevision {
		return unavailable()
	}
	return nil
}

func verifyImportBindingIndexes(ctx context.Context, tx importInventoryReader, project, source string, expected ImportMapping) error {
	id, exists, err := readImportIdentity(ctx, tx, project, source, expected.SourceKey)
	if err != nil {
		return err
	}
	if !exists || id != expected.EntryID {
		return unavailable()
	}
	approval, exists, err := readImportApproval(ctx, tx, project, source, expected.SourceKey)
	if err != nil {
		return err
	}
	if !exists || approval != expected {
		return unavailable()
	}
	return nil
}

func verifySeededImportCardinality(ctx context.Context, tx importInventoryReader, project, source string, expected int) error {
	// Each live binding has already matched a distinct projected item. Equal
	// inventory counts also rule out omitted or unreferenced bindings.
	for _, query := range []string{
		`SELECT count(*) FROM (SELECT item_key FROM project_map_import_approval_history WHERE project_id=? AND source_key=? GROUP BY item_key)`,
		`SELECT count(*) FROM project_map_import_identities WHERE project_id=? AND source_key=?`,
		`SELECT count(*) FROM project_map_import_approvals WHERE project_id=? AND source_key=?`,
		`SELECT count(*) FROM project_map_import_membership WHERE project_id=? AND source_key=?`,
	} {
		var count int
		if err := tx.QueryRowContext(ctx, query, project, source).Scan(&count); err != nil {
			return err
		}
		if count != expected {
			return unavailable()
		}
	}
	return nil
}

// An import-created entry and a guarded revision increment belong to the
// import actor. An unchanged capture can retain another writer's provenance.
func validImportCaptureTransition(previous ImportMapping, exists bool, current ImportMapping, expected int64, importActor, entryActor string) bool {
	if !exists {
		return expected == 0 && current.EntryRevision == 1 && importActor == entryActor
	}
	if current.EntryID != previous.EntryID || current.EntryRevision < previous.EntryRevision {
		return false
	}
	if expected == 0 {
		return current.EntryRevision == previous.EntryRevision
	}
	return expected >= previous.EntryRevision && (current.EntryRevision == expected || current.EntryRevision == expected+1 && importActor == entryActor)
}

// Retained attribution must refer to a worker in the recorded project; retired
// workers remain valid historical identities.
func requireImportHistoryWorker(ctx context.Context, q importIdentityReader, project, worker string) error {
	var exists int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM workers WHERE project_id=? AND id=?`, project, worker).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailable()
	}
	return err
}
