package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
)

func readImportMapping(ctx context.Context, tx *sql.Tx, project, source, key string) (ImportMapping, bool, error) {
	return decodeImportMapping(key, tx.QueryRowContext(ctx, `SELECT `+importApprovalEntryIDProjection+`,`+importApprovalRevisionsProjection+` FROM project_map_import_items WHERE project_id=? AND source_key=? AND item_key=?`, importApprovalEntryIDBytes, project, source, key))
}
func mappedEntryError(err error) error {
	var classified *core.Error
	if errors.As(err, &classified) && classified.Code == "not_found" {
		return unavailable()
	}
	return err
}

// A mapped live entry may be newer than the approved import after an ordinary
// editorial update, but it must still match its own retained immutable state.
func readCoherentMappedEntry(ctx context.Context, tx importIdentityReader, project string, m ImportMapping) (Entry, Revision, error) {
	current, err := readEntry(ctx, tx, project, m.EntryID)
	if err != nil {
		return Entry{}, Revision{}, mappedEntryError(err)
	}
	if current.Revision < m.EntryRevision {
		return Entry{}, Revision{}, unavailable()
	}
	var newer bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision>?)`, project, current.ID, current.Revision).Scan(&newer); err != nil {
		return Entry{}, Revision{}, err
	}
	if newer {
		return Entry{}, Revision{}, unavailable()
	}
	history, err := readCapturedEntryRevision(ctx, tx, project, current.ID, current.Revision)
	if err != nil {
		return Entry{}, Revision{}, mappedEntryError(err)
	}
	if history.State.CreatedAt != current.CreatedAt || history.State.UpdatedAt != current.UpdatedAt || !equalEditable(editable(history.State), editable(current)) {
		return Entry{}, Revision{}, unavailable()
	}
	return current, history, nil
}

func decodeImportRecord(raw string) (ImportRecord, error) {
	var record ImportRecord
	if len(raw) > MaxImportRecordBytes || strictjson.Decode([]byte(raw), &record) != nil || record.Revision < 1 || !importKey.MatchString(record.SourceKey) || record.SourceKey != record.Document.Source.Key || !validID(record.ActorID) || !validID(record.WorkerID) || !validStamp(record.CreatedAt) {
		return record, unavailable()
	}
	normalized, err := NormalizeImportDocument(record.Document)
	if err != nil || !sameImportDocument(normalized, record.Document) || len(record.Mappings) != len(record.Document.Entries) {
		return record, unavailable()
	}
	seen := map[string]bool{}
	for n, m := range record.Mappings {
		if m.SourceKey != record.Document.Entries[n].SourceKey || !entryID.MatchString(m.EntryID) || seen[m.EntryID] || m.EntryRevision < 1 || m.SourceRevision != record.Revision {
			return record, unavailable()
		}
		seen[m.EntryID] = true
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return record, unavailable()
	}
	return record, nil
}

// The CASE branch bounds both stored values before SQLite compares them.
const compareBoundedImportHeadJSON = `CASE WHEN typeof(s.record_json)='text' AND typeof(h.record_json)='text'
 AND octet_length(s.record_json)<=?1*` + importTextStorageScale + ` AND octet_length(h.record_json)<=?1*` + importTextStorageScale + `
 THEN s.record_json=h.record_json COLLATE BINARY ELSE 0 END`

// importRecordRow projects the bounded raw columns before Go receives JSON.
func importRecordRow(ctx context.Context, tx importIdentityReader, project, source string, revision int64) *sql.Row {
	if revision == 0 {
		// Scalar pointer and latest immutable source record must agree even on
		// ordinary reads. This stays bounded to one record, not its whole history.
		return tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(s.revision)='integer' THEN s.revision END,CASE WHEN (`+compareBoundedImportHeadJSON+`) AND NOT EXISTS (SELECT 1 FROM project_map_import_history newer WHERE newer.project_id=s.project_id AND newer.source_key=s.source_key AND newer.revision>s.revision) THEN s.record_json ELSE NULL END,
 CASE WHEN typeof(h.actor_id)='text' AND length(CAST(h.actor_id AS BLOB))<=128*`+importTextStorageScale+` THEN h.actor_id END,
 CASE WHEN typeof(h.worker_id)='text' AND length(CAST(h.worker_id AS BLOB))<=128*`+importTextStorageScale+` THEN h.worker_id END,
 CASE WHEN typeof(h.created_at)='text' AND length(CAST(h.created_at AS BLOB))<=64*`+importTextStorageScale+` THEN h.created_at END FROM project_map_import_sources s LEFT JOIN project_map_import_history h ON h.project_id=s.project_id AND h.source_key=s.source_key AND h.revision=s.revision WHERE s.project_id=?2 AND s.source_key=?3`, MaxImportRecordBytes, project, source)
	}
	return tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(revision)='integer' THEN revision END,CASE WHEN typeof(record_json)='text' AND octet_length(record_json)<=?*`+importTextStorageScale+` THEN record_json ELSE NULL END,
 CASE WHEN typeof(actor_id)='text' AND length(CAST(actor_id AS BLOB))<=128*`+importTextStorageScale+` THEN actor_id END,
 CASE WHEN typeof(worker_id)='text' AND length(CAST(worker_id AS BLOB))<=128*`+importTextStorageScale+` THEN worker_id END,
 CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=64*`+importTextStorageScale+` THEN created_at END FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=?`, MaxImportRecordBytes, project, source, revision)
}
func readImportRecord(ctx context.Context, tx importIdentityReader, project, source string, revision int64) (ImportRecord, error) {
	return readRetainedImportRecord(ctx, tx, project, source, revision, false)
}

func readRetainedImportRecord(ctx context.Context, tx importIdentityReader, project, source string, revision int64, requireProof bool) (ImportRecord, error) {
	var raw sql.NullString
	var rawRevision sql.NullInt64
	var actor, worker, at sql.NullString
	err := importRecordRow(ctx, tx, project, source, revision).Scan(&rawRevision, &raw, &actor, &worker, &at)
	if errors.Is(err, sql.ErrNoRows) {
		if revision == 0 {
			return ImportRecord{}, missingImportSource(ctx, tx, project, source, requireProof)
		}
		var head, newest sql.NullInt64
		// A present malformed pointer projects zero, not NULL (absence).
		lookupErr := tx.QueryRowContext(ctx, `SELECT
			(SELECT CASE WHEN typeof(revision)='integer' THEN revision ELSE 0 END FROM project_map_import_sources WHERE project_id=?1 AND source_key=?2),
			(SELECT CASE WHEN typeof(revision)='integer' THEN revision ELSE 0 END FROM project_map_import_history WHERE project_id=?1 AND source_key=?2 ORDER BY revision DESC LIMIT 1)`,
			project, source).Scan(&head, &newest)
		if lookupErr != nil {
			return ImportRecord{}, lookupErr
		}
		if (head.Valid && (head.Int64 < 1 || revision <= head.Int64)) || (newest.Valid && (newest.Int64 < 1 || revision <= newest.Int64)) {
			return ImportRecord{}, unavailable()
		}
		if requireProof {
			if revision == 1 {
				// A surviving identity proves the source had a first revision,
				// even when no revision-bearing witness remains.
				return ImportRecord{}, missingImportSource(ctx, tx, project, source, true)
			}
			witnesses, err := importRevisionWitnesses(ctx, tx, project, source, revision, true)
			if err != nil {
				return ImportRecord{}, err
			}
			if witnesses.any() {
				return ImportRecord{}, unavailable()
			}
		}
		return ImportRecord{}, notFound()
	}
	if err != nil {
		return ImportRecord{}, err
	}
	if !rawRevision.Valid || rawRevision.Int64 < 1 || !raw.Valid || !actor.Valid || len(actor.String) > 128 || !worker.Valid || len(worker.String) > 128 || !at.Valid || len(at.String) > 64 {
		return ImportRecord{}, unavailable()
	}
	rowRevision := rawRevision.Int64
	if requireProof {
		if revision == 0 {
			if err := requireImportProofHead(ctx, tx, project, source, rowRevision); err != nil {
				return ImportRecord{}, err
			}
		}
		var digest sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(record_sha256)='text' AND octet_length(record_sha256)=64*`+importTextStorageScale+` THEN record_sha256 END
			FROM project_map_import_source_proofs WHERE project_id=? AND source_key=? AND revision=?`, project, source, rowRevision).Scan(&digest)
		if errors.Is(err, sql.ErrNoRows) {
			return ImportRecord{}, unavailable()
		}
		if err != nil {
			return ImportRecord{}, err
		}
		if !digest.Valid || digest.String != importSourceProof(raw.String, actor.String, worker.String, at.String) {
			return ImportRecord{}, unavailable()
		}
	}
	record, err := decodeImportRecord(raw.String)
	if err != nil {
		return ImportRecord{}, err
	}
	if record.SourceKey != source || record.Revision != rowRevision || record.ActorID != actor.String || record.WorkerID != worker.String || record.CreatedAt != at.String {
		return ImportRecord{}, unavailable()
	}
	return record, nil
}

