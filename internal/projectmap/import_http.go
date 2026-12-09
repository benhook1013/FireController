package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
)

const importApplyEnvelopeBytes = len(`{"document":,"preview_sha256":""}`) + 64

func registerImport(mux apiroutes.Registrar, store *core.Store) {
	registerImportWithAdmission(mux, store, withImportHistoryAdmission)
}

type importHistoryAdmission func(context.Context, chan struct{}, func() (Page[ImportHistorySummary], error)) (Page[ImportHistorySummary], error)

func registerImportWithAdmission(mux apiroutes.Registrar, store *core.Store, admit importHistoryAdmission) {
	base := "/api/v1/projects/{project_id}/map"
	apiroutes.Private(mux).HandleFunc("POST "+base+"/import/preview", previewPreparedImport(store))
	apiroutes.Private(mux).HandleFunc("POST "+base+"/import", applyImportHTTP(store))
	apiroutes.Private(mux).HandleFunc("GET "+base+"/imports/{source_key}", readImportHTTP(store, false))
	apiroutes.Private(mux).HandleFunc("GET "+base+"/imports/{source_key}/history", importHistoryHTTP(store, admit))
	apiroutes.Private(mux).HandleFunc("GET "+base+"/imports/{source_key}/history/{revision}", readImportHTTP(store, true))
}
func importScope(store *core.Store, w http.ResponseWriter, r *http.Request, write bool, keys ...string) (core.Scope, bool) {
	scope, err := store.AdminScope(r)
	if err == nil {
		_, err = core.QueryKeys(r, "validation_failed", keys...)
	}
	if err == nil && write && scope.WorkerID == "" {
		err = core.Fail("worker_required", "Select an explicit worker for map import.", 400)
	}
	if err != nil {
		core.WriteError(w, err)
		return core.Scope{}, false
	}
	return scope, true
}
func previewPreparedImport(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := importScope(store, w, r, true, "compact")
		if !ok {
			return
		}
		if err := validateImportWriteScope(scope); err != nil {
			core.WriteError(w, err)
			return
		}
		compact := r.URL.Query().Get("compact")
		if r.URL.Query().Has("compact") && compact != "true" {
			core.WriteError(w, invalid())
			return
		}
		var doc ImportDocument
		if err := core.ReadJSON(w, r, &doc); err != nil {
			core.WriteError(w, err)
			return
		}
		doc, err := NormalizeImportDocument(doc)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		out := ImportPreview{Document: doc}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, scope.WorkerID); err != nil {
				return err
			}
			current, predecessor, exists, err := existingImportRecord(ctx, tx, scope.ProjectID, doc.Source.Key)
			if err != nil {
				return err
			}
			out.Plan, out.Conflicts, err = planImport(ctx, tx, scope.ProjectID, doc, current, predecessor, exists)
			if err != nil {
				return err
			}
			out.Ready = out.Conflicts == 0
			if out.Ready {
				out.PreviewSHA256, err = importFingerprint(store.InstanceID(), scope, doc, current.Revision)
				return err
			}
			return err
		})
		if compact == "true" {
			// Compact callers already hold the submitted input and can resend
			// it unchanged. Keep the established full response for older callers.
			respond(w, struct {
				Plan          []ImportPlanItem `json:"plan"`
				Ready         bool             `json:"ready"`
				Conflicts     int              `json:"conflicts"`
				PreviewSHA256 string           `json:"preview_sha256,omitempty"`
			}{out.Plan, out.Ready, out.Conflicts, out.PreviewSHA256}, err, 200)
			return
		}
		respond(w, out, err, 200)
	}
}
func applyImportHTTP(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := importScope(store, w, r, true)
		if !ok {
			return
		}
		var req ImportApplyRequest
		// A compact preview omits the normalized document. Allow wrapping
		// the original preview bytes and one trailing formatting byte, such
		// as a newline. Normalization still enforces the canonical apply
		// envelope ceiling before any new write.
		if err := core.ReadJSONLimit(w, r, &req, int64(MaxImportBytes+importApplyEnvelopeBytes+1)); err != nil {
			core.WriteError(w, err)
			return
		}
		if len(req.PreviewSHA256) != 64 || strings.Trim(req.PreviewSHA256, "0123456789abcdef") != "" {
			core.WriteError(w, invalid())
			return
		}
		doc, normalizeErr := NormalizeImportDocument(req.Document)
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if normalizeErr != nil {
			legacy, err := normalizeLegacyImportLookup(req.Document)
			if err == nil {
				mutation := importMutation(store, scope, key, req.PreviewSHA256, legacy)
				// The lenient parser exists only for genuine document-only
				// predecessor receipts. This lookup-only request cannot
				// match a current document-and-preview envelope.
				mutation.Request = nil
				result, found, replayErr := store.Replay(r.Context(), scope, mutation)
				if replayErr != nil || found {
					respond(w, result, replayErr, 200)
					return
				}
			}
			core.WriteError(w, normalizeErr)
			return
		}
		result, err := applyPreparedImport(r.Context(), store, scope, key, req.PreviewSHA256, doc)
		respond(w, json.RawMessage(result), err, 200)
	}
}
func importSelector(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.PathValue("source_key")
	if !importKey.MatchString(key) {
		core.WriteError(w, invalid())
		return "", false
	}
	return key, true
}
func readImportHTTP(store *core.Store, historical bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := importScope(store, w, r, false)
		if !ok {
			return
		}
		source, ok := importSelector(w, r)
		if !ok {
			return
		}
		revision := int64(0)
		if historical {
			var err error
			revision, err = strconv.ParseInt(r.PathValue("revision"), 10, 64)
			if err != nil || revision < 1 || strconv.FormatInt(revision, 10) != r.PathValue("revision") {
				core.WriteError(w, invalid())
				return
			}
		}
		var out ImportRecord
		err := store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			out, err = readVerifiedImportRecord(ctx, tx, scope.ProjectID, source, revision)
			return err
		})
		respond(w, out, err, 200)
	}
}

