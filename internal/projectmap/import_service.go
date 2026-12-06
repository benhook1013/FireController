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
	m := ImportMapping{SourceKey: key}
	err := tx.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_items WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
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

// importRecordRow projects the bounded raw columns before Go receives JSON.
func importRecordRow(ctx context.Context, tx importIdentityReader, project, source string, revision int64) *sql.Row {
	if revision == 0 {
		// Scalar pointer and latest immutable source record must agree even on
		// ordinary reads. This stays bounded to one record, not its whole history.
		return tx.QueryRowContext(ctx, `SELECT s.revision,CASE WHEN length(CAST(s.record_json AS BLOB))<=? AND s.record_json=h.record_json AND NOT EXISTS (SELECT 1 FROM project_map_import_history newer WHERE newer.project_id=s.project_id AND newer.source_key=s.source_key AND newer.revision>s.revision) THEN s.record_json ELSE NULL END,
 CASE WHEN length(CAST(h.actor_id AS BLOB))<=128 THEN h.actor_id END,
 CASE WHEN length(CAST(h.worker_id AS BLOB))<=128 THEN h.worker_id END,
 CASE WHEN length(CAST(h.created_at AS BLOB))<=64 THEN h.created_at END FROM project_map_import_sources s LEFT JOIN project_map_import_history h ON h.project_id=s.project_id AND h.source_key=s.source_key AND h.revision=s.revision WHERE s.project_id=? AND s.source_key=?`, MaxImportRecordBytes, project, source)
	}
	return tx.QueryRowContext(ctx, `SELECT revision,CASE WHEN length(CAST(record_json AS BLOB))<=? THEN record_json ELSE NULL END,
 CASE WHEN length(CAST(actor_id AS BLOB))<=128 THEN actor_id END,
 CASE WHEN length(CAST(worker_id AS BLOB))<=128 THEN worker_id END,
 CASE WHEN length(CAST(created_at AS BLOB))<=64 THEN created_at END FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=?`, MaxImportRecordBytes, project, source, revision)
}
func readImportRecord(ctx context.Context, tx importIdentityReader, project, source string, revision int64) (ImportRecord, error) {
	return readRetainedImportRecord(ctx, tx, project, source, revision, false)
}