type importRevisionEvidence struct {
	sourceProof, historicalApproval, latestApproval, firstCapture, initialCapture, liveMapping, membership, latestOccurrence bool
}

func (w importRevisionEvidence) any() bool {
	return w.sourceProof || w.historicalApproval || w.latestApproval || w.firstCapture || w.initialCapture || w.liveMapping || w.membership || w.latestOccurrence
}

const importRevisionWitnessesSQLTemplate = `SELECT
 EXISTS(SELECT 1 FROM project_map_import_source_proofs
  WHERE project_id=?1 AND source_key=?2 AND revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_approval_history INDEXED BY project_map_approval_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_approvals INDEXED BY project_map_latest_approval_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_first_captures INDEXED BY project_map_first_capture_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_initial_captures INDEXED BY project_map_initial_capture_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_items INDEXED BY project_map_import_item_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_membership INDEXED BY project_map_import_membership_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_latest_occurrences INDEXED BY project_map_import_latest_occurrence_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3)`

var (
	importWitnessAfterSQL     = fmt.Sprintf(importRevisionWitnessesSQLTemplate, ">")
	importWitnessAtOrAfterSQL = fmt.Sprintf(importRevisionWitnessesSQLTemplate, ">=")
)

func importRevisionWitnesses(ctx context.Context, q importIdentityReader, project, source string, revision int64, includeBoundary bool) (importRevisionEvidence, error) {
	query := importWitnessAfterSQL
	if includeBoundary {
		query = importWitnessAtOrAfterSQL
	}
	var w importRevisionEvidence
	err := q.QueryRowContext(ctx, query, project, source, revision).
		Scan(&w.sourceProof, &w.historicalApproval, &w.latestApproval, &w.firstCapture, &w.initialCapture, &w.liveMapping, &w.membership, &w.latestOccurrence)
	return w, err
}