// Each admitted history request may retain limit+1 full source records. Limit
// that lifetime independently of the reader pool, since the SQL transaction
// ends before canonicalization and hashing. This is shared across all projects
// handled by one mounted history route.
const maxImportHistoryInFlight = 2
const importHistoryAdmissionTimeout = 2 * time.Second

func withImportHistoryAdmission(ctx context.Context, slots chan struct{}, read func() (Page[ImportHistorySummary], error)) (Page[ImportHistorySummary], error) {
	deadline := time.Now().Add(importHistoryAdmissionTimeout)
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return Page[ImportHistorySummary]{}, core.NormalizeStorageError(ctx.Err())
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return Page[ImportHistorySummary]{}, core.NormalizeStorageError(err)
		}
		return Page[ImportHistorySummary]{}, core.NormalizeStorageError(context.DeadlineExceeded)
	}
	// A slot becoming ready at the same instant as either deadline must
	// not start a new read. An admitted read still uses the request context.
	timer.Stop()
	if err := ctx.Err(); err != nil {
		return Page[ImportHistorySummary]{}, core.NormalizeStorageError(err)
	}
	if !time.Now().Before(deadline) {
		return Page[ImportHistorySummary]{}, core.NormalizeStorageError(context.DeadlineExceeded)
	}
	return read()
}

func importHistoryHTTP(store *core.Store, admit importHistoryAdmission) http.HandlerFunc {
	slots := make(chan struct{}, maxImportHistoryInFlight)
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := importScope(store, w, r, false, "limit", "cursor")
		if !ok {
			return
		}
		source, ok := importSelector(w, r)
		if !ok {
			return
		}
		limit, err := pageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		filter := "map.import-history:" + source + ":revision-desc"
		before, err := revisionCursor(store, scope, filter, r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		out, err := admit(r.Context(), slots, func() (Page[ImportHistorySummary], error) {
			return readImportHistoryPage(r.Context(), store, scope, source, filter, limit, before)
		})
		respond(w, out, err, 200)
	}
}