func readRetainedImportRecord(ctx context.Context, tx importIdentityReader, project, source string, revision int64, requireProof bool) (ImportRecord, error) {
	var raw sql.NullString
	var rowRevision int64
	var actor, worker, at sql.NullString
	err := importRecordRow(ctx, tx, project, source, revision).Scan(&rowRevision, &raw, &actor, &worker, &at)
	if errors.Is(err, sql.ErrNoRows) {
		if revision == 0 {
			return ImportRecord{}, missingImportSource(ctx, tx, project, source, requireProof)
		}
		var head, newest sql.NullInt64
		lookupErr := tx.QueryRowContext(ctx, `SELECT
			(SELECT revision FROM project_map_import_sources WHERE project_id=?1 AND source_key=?2),
			(SELECT revision FROM project_map_import_history WHERE project_id=?1 AND source_key=?2 ORDER BY revision DESC LIMIT 1)`,
			project, source).Scan(&head, &newest)
		if lookupErr != nil {
			return ImportRecord{}, lookupErr
		}
		if (head.Valid && revision <= head.Int64) || (newest.Valid && revision <= newest.Int64) {
			return ImportRecord{}, unavailable()
		}
		if requireProof {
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
	if !raw.Valid || !actor.Valid || !worker.Valid || !at.Valid {
		return ImportRecord{}, unavailable()
	}
	if requireProof {
		if revision == 0 {
			if err := requireImportProofHead(ctx, tx, project, source, rowRevision); err != nil {
				return ImportRecord{}, err
			}
		}
		var digest sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(record_sha256 AS BLOB))=64 THEN record_sha256 END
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
	sourceProof, historicalApproval, latestApproval bool
}

func (w importRevisionEvidence) any() bool {
	return w.sourceProof || w.historicalApproval || w.latestApproval
}

const importRevisionWitnessesSQLTemplate = `SELECT
 EXISTS(SELECT 1 FROM project_map_import_source_proofs
  WHERE project_id=?1 AND source_key=?2 AND revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_approval_history INDEXED BY project_map_approval_source_revision
  WHERE project_id=?1 AND source_key=?2 AND source_revision%[1]s?3),
 EXISTS(SELECT 1 FROM project_map_import_approvals INDEXED BY project_map_latest_approval_source_revision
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
		Scan(&w.sourceProof, &w.historicalApproval, &w.latestApproval)
	return w, err
}

// A proof or approval beyond the live head is evidence of lost history,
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
 OR EXISTS(SELECT 1 FROM project_map_import_approvals WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_approval_history WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_source_proofs WHERE project_id=?1 AND source_key=?2)
 OR EXISTS(SELECT 1 FROM project_map_import_first_captures WHERE project_id=?1 AND source_key=?2)`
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

func existingImportRecord(ctx context.Context, tx *sql.Tx, project, source string) (ImportRecord, bool, error) {
	record, err := readVerifiedImportRecord(ctx, tx, project, source, 0)
	var failure *core.Error
	if errors.As(err, &failure) && failure.Code == "not_found" {
		return ImportRecord{}, false, nil
	}
	return record, err == nil, err
}

type retainedImportCapture struct {
	mapping          ImportMapping
	editable         Editable
	actor            string
	firstOfEntryEdit bool
}

const firstApprovalForEntryRevisionSQL = `SELECT entry_id,source_revision
 FROM project_map_import_approval_history INDEXED BY project_map_approval_entry_revision
 WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?
 ORDER BY source_revision LIMIT 1`

func firstApprovalForEntryRevision(ctx context.Context, q importIdentityReader, project, source string, latest ImportMapping, creationRevision int64) (ImportMapping, error) {
	first := latest
	err := q.QueryRowContext(ctx, firstApprovalForEntryRevisionSQL, project, source, latest.SourceKey, latest.EntryRevision).Scan(&first.EntryID, &first.SourceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportMapping{}, unavailable()
	}
	if err != nil {
		return ImportMapping{}, err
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
func verifyCapturedEntryPredecessor(ctx context.Context, q importIdentityReader, project string, mapping ImportMapping, current Editable) error {
	if mapping.EntryRevision == 1 {
		return nil
	}
	prior, err := readCapturedEntryRevision(ctx, q, project, mapping.EntryID, mapping.EntryRevision-1)
	if err != nil {
		return mappedEntryError(err)
	}
	before := editable(prior.State)
	if before.Kind != current.Kind || !retainsPhases(before, current) || equalEditable(before, current) {
		return unavailable()
	}
	return nil
}

// Verify each requested capture against the canonical source record. Group by
// source revision; each bounded history row supplies both integrity and capture evidence once.
func verifyRetainedImportCaptures(ctx context.Context, tx *sql.Tx, project, source string, captures map[int64]map[string]retainedImportCapture) error {
	for sourceRevision, expected := range captures {
		keys := make([]string, 0, len(expected))
		for key := range expected {
			keys = append(keys, key)
		}
		encoded, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		if err = verifyRetainedImportCaptureGroup(ctx, tx, project, source, sourceRevision, encoded, expected); err != nil {
			return err
		}
	}
	return nil
}

func verifyRetainedImportCaptureGroup(ctx context.Context, tx *sql.Tx, project, source string, revision int64, keys []byte, expected map[string]retainedImportCapture) error {
	// Share the same bounded row between the byte proof and the selected
	// projections. Exactly one proof row is sent to Go even when the revision
	// contains multiple requested keys. No whole-record JSON decode is added.
	rows, err := tx.QueryContext(ctx, `WITH requested AS MATERIALIZED (SELECT value AS key FROM json_each(?)),
		stored AS MATERIALIZED (
			SELECT CASE WHEN length(CAST(h.record_json AS BLOB))<=? AND json_valid(h.record_json) THEN h.record_json END AS raw,
				CASE WHEN length(CAST(h.actor_id AS BLOB))<=128 THEN h.actor_id END AS actor,
				CASE WHEN length(CAST(h.worker_id AS BLOB))<=128 THEN h.worker_id END AS worker,
				CASE WHEN length(CAST(h.created_at AS BLOB))<=64 THEN h.created_at END AS created,
				CASE WHEN length(CAST(p.record_sha256 AS BLOB))=64 THEN p.record_sha256 END AS proof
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
		SELECT 1, requested.key, CASE WHEN length(CAST(mappings.mapping AS BLOB))<=1024 THEN mappings.mapping END,
			CASE WHEN length(CAST(items.editable AS BLOB))<=? THEN items.editable END, items.guard, items.actor, NULL, NULL, NULL, NULL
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
			if proved || !raw.Valid || !actor.Valid || !worker.Valid || !created.Valid || !proof.Valid ||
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
		if !ok || seen[key.String] || !rawMapping.Valid || !rawEditable.Valid || !guard.Valid || !actor.Valid || !validID(actor.String) ||
			strictjson.Decode([]byte(rawMapping.String), &approvedMapping) != nil || approvedMapping != captured.mapping {
			return unavailable()
		}
		// The first approval of an edited revision must either have
		// written it (guarded predecessor) or captured it unchanged
		// (guarded current revision). Only the writer owns attribution.
		if captured.firstOfEntryEdit && guard.Int64 != captured.mapping.EntryRevision-1 && guard.Int64 != captured.mapping.EntryRevision {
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
			validateEditable(approved) != nil || !equalEditable(approved, captured.editable) {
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
		if err := verifyCapturedEntryPredecessor(ctx, tx, project, captured.mapping, captured.editable); err != nil {
			return err
		}
	}
	return nil
}

func planImport(ctx context.Context, tx *sql.Tx, project string, doc ImportDocument, retained ImportRecord, retainedExists bool) ([]ImportPlanItem, int, error) {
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
	captures := make(map[int64]map[string]retainedImportCapture)
	rememberCapture := func(m ImportMapping, revision Revision, firstOfEntryEdit bool) {
		group := captures[m.SourceRevision]
		if group == nil {
			group = make(map[string]retainedImportCapture)
			captures[m.SourceRevision] = group
		}
		group[m.SourceKey] = retainedImportCapture{mapping: m, editable: editable(revision.State), actor: revision.ActorID,
			firstOfEntryEdit: firstOfEntryEdit || group[m.SourceKey].firstOfEntryEdit}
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
		if expected, inLatest := retainedMappings[item.SourceKey]; inLatest {
			if !exists || m != expected {
				return nil, 0, unavailable()
			}
		} else if exists && (!retainedExists || m.SourceRevision >= retained.Revision) {
			return nil, 0, unavailable()
		}
		p := ImportPlanItem{SourceKey: item.SourceKey, Action: "create", Reason: "new_source_item"}
		if !exists {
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
				rememberCapture(first, initial, false)
			}
			rememberCapture(m, captured, false)
			if m.EntryRevision > 1 {
				// A later provenance-only approval can point at the same
				// edit. Seek and authenticate its actual first capture too.
				firstEdit, err := firstApprovalForEntryRevision(ctx, tx, project, doc.Source.Key, m, firstRevision)
				if err != nil {
					return nil, 0, err
				}
				rememberCapture(firstEdit, captured, true)
			}
			p.EntryID = current.ID
			p.CurrentRevision = current.Revision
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
				} else if changed {
					p.Action = "update"
					p.Reason = "approved_update"
				} else {
					// An approval may newly capture a revision written by
					// an editor. Verify its transition before preview or
					// apply can record the capture, without changing its author.
					if current.Revision > m.EntryRevision {
						next := ImportMapping{EntryID: current.ID, EntryRevision: current.Revision}
						if err := verifyCapturedEntryPredecessor(ctx, tx, project, next, editable(current)); err != nil {
							return nil, 0, err
						}
					}
					p.Action = "unchanged"
					p.Reason = "content_unchanged"
				}
			}
		}
		if p.Action == "conflict" {
			conflicts++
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

func importMutation(store *core.Store, scope core.Scope, key, previewSHA string, doc ImportDocument) core.Mutation {
	return core.Mutation{Operation: "map.import.apply", Target: doc.Source.Key, Key: key, Request: ImportApplyRequest{Document: doc, PreviewSHA256: previewSHA}, LegacyReplayRequest: doc, LegacyReplayCheck: func(raw json.RawMessage) error {
		// The original protocol bound the preview to this document and
		// destination, but not to a source revision.
		old, err := legacyImportFingerprint(store.InstanceID(), scope, doc)
		if err != nil {
			return err
		}
		// Also accept the bounded v2 binding for document-only receipts. An
		// actual write used its preceding revision; an unchanged receipt
		// could be produced by that preview or one from the receipt revision.
		var receipt ImportReceipt
		if json.Unmarshal(raw, &receipt) != nil || receipt.SourceKey != doc.Source.Key || receipt.Revision < 1 {
			return unavailable()
		}
		revisions := []int64{receipt.Revision - 1}
		if receipt.Outcome == "unchanged" {
			revisions = append(revisions, receipt.Revision)
		} else if receipt.Outcome != "imported" {
			return unavailable()
		}
		if old == previewSHA {
			return nil
		}
		for _, revision := range revisions {
			digest, err := importFingerprint(store.InstanceID(), scope, doc, revision)
			if err != nil {
				return err
			}
			if digest == previewSHA {
				return nil
			}
		}
		return core.Fail("import_preview_mismatch", "The preview does not match the retained request.", 409)
	}}
}
func applyPreparedImport(ctx context.Context, store *core.Store, scope core.Scope, key, previewSHA string, doc ImportDocument) (json.RawMessage, error) {
	return store.Mutate(ctx, scope, importMutation(store, scope, key, previewSHA, doc), func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, scope.WorkerID); err != nil {
			return nil, err
		}
		current, exists, err := existingImportRecord(ctx, tx, scope.ProjectID, doc.Source.Key)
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
		plan, conflicts, err := planImport(ctx, tx, scope.ProjectID, doc, current, exists)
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
			if err = recordImportApprovalHistory(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
				return nil, err
			}
			if m.EntryRevision > 1 {
				if err = rememberImportFirstCapture(ctx, tx, scope.ProjectID, record.SourceKey, m); err != nil {
					return nil, err
				}
			}
			if plan[n].Action == "create" {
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
}