// A proof, approval, capture, mapping or membership beyond the live head is evidence of lost history,
// even if the current row and the remaining source history otherwise agree.
func requireImportProofHead(ctx context.Context, q importIdentityReader, project, source string, revision int64) error {
	witnesses, err := importRevisionWitnesses(ctx, q, project, source, revision, false)
	if err != nil {
		return err
	}
	if witnesses.any() {
		return unavailable()
	}
	return nil
}

// A source is new only when there is no retained authority for its key.
// Each EXISTS uses the indexed project/source prefix without decoding records.
// Historical snapshot callers only consult catalogs available in their version.
func missingImportSource(ctx context.Context, tx importIdentityReader, project, source string, currentSchema bool) error {
	query := `SELECT EXISTS(SELECT 1 FROM project_map_import_history WHERE project_id=?1 AND source_key=?2)`
	if currentSchema {
		query += `
 OR EXISTS(SELECT 1 FROM project_map_import_items WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_identities WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_membership WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_latest_occurrences WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_approvals WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_approval_history WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_source_proofs WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_first_captures WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_initial_captures WHERE project_id=?1 AND source_key=?2)`
	}
	var retained bool
	if err := tx.QueryRowContext(ctx, query, project, source).Scan(&retained); err != nil {
		return err
	}
	if retained {
		return unavailable()
	}
	return notFound()
}

// Live reads must verify the source proof. The predecessor snapshot reader
// uses readImportRecord directly when the proof table is not present yet.
func readVerifiedImportRecord(ctx context.Context, tx importIdentityReader, project, source string, revision int64) (ImportRecord, error) {
	return readRetainedImportRecord(ctx, tx, project, source, revision, true)
}

func existingImportRecord(ctx context.Context, tx *sql.Tx, project, source string) (ImportRecord, ImportRecord, bool, error) {
	record, err := readVerifiedImportRecord(ctx, tx, project, source, 0)
	var failure *core.Error
	if errors.As(err, &failure) && failure.Code == "not_found" {
		return ImportRecord{}, ImportRecord{}, false, nil
	}
	if err != nil {
		return ImportRecord{}, ImportRecord{}, false, err
	}
	// A live head greater than one must extend the immediate authenticated
	// source revision. Planning never turns a gap into a new live revision;
	// exact retained receipts do not enter this planning callback.
	var predecessor ImportRecord
	if record.Revision > 1 {
		predecessor, err = readVerifiedImportRecord(ctx, tx, project, source, record.Revision-1)
		if err != nil {
			return ImportRecord{}, ImportRecord{}, false, err
		}
	}
	return record, predecessor, true, nil
}

type retainedImportCapture struct {
	mapping          ImportMapping
	state            Entry
	actor            string
	firstOfEntryEdit bool
	initialCapture   bool
}

const firstApprovalForEntryRevisionSQL = `SELECT ` + importApprovalEntryIDProjection + `,` + importApprovalRevisionsProjection + `
 FROM project_map_import_approval_history INDEXED BY project_map_approval_entry_revision
 WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?
 ORDER BY source_revision LIMIT 1`

func firstApprovalForEntryRevision(ctx context.Context, q importIdentityReader, project, source string, latest ImportMapping, creationRevision int64) (ImportMapping, error) {
	first, found, err := decodeImportMapping(latest.SourceKey, q.QueryRowContext(ctx, firstApprovalForEntryRevisionSQL,
		importApprovalEntryIDBytes, project, source, latest.SourceKey, latest.EntryRevision))
	if err != nil {
		return ImportMapping{}, err
	}
	if !found || first.EntryRevision != latest.EntryRevision {
		return ImportMapping{}, unavailable()
	}
	// Do not exclude conflicting entry IDs in SQL: an inconsistent earlier
	// row must not make a later provenance-only approval look like the first.
	if first.EntryID != latest.EntryID || first.SourceRevision <= creationRevision || first.SourceRevision > latest.SourceRevision {
		return ImportMapping{}, unavailable()
	}
	// An approval row can be lost without affecting its canonical source
	// history. Verify that this is still the true first capture.
	witnessed, err := readImportFirstCapture(ctx, q, project, source, latest)
	if err != nil {
		return ImportMapping{}, err
	}
	if witnessed != first {
		return ImportMapping{}, unavailable()
	}
	return witnessed, nil
}

// A captured edit, manual or imported, must extend the preceding durable
// revision. Validate the actual entry transition without inferring its writer
// from a later import that merely recaptured it.
func verifyCapturedEntryPredecessor(ctx context.Context, q importIdentityReader, project string, mapping ImportMapping, current Entry) error {
	return verifyCapturedEntryPredecessorCached(ctx, q, project, mapping, current, nil)
}

type capturedEntryPredecessorKey struct {
	entryID  string
	revision int64
}

// Reuse the exact read, not the result of validating a different capture's
// state. The caller scopes this cache to one project and SQL transaction.
func verifyCapturedEntryPredecessorCached(ctx context.Context, q importIdentityReader, project string, mapping ImportMapping, current Entry, cache map[capturedEntryPredecessorKey]Entry) error {
	if mapping.EntryRevision == 1 {
		return nil
	}
	key := capturedEntryPredecessorKey{mapping.EntryID, mapping.EntryRevision - 1}
	prior, ok := cache[key]
	if !ok {
		row, err := readCapturedEntryRevision(ctx, q, project, key.entryID, key.revision)
		if err != nil {
			return mappedEntryError(err)
		}
		prior = row.State
		if cache != nil {
			cache[key] = prior
		}
	}
	before, after := editable(prior), editable(current)
	if prior.CreatedAt != current.CreatedAt || before.Kind != after.Kind || !retainsPhases(before, after) || equalEditable(before, after) {
		return unavailable()
	}
	return nil
}