func readImportHistoryPage(ctx context.Context, store *core.Store, scope core.Scope, source, filter string, limit int, before int64) (Page[ImportHistorySummary], error) {
	type retainedRow struct {
		item        ImportHistorySummary
		raw, digest string
	}
	const retainedRows = `SELECT CASE WHEN typeof(h.revision)='integer' THEN h.revision END,
 CASE WHEN typeof(h.actor_id)='text' AND octet_length(h.actor_id)<=128*` + importTextStorageScale + ` THEN h.actor_id END,
 CASE WHEN typeof(h.worker_id)='text' AND octet_length(h.worker_id)<=128*` + importTextStorageScale + ` THEN h.worker_id END,
 CASE WHEN typeof(h.created_at)='text' AND octet_length(h.created_at)<=64*` + importTextStorageScale + ` THEN h.created_at END,
 CASE WHEN typeof(h.record_json)='text' AND octet_length(h.record_json)<=?*` + importTextStorageScale + ` THEN h.record_json END,
 CASE WHEN typeof(p.record_sha256)='text' AND octet_length(p.record_sha256)=64*` + importTextStorageScale + ` THEN p.record_sha256 END
 FROM project_map_import_history h LEFT JOIN project_map_import_source_proofs p USING(project_id,source_key,revision)
 WHERE h.project_id=? AND h.source_key=?`
	readRow := func(row interface{ Scan(...any) error }, expected int64) (retainedRow, error) {
		var item ImportHistorySummary
		var actor, worker, at, raw, digest sql.NullString
		var revision sql.NullInt64
		if err := row.Scan(&revision, &actor, &worker, &at, &raw, &digest); err != nil {
			return retainedRow{}, err
		}
		if !revision.Valid || !actor.Valid || !worker.Valid || !at.Valid || !raw.Valid || !digest.Valid {
			return retainedRow{}, unavailable()
		}
		item.Revision, item.ActorID, item.WorkerID, item.CreatedAt = revision.Int64, actor.String, worker.String, at.String
		if item.Revision < 1 || item.Revision != expected || !validID(item.ActorID) || !validID(item.WorkerID) || !validStamp(item.CreatedAt) {
			return retainedRow{}, unavailable()
		}
		return retainedRow{item: item, raw: raw.String, digest: digest.String}, nil
	}
	verify := func(row retainedRow) error {
		if err := ctx.Err(); err != nil {
			return core.NormalizeStorageError(err)
		}
		item := row.item
		if row.digest != importSourceProof(row.raw, item.ActorID, item.WorkerID, item.CreatedAt) {
			return unavailable()
		}
		record, err := decodeImportRecord(row.raw)
		if err != nil || record.SourceKey != source || record.Revision != item.Revision ||
			record.ActorID != item.ActorID || record.WorkerID != item.WorkerID || record.CreatedAt != item.CreatedAt {
			return unavailable()
		}
		return nil
	}
	var head retainedRow
	retained := make([]retainedRow, 0, limit+1)
	err := store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		// A complete list needs the same current and immutable head, including
		// on continuations where the head is outside the page. Compare in
		// SQLite without transferring either JSON value to Go.
		var current, latest sql.NullInt64
		var sameRecord sql.NullBool
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(s.revision)='integer' THEN s.revision END,
 CASE WHEN typeof(h.revision)='integer' THEN h.revision END,
 `+compareBoundedImportHeadJSON+`
 FROM project_map_import_sources s LEFT JOIN project_map_import_history h ON h.project_id=s.project_id AND h.source_key=s.source_key AND h.revision=(
   SELECT newest.revision FROM project_map_import_history newest
   WHERE newest.project_id=s.project_id AND newest.source_key=s.source_key ORDER BY newest.revision DESC LIMIT 1)
 WHERE s.project_id=?2 AND s.source_key=?3`, MaxImportRecordBytes, scope.ProjectID, source).Scan(&current, &latest, &sameRecord)
		if err == sql.ErrNoRows {
			return missingImportSource(ctx, tx, scope.ProjectID, source, true)
		}
		if err != nil {
			return err
		}
		if !current.Valid || current.Int64 < 1 || !latest.Valid || current.Int64 != latest.Int64 || !sameRecord.Valid || !sameRecord.Bool {
			return unavailable()
		}
		if err := requireImportProofHead(ctx, tx, scope.ProjectID, source, current.Int64); err != nil {
			return err
		}
		expected := current.Int64
		if before > 0 {
			var retainedAnchor bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_map_import_history
				WHERE project_id=? AND source_key=? AND revision=?)`, scope.ProjectID, source, before).Scan(&retainedAnchor); err != nil {
				return err
			}
			if !retainedAnchor || before > current.Int64 {
				return unavailable()
			}
			// The current head is outside continuation pages. Capture
			// it with the same bounded proof inputs and authorized snapshot.
			head, err = readRow(tx.QueryRowContext(ctx, retainedRows+` AND h.revision=?`,
				MaxImportRecordBytes, scope.ProjectID, source, current.Int64), current.Int64)
			if err == sql.ErrNoRows {
				return unavailable()
			}
			if err != nil {
				return err
			}
			expected = before - 1
		}
		// Check attribution against the same retained proof used by
		// detail reads. Stream at most the page and its one lookahead,
		// with explicit bounds before any proof input is materialized.
		query := retainedRows
		args := []any{MaxImportRecordBytes, scope.ProjectID, source}
		if before > 0 {
			query += ` AND h.revision<?`
			args = append(args, before)
		}
		query += ` ORDER BY h.revision DESC LIMIT ?`
		args = append(args, limit+1)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := readRow(rows, expected)
			if err != nil {
				return err
			}
			retained = append(retained, row)
			expected--
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// A terminal page must reach revision one, even if a
		// missing suffix leaves no rows to scan. Work remains bounded
		// by the indexed page and its single lookahead row.
		if len(retained) <= limit && expected != 0 {
			return unavailable()
		}
		return nil
	})
	if err != nil {
		return Page[ImportHistorySummary]{}, err
	}
	// These owned strings were copied from one authorized snapshot.
	// Verify the head, page, and lookahead without holding the read transaction
	// through canonicalization and hashing. The first page already has the head.
	if before > 0 {
		if err := verify(head); err != nil {
			return Page[ImportHistorySummary]{}, err
		}
	}
	out := Page[ImportHistorySummary]{Items: make([]ImportHistorySummary, 0, limit), HasMore: len(retained) > limit}
	for i, row := range retained {
		if err := verify(row); err != nil {
			return Page[ImportHistorySummary]{}, err
		}
		if i < limit {
			out.Items = append(out.Items, row.item)
		}
	}
	if err := ctx.Err(); err != nil {
		return Page[ImportHistorySummary]{}, core.NormalizeStorageError(err)
	}
	if out.HasMore {
		out.Cursor = store.Cursor(scope, filter, strconv.FormatInt(out.Items[len(out.Items)-1].Revision, 10))
	}
	return out, nil
}