// Verify each requested capture against the canonical source record. Group by
// source revision; each bounded history row supplies both integrity and capture evidence once.
func verifyRetainedImportCaptures(ctx context.Context, tx *sql.Tx, project, source string, captures map[int64]map[string]retainedImportCapture) error {
	predecessors := make(map[capturedEntryPredecessorKey]Entry)
	for sourceRevision, expected := range captures {
		keys := make([]string, 0, len(expected))
		for key := range expected {
			keys = append(keys, key)
		}
		encoded, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		if err = verifyRetainedImportCaptureGroupCached(ctx, tx, project, source, sourceRevision, encoded, expected, predecessors); err != nil {
			return err
		}
	}
	return nil
}

func verifyRetainedImportCaptureGroup(ctx context.Context, tx *sql.Tx, project, source string, revision int64, keys []byte, expected map[string]retainedImportCapture) error {
	return verifyRetainedImportCaptureGroupCached(ctx, tx, project, source, revision, keys, expected, nil)
}

func verifyRetainedImportCaptureGroupCached(ctx context.Context, tx *sql.Tx, project, source string, revision int64, keys []byte, expected map[string]retainedImportCapture, predecessors map[capturedEntryPredecessorKey]Entry) error {
	// Share the same bounded row between the byte proof and the selected
	// projections. Exactly one proof row is sent to Go even when the revision
	// contains multiple requested keys. No whole-record JSON decode is added.
	rows, err := tx.QueryContext(ctx, `WITH requested AS MATERIALIZED (SELECT value AS key FROM json_each(?)),
		stored AS MATERIALIZED (
			SELECT CASE WHEN typeof(h.record_json)='text' AND octet_length(h.record_json)<=?*`+importTextStorageScale+` AND json_valid(h.record_json) THEN h.record_json END AS raw,
				CASE WHEN typeof(h.actor_id)='text' AND length(CAST(h.actor_id AS BLOB))<=128*`+importTextStorageScale+` THEN h.actor_id END AS actor,
				CASE WHEN typeof(h.worker_id)='text' AND length(CAST(h.worker_id AS BLOB))<=128*`+importTextStorageScale+` THEN h.worker_id END AS worker,
				CASE WHEN typeof(h.created_at)='text' AND length(CAST(h.created_at AS BLOB))<=64*`+importTextStorageScale+` THEN h.created_at END AS created,
				CASE WHEN typeof(p.record_sha256)='text' AND octet_length(p.record_sha256)=64*`+importTextStorageScale+` THEN p.record_sha256 END AS proof
			FROM project_map_import_history h
			LEFT JOIN project_map_import_source_proofs p USING(project_id,source_key,revision)
			WHERE h.project_id=? AND h.source_key=? AND h.revision=?
		),
		mappings AS MATERIALIZED (
			SELECT json_extract(m.value,'$.source_key') AS key, m.value AS mapping
			FROM stored, json_each(stored.raw,'$.mappings') m WHERE m.type='object' AND json_extract(m.value,'$.source_key') IN (SELECT key FROM requested)
		),
		items AS MATERIALIZED (
			SELECT json_extract(i.value,'$.source_key') AS key, json_extract(i.value,'$.entry') AS editable,
				CASE WHEN json_type(i.value,'$.expected_revision')='integer' THEN json_extract(i.value,'$.expected_revision') END AS guard,
				stored.actor AS actor
			FROM stored, json_each(stored.raw,'$.document.entries') i WHERE i.type='object' AND json_extract(i.value,'$.source_key') IN (SELECT key FROM requested)
		)
		SELECT 0, NULL, NULL, NULL, NULL, actor, raw, worker, created, proof FROM stored
		UNION ALL
		SELECT 1, requested.key, CASE WHEN typeof(mappings.mapping)='text' AND length(CAST(mappings.mapping AS BLOB))<=1024*`+importTextStorageScale+` THEN mappings.mapping END,
			CASE WHEN typeof(items.editable)='text' AND length(CAST(items.editable AS BLOB))<=?*`+importTextStorageScale+` THEN items.editable END, items.guard, items.actor, NULL, NULL, NULL, NULL
		FROM requested LEFT JOIN mappings ON mappings.key=requested.key LEFT JOIN items ON items.key=requested.key`, string(keys), MaxImportRecordBytes, project, source, revision, maxEditableBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(expected))
	var entriesToVerify []retainedImportCapture
	proved := false
	for rows.Next() {
		var tag int
		var key, rawMapping, rawEditable, actor, raw, worker, created, proof sql.NullString
		var guard sql.NullInt64
		if err := rows.Scan(&tag, &key, &rawMapping, &rawEditable, &guard, &actor, &raw, &worker, &created, &proof); err != nil {
			return err
		}
		switch tag {
		case 0:
			if proved || !raw.Valid || len(raw.String) > MaxImportRecordBytes || !actor.Valid || len(actor.String) > 128 || !worker.Valid || len(worker.String) > 128 || !created.Valid || len(created.String) > 64 || !proof.Valid ||
				proof.String != importSourceProof(raw.String, actor.String, worker.String, created.String) {
				return unavailable()
			}
			proved = true
			continue
		case 1:
			if !key.Valid {
				return unavailable()
			}
		default:
			return unavailable()
		}
		captured, ok := expected[key.String]
		var approvedMapping ImportMapping
		if !ok || seen[key.String] || !rawMapping.Valid || len(rawMapping.String) > 1024 || !rawEditable.Valid || len(rawEditable.String) > maxEditableBytes || !guard.Valid || !actor.Valid || !validID(actor.String) ||
			strictjson.Decode([]byte(rawMapping.String), &approvedMapping) != nil || approvedMapping != captured.mapping {
			return unavailable()
		}
		// The first approval of an edited revision must either have
		// written it (guarded predecessor) or captured it unchanged
		// (guarded current revision). Only the writer owns attribution.
		if captured.firstOfEntryEdit && guard.Int64 != captured.mapping.EntryRevision-1 && guard.Int64 != captured.mapping.EntryRevision {
			return unavailable()
		}
		if captured.initialCapture && (guard.Int64 != 0 || captured.actor != actor.String) {
			return unavailable()
		}
		if guard.Int64 > 0 && captured.mapping.EntryRevision-1 == guard.Int64 &&
			captured.actor != actor.String {
			return unavailable()
		}
		if captured.mapping.EntryRevision > 1 {
			entriesToVerify = append(entriesToVerify, captured)
		}
		var approved Editable
		if strictjson.Decode([]byte(rawEditable.String), &approved) != nil ||
			validateEditable(approved) != nil || !equalEditable(approved, editable(captured.state)) {
			return unavailable()
		}
		seen[key.String] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !proved || len(seen) != len(expected) {
		return unavailable()
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Check the preceding entry revision after closing the bounded group
	// cursor. A later provenance-only capture must not stop this exact
	// keyed verification of the entry edit it still refers to.
	for _, captured := range entriesToVerify {
		if err := verifyCapturedEntryPredecessorCached(ctx, tx, project, captured.mapping, captured.state, predecessors); err != nil {
			return err
		}
	}
	return nil
}

func planImport(ctx context.Context, tx *sql.Tx, project string, doc ImportDocument, retained, predecessor ImportRecord, retainedExists bool) ([]ImportPlanItem, int, error) {
	var repository int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return nil, 0, err
	}
	if repository != doc.Source.RepositoryID {
		return nil, 0, invalid()
	}
	retainedTargetsMatch := retainedExists && sameImportDocument(retained.Document, doc)
	retainedMappings := make(map[string]ImportMapping, len(retained.Mappings))
	for _, mapping := range retained.Mappings {
		retainedMappings[mapping.SourceKey] = mapping
	}
	predecessorMappings := make(map[string]ImportMapping, len(predecessor.Mappings))
	for _, mapping := range predecessor.Mappings {
		predecessorMappings[mapping.SourceKey] = mapping
	}
	captures := make(map[int64]map[string]retainedImportCapture)
	rememberCapture := func(m ImportMapping, revision Revision, firstOfEntryEdit, initialCapture bool) {
		group := captures[m.SourceRevision]
		if group == nil {
			group = make(map[string]retainedImportCapture)
			captures[m.SourceRevision] = group
		}
		group[m.SourceKey] = retainedImportCapture{mapping: m, state: revision.State, actor: revision.ActorID,
			firstOfEntryEdit: firstOfEntryEdit || group[m.SourceKey].firstOfEntryEdit,
			initialCapture:   initialCapture || group[m.SourceKey].initialCapture}
	}
	plan := make([]ImportPlanItem, 0, len(doc.Entries))
	conflicts := 0
	for n, item := range doc.Entries {
		m, exists, err := readImportMapping(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		identity, known, err := readImportIdentity(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		approval, approved, err := readImportApproval(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		memberID, firstRevision, member, err := readImportMembership(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		if member != exists || (member && (memberID != m.EntryID || firstRevision > m.SourceRevision)) {
			return nil, 0, unavailable()
		}
		if known != exists || approved != exists || (exists && (identity != m.EntryID || approval != m)) {
			return nil, 0, unavailable()
		}
		initial, witnessed, err := readImportInitialCapture(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		if witnessed != exists || (witnessed && (initial.EntryID != memberID || initial.SourceRevision != firstRevision)) {
			return nil, 0, unavailable()
		}
		// The v7 projection binds each approval to exact source and entry
		// history. The first and latest rows use bounded index seeks, not a
		// scan of historical source documents.
		if member {
			if err := verifyFirstImportApproval(ctx, tx, project, doc.Source.Key, item.SourceKey, memberID, firstRevision); err != nil {
				return nil, 0, err
			}
		}
		historical, hasHistory, err := readImportApprovalHistory(ctx, tx, project, doc.Source.Key, item.SourceKey, 0)
		if err != nil {
			return nil, 0, err
		}
		if hasHistory != exists || (exists && historical != m) {
			return nil, 0, unavailable()
		}
		// The newest accepted occurrence is independent of the three matching
		// pointers above. They must not all fall back to an older occurrence.
		latestRevision, hasLatest, err := readImportLatestOccurrence(ctx, tx, project, doc.Source.Key, item.SourceKey)
		if err != nil {
			return nil, 0, err
		}
		if hasLatest != exists || (hasLatest && latestRevision != m.SourceRevision) {
			return nil, 0, unavailable()
		}
		if expected, inLatest := retainedMappings[item.SourceKey]; inLatest {
			if !exists || m != expected {
				return nil, 0, unavailable()
			}
		} else if expected, inPredecessor := predecessorMappings[item.SourceKey]; inPredecessor {
			// The latest source omitted this item. Its immediate verified
			// predecessor still binds the original identity; never recreate it
			// solely because the current per-item catalogs cannot find it.
			if !exists || m != expected {
				return nil, 0, unavailable()
			}
		} else if exists && (!retainedExists || m.SourceRevision >= retained.Revision) {
			return nil, 0, unavailable()
		}
		p := ImportPlanItem{SourceKey: item.SourceKey, Action: "create", Reason: "new_source_item"}
		if !exists {
			// An omitted item can still have an immutable first-capture
			// witness. A missing catalog must not authorize a new identity.
			var witnessed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_first_captures
				WHERE project_id=? AND source_key=? AND item_key=?)`, project, doc.Source.Key, item.SourceKey).Scan(&witnessed); err != nil {
				return nil, 0, err
			}
			if witnessed {
				return nil, 0, unavailable()
			}
			retainedTargetsMatch = false
			if item.ExpectedRevision != 0 {
				p.Action = "conflict"
				p.Reason = "unmapped_source_item"
			}
		} else {
			current, history, err := readCoherentMappedEntry(ctx, tx, project, m)
			if err != nil {
				return nil, 0, err
			}
			captured := history
			if current.Revision > m.EntryRevision {
				captured, err = readCapturedEntryRevision(ctx, tx, project, m.EntryID, m.EntryRevision)
				if err != nil {
					return nil, 0, mappedEntryError(err)
				}
			}
			first := ImportMapping{SourceKey: m.SourceKey, EntryID: m.EntryID, EntryRevision: 1, SourceRevision: firstRevision}
			if firstRevision == m.SourceRevision && first != m {
				return nil, 0, unavailable()
			}
			if firstRevision != m.SourceRevision {
				initial, err := readCapturedEntryRevision(ctx, tx, project, m.EntryID, 1)
				if err != nil {
					return nil, 0, mappedEntryError(err)
				}
				rememberCapture(first, initial, false, true)
			}
			rememberCapture(m, captured, false, firstRevision == m.SourceRevision)
			if m.EntryRevision > 1 {
				// A later provenance-only approval can point at the same
				// edit. Seek and authenticate its actual first capture too.
				firstEdit, err := firstApprovalForEntryRevision(ctx, tx, project, doc.Source.Key, m, firstRevision)
				if err != nil {
					return nil, 0, err
				}
				rememberCapture(firstEdit, captured, true, false)
			}
			p.EntryID = current.ID
			p.CurrentRevision = current.Revision
			p.priorEntryRevision = m.EntryRevision
			p.priorSourceRevision = m.SourceRevision
			// The exception is bound to the complete latest approved document
			// and every captured target revision. Equal text after a manual
			// edit (including an edit-back) does not restore that authority.
			if retainedTargetsMatch && (m != retained.Mappings[n] || current.Revision != m.EntryRevision || !equalEditable(editable(current), item.Entry)) {
				retainedTargetsMatch = false
			}
			switch {
			case item.ExpectedRevision == 0 && current.Revision != m.EntryRevision:
				p.Action = "conflict"
				p.Reason = "entry_changed"
			case item.ExpectedRevision == 0 && !equalEditable(editable(current), item.Entry):
				p.Action = "conflict"
				p.Reason = "source_content_changed"
			case item.ExpectedRevision > 0 && item.ExpectedRevision != current.Revision:
				p.Action = "conflict"
				p.Reason = "revision_changed"
			default:
				changed, err := admitEntryReplacement(current, current.Revision, item.Entry)
				if err != nil {
					p.Action = "conflict"
					p.Reason = "map_contract_conflict"
				} else {
					// Capturing or extending a newer editorial revision
					// requires its exact predecessor, regardless of whether
					// the proposed import changes the entry again.
					if current.Revision > m.EntryRevision {
						head := ImportMapping{EntryID: current.ID, EntryRevision: current.Revision}
						if err := verifyCapturedEntryPredecessor(ctx, tx, project, head, current); err != nil {
							return nil, 0, err
						}
					}
					if changed {
						p.Action = "update"
						p.Reason = "approved_update"
					} else {
						p.Action = "unchanged"
						p.Reason = "content_unchanged"
					}
				}
			}
		}
		if p.Action == "conflict" {
			conflicts++
		} else if exists && (p.Action == "update" || p.Action == "unchanged") {
			captureRevision := p.CurrentRevision
			if p.Action == "update" {
				captureRevision++
			}
			if captureRevision > 1 && captureRevision != p.priorEntryRevision {
				// Apply would insert this primary key. An existing witness
				// is inconsistent with the prior approved revision.
				var witnessed bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_first_captures
					WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?)`,
					project, doc.Source.Key, item.SourceKey, captureRevision).Scan(&witnessed); err != nil {
					return nil, 0, err
				}
				if witnessed {
					return nil, 0, unavailable()
				}
			}
		}
		plan = append(plan, p)
	}
	if err := verifyRetainedImportCaptures(ctx, tx, project, doc.Source.Key, captures); err != nil {
		return nil, 0, err
	}
	if retainedTargetsMatch {
		for n := range plan {
			if plan[n].Action == "conflict" && plan[n].Reason == "revision_changed" && doc.Entries[n].ExpectedRevision > 0 && plan[n].CurrentRevision > doc.Entries[n].ExpectedRevision {
				plan[n].Action = "unchanged"
				plan[n].Reason = "retained_document_unchanged"
				conflicts--
			}
		}
	}
	return plan, conflicts, nil
}

func validateImportReceipt(raw json.RawMessage, doc ImportDocument) (int64, string, error) {
	var receipt struct {
		SourceKey string `json:"source_key"`
		Revision  int64  `json:"revision"`
		Outcome   string `json:"outcome"`
		Created   *int   `json:"created"`
		Updated   *int   `json:"updated"`
		Unchanged *int   `json:"unchanged"`
	}
	if strictjson.Decode(raw, &receipt) != nil || receipt.SourceKey != doc.Source.Key || receipt.Revision < 1 ||
		receipt.Created == nil || receipt.Updated == nil || receipt.Unchanged == nil {
		return 0, "", unavailable()
	}
	created, updated, unchanged := *receipt.Created, *receipt.Updated, *receipt.Unchanged
	total, creationEligible, updateEligible := len(doc.Entries), 0, 0
	for _, item := range doc.Entries {
		if item.ExpectedRevision == 0 {
			creationEligible++
		} else if item.ExpectedRevision > 0 {
			updateEligible++
		}
	}
	if created < 0 || created > creationEligible || updated < 0 || updated > updateEligible ||
		updated > total-created || unchanged != total-created-updated {
		return 0, "", unavailable()
	}
	// Neither the first write nor an exact repeat of its document could
	// have contained a positive revision guard.
	if receipt.Revision == 1 && creationEligible != total {
		return 0, "", unavailable()
	}
	if receipt.Outcome == "unchanged" {
		if created != 0 || updated != 0 {
			return 0, "", unavailable()
		}
	} else if receipt.Outcome != "imported" || (receipt.Revision == 1 && created != total) {
		return 0, "", unavailable()
	}
	return receipt.Revision, receipt.Outcome, nil
}

// A retained write is bound to its preceding revision. An unchanged
// outcome can use either a current preview or the immediately prior one.
func importReceiptMatchesPreview(instance string, scope core.Scope, doc ImportDocument, previewSHA string, revision int64, outcome string) (bool, error) {
	if outcome == "unchanged" {
		current, err := importFingerprint(instance, scope, doc, revision)
		if err != nil || current == previewSHA {
			return current == previewSHA, err
		}
	}
	prior, err := importFingerprint(instance, scope, doc, revision-1)
	return prior == previewSHA, err
}

func importMutation(store *core.Store, scope core.Scope, key, previewSHA string, doc ImportDocument) core.Mutation {
	return core.Mutation{Operation: "map.import.apply", Target: doc.Source.Key, Key: key, Request: ImportApplyRequest{Document: doc, PreviewSHA256: previewSHA}, LegacyReplayRequest: doc, LegacyReplayCheck: func(raw json.RawMessage) error {
		revision, outcome, err := validateImportReceipt(raw, doc)
		if err != nil {
			return err
		}
		// Only a verified document-only predecessor fingerprint may use v1,
		// which bound the destination and document but not its source revision.
		old, err := legacyImportFingerprint(store.InstanceID(), scope, doc)
		if err != nil || old == previewSHA {
			return err
		}
		matches, err := importReceiptMatchesPreview(store.InstanceID(), scope, doc, previewSHA, revision, outcome)
		if err != nil || matches {
			return err
		}
		return core.Fail("import_preview_mismatch", "The preview does not match the retained request.", 409)
	}}
}

// An authorized scope can still contain retained identifiers the Project Map wire formats
// cannot encode as readable records. Never use these identities for a fresh import.
func validateImportWriteScope(scope core.Scope) error {
	if !validID(scope.ProjectID) || !validID(scope.WorkerID) {
		return core.Fail("validation_failed", "Select a project and worker with Project Map-compatible identities.", 400)
	}
	return nil
}

func applyPreparedImport(ctx context.Context, store *core.Store, scope core.Scope, key, previewSHA string, doc ImportDocument) (json.RawMessage, error) {
	mutation := importMutation(store, scope, key, previewSHA, doc)
	verifyStoredCurrentBinding := true
	validateLegacy := mutation.LegacyReplayCheck
	mutation.LegacyReplayCheck = func(raw json.RawMessage) error {
		if err := validateLegacy(raw); err != nil {
			return err
		}
		verifyStoredCurrentBinding = false
		return nil
	}
	result, err := store.Mutate(ctx, scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		// Fresh writes validate the preview against the owning transaction below.
		verifyStoredCurrentBinding = false
		if err := validateImportWriteScope(scope); err != nil {
			return nil, err
		}
		if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, scope.WorkerID); err != nil {
			return nil, err
		}
		current, predecessor, exists, err := existingImportRecord(ctx, tx, scope.ProjectID, doc.Source.Key)
		if err != nil {
			return nil, err
		}
		fingerprint, err := importFingerprint(store.InstanceID(), scope, doc, current.Revision)
		if err != nil {
			return nil, err
		}
		previewMismatch := func() error {
			return core.Fail("import_preview_mismatch", "The document, selected destination or source revision changed; preview again.", 409)
		}
		stale := fingerprint != previewSHA
		if stale {
			// Concurrent applications of the same preview may converge, but
			// never overwrite newer provenance or an intervening revision.
			if !exists || !sameImportDocument(current.Document, doc) {
				return nil, previewMismatch()
			}
			prior, err := importFingerprint(store.InstanceID(), scope, doc, current.Revision-1)
			if err != nil || prior != previewSHA {
				return nil, previewMismatch()
			}
		}
		plan, conflicts, err := planImport(ctx, tx, scope.ProjectID, doc, current, predecessor, exists)
		if err != nil {
			return nil, err
		}
		if conflicts != 0 {
			const maxConflictDetails = 20
			type conflictItem struct {
				SourceKey       string `json:"source_key"`
				Reason          string `json:"reason"`
				CurrentRevision int64  `json:"current_revision,omitempty"`
			}
			items := make([]conflictItem, 0, min(conflicts, maxConflictDetails))
			for _, item := range plan {
				if item.Action == "conflict" {
					items = append(items, conflictItem{item.SourceKey, item.Reason, item.CurrentRevision})
					if len(items) == maxConflictDetails {
						break
					}
				}
			}
			return nil, &core.Error{Code: "map_import_conflict", Message: "Resolve the map import conflicts and preview again.", Status: 409, Details: map[string]any{"conflicts": conflicts, "items": items, "has_more": len(items) < conflicts}}
		}
		receipt := ImportReceipt{SourceKey: doc.Source.Key, Revision: current.Revision, Outcome: "unchanged"}
		for _, p := range plan {
			switch p.Action {
			case "create":
				receipt.Created++
			case "update":
				receipt.Updated++
			case "unchanged":
				receipt.Unchanged++
			}
		}
		if exists && receipt.Created == 0 && receipt.Updated == 0 && sameImportDocument(current.Document, doc) {
			return receipt, nil
		}
		if stale {
			return nil, previewMismatch()
		}
		if current.Revision == math.MaxInt64 {
			return nil, invalid()
		}
		receipt.Revision++
		receipt.Outcome = "imported"
		record := ImportRecord{SourceKey: doc.Source.Key, Revision: receipt.Revision, Document: doc, Mappings: make([]ImportMapping, 0, len(doc.Entries)), ActorID: scope.PrincipalID, WorkerID: scope.WorkerID, CreatedAt: stamp()}
		// All admissions completed before the first map write. The same owning
		// transaction helpers preserve ordinary map history and phase invariants.
		for n, item := range doc.Entries {
			p := plan[n]
			var r Receipt
			switch p.Action {
			case "create":
				r, err = createEntryTx(ctx, tx, scope, item.Entry)
			case "update":
				r, err = replaceEntryTx(ctx, tx, scope, p.EntryID, p.CurrentRevision, item.Entry)
			default:
				r = Receipt{ID: p.EntryID, Revision: p.CurrentRevision, Outcome: "unchanged"}
			}
			if err != nil {
				return nil, err
			}
			record.Mappings = append(record.Mappings, ImportMapping{item.SourceKey, r.ID, r.Revision, record.Revision})
		}
		raw, err := json.Marshal(record)
		if err != nil || len(raw) > MaxImportRecordBytes {
			return nil, invalid()
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_map_import_sources(project_id,source_key,revision,record_json) VALUES(?,?,?,?) ON CONFLICT(project_id,source_key) DO UPDATE SET revision=excluded.revision,record_json=excluded.record_json`, scope.ProjectID, record.SourceKey, record.Revision, string(raw)); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_map_import_history(project_id,source_key,revision,actor_id,worker_id,record_json,created_at) VALUES(?,?,?,?,?,?,?)`, scope.ProjectID, record.SourceKey, record.Revision, record.ActorID, record.WorkerID, string(raw), record.CreatedAt); err != nil {
			return nil, err
		}
		if err = insertImportSourceProof(ctx, tx, scope.ProjectID, record.SourceKey, record.Revision, importSourceProof(string(raw), record.ActorID, record.WorkerID, record.CreatedAt)); err != nil {
			return nil, err
		}

		for n, m := range record.Mappings {
			if err = advanceImportLatestOccurrence(ctx, tx, scope.ProjectID, record.SourceKey, m.SourceKey, plan[n].priorSourceRevision, m.SourceRevision); err != nil {
				return nil, err
			}
			if err = recordImportApprovalHistory(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
				return nil, err
			}
			if m.EntryRevision > 1 && m.EntryRevision != plan[n].priorEntryRevision {
				if err = insertImportFirstCapture(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
					return nil, err
				}
			}
			if plan[n].Action == "create" {
				if err = insertImportInitialCapture(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
					return nil, err
				}
				if _, err = tx.ExecContext(ctx, insertImportMembership, scope.ProjectID, record.SourceKey, m.SourceKey, m.EntryID, record.Revision); err != nil {
					return nil, err
				}
				if _, err = tx.ExecContext(ctx, insertImportIdentity, scope.ProjectID, record.SourceKey, m.SourceKey, m.EntryID); err != nil {
					return nil, err
				}
			}
			if err = advanceImportApproval(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO project_map_import_items(project_id,source_key,item_key,entry_id,entry_revision,source_revision) VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,source_key,item_key) DO UPDATE SET entry_id=excluded.entry_id,entry_revision=excluded.entry_revision,source_revision=excluded.source_revision`, scope.ProjectID, record.SourceKey, m.SourceKey, m.EntryID, m.EntryRevision, m.SourceRevision); err != nil {
				return nil, err
			}
		}
		if err = core.AppendEvent(ctx, tx, scope, "map.import_applied", doc.Source.Key, record.Revision, map[string]any{"source_key": doc.Source.Key}); err != nil {
			return nil, err
		}
		return receipt, nil
	})
	if err != nil {
		return nil, err
	}
	revision, outcome, err := validateImportReceipt(result, doc)
	if err != nil {
		return nil, err
	}
	if verifyStoredCurrentBinding {
		matches, err := importReceiptMatchesPreview(store.InstanceID(), scope, doc, previewSHA, revision, outcome)
		if err != nil {
			return nil, err
		}
		if !matches {
			return nil, unavailable()
		}
	}
	return result, nil
}
