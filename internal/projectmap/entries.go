package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"bytes"
	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
)

// Register mounts provider-free project-map and job association endpoints.
func Register(mux apiroutes.Registrar, store *core.Store) {
	registerImport(mux, store)
	base := "/api/v1/projects/{project_id}"
	apiroutes.Client(mux).HandleFunc("POST "+base+"/map/entries", createEntry(store))
	apiroutes.Client(mux).HandleFunc("PUT "+base+"/map/entries/{entry_id}", replaceEntry(store))
	apiroutes.Client(mux).HandleFunc("PATCH "+base+"/map/entries/{entry_id}", updateEntry(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/map/entries", listEntries(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/map/editorial", editorialEntries(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/map/entries/{entry_id}", getEntry(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/map/entries/{entry_id}/history", entryHistory(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/map/entries/{entry_id}/history/{revision}", getRevision(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/jobs/{job_id}/workstream", getJobWorkstream(store))
	apiroutes.Client(mux).HandleFunc("PUT "+base+"/jobs/{job_id}/workstream", replaceJobWorkstream(store))
	apiroutes.Client(mux).HandleFunc("GET "+base+"/jobs/{job_id}/workstream/history", jobWorkstreamHistory(store))
}
func scopeFor(store *core.Store, w http.ResponseWriter, r *http.Request, permission string, keys ...string) (core.Scope, bool) {
	scope, err := store.Scope(r, permission)
	if err == nil {
		_, err = core.QueryKeys(r, "invalid_query", keys...)
	}
	if err != nil {
		core.WriteError(w, err)
		return core.Scope{}, false
	}
	return scope, true
}
func respond(w http.ResponseWriter, value any, err error, status int) {
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, status, value)
}
func selectedEntry(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("entry_id")
	if !entryID.MatchString(id) {
		core.WriteError(w, invalid())
		return "", false
	}
	return id, true
}
func pageLimit(r *http.Request) (int, error) {
	if _, ok := r.URL.Query()["limit"]; !ok {
		return 25, nil
	}
	return core.PageLimit(r)
}
func revisionCursor(store *core.Store, scope core.Scope, filter string, r *http.Request) (int64, error) {
	value, err := store.ParseCursor(scope, filter, r.URL.Query().Get("cursor"))
	if err != nil {
		return 0, err
	}
	if value == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != value {
		return 0, invalid()
	}
	return n, nil
}

const entryRevisionProjection = `CASE WHEN typeof(revision)='integer' THEN revision END`

func readEntry(ctx context.Context, tx importIdentityReader, project, id string) (Entry, error) {
	var summary Summary
	var title, state, raw sql.NullString
	var revision sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT id,kind,
 CASE WHEN typeof(title)='text' AND octet_length(title)<=240*`+importTextStorageScale+` THEN title END,
 CASE WHEN typeof(state)='text' AND octet_length(state)<=240*`+importTextStorageScale+` THEN state END,
 archived,`+entryRevisionProjection+`,`+entryBodyProjection+` FROM project_map_entries WHERE project_id=? AND id=?`, maxEntryBytes, project, id).Scan(&summary.ID, &summary.Kind, &title, &state, &summary.Archived, &revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, notFound()
	}
	if err != nil {
		return Entry{}, err
	}
	if !title.Valid || !state.Valid || !raw.Valid || !revision.Valid {
		return Entry{}, unavailable()
	}
	summary.Title, summary.State, summary.Revision = title.String, state.String, revision.Int64
	e, err := decodeEntry(raw.String)
	if err != nil {
		return Entry{}, err
	}
	if e.ProjectID != project || e.ID != id || summary != (Summary{e.ID, e.Kind, e.Title, e.State, e.Archived, e.Revision}) {
		return Entry{}, unavailable()
	}
	return e, nil
}
func entryExists(ctx context.Context, tx *sql.Tx, project, id string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM project_map_entries WHERE project_id=? AND id=?`, project, id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound()
	}
	return err
}
func writeEntry(ctx context.Context, tx *sql.Tx, scope core.Scope, e Entry, create bool) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO project_map_entries(project_id,id,kind,title,state,archived,revision,state_json) VALUES(?,?,?,?,?,?,?,?)`, e.ProjectID, e.ID, e.Kind, e.Title, e.State, e.Archived, e.Revision, string(data))
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE project_map_entries SET title=?,state=?,archived=?,revision=?,state_json=? WHERE project_id=? AND id=?`, e.Title, e.State, e.Archived, e.Revision, string(data), e.ProjectID, e.ID)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO project_map_entry_history(project_id,entry_id,revision,actor_id,state_json,created_at) VALUES(?,?,?,?,?,?)`, e.ProjectID, e.ID, e.Revision, scope.PrincipalID, string(data), e.UpdatedAt)
	if err != nil {
		return err
	}
	kind := "map.entry_updated"
	if create {
		kind = "map.entry_created"
	}
	return core.AppendEvent(ctx, tx, scope, kind, e.ID, e.Revision, map[string]string{"entry_id": e.ID})
}
func createEntry(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "write")
		if !ok {
			return
		}
		var req editableRequest
		if err := core.ReadJSON(w, r, &req); err != nil {
			core.WriteError(w, err)
			return
		}
		value, err := req.value()
		if err != nil {
			core.WriteError(w, err)
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "map.entries.create", Target: "map.entries", Key: key, Request: value}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return createEntryTx(ctx, tx, scope, value)
		})
		respond(w, json.RawMessage(result), err, 201)
	}
}
func replaceEntry(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "write")
		if !ok {
			return
		}
		id, ok := selectedEntry(w, r)
		if !ok {
			return
		}
		var raw replaceRequest
		if err := core.ReadJSON(w, r, &raw); err != nil {
			core.WriteError(w, err)
			return
		}
		if !validGuard(raw.ExpectedRevision, 1) || raw.Entry == nil {
			core.WriteError(w, invalid())
			return
		}
		value, err := raw.Entry.value()
		if err != nil {
			core.WriteError(w, err)
			return
		}
		req := replacement{*raw.ExpectedRevision, value}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "map.entries.replace", Target: id, Key: key, Request: req}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return replaceEntryTx(ctx, tx, scope, id, req.ExpectedRevision, value)
		})
		respond(w, json.RawMessage(result), err, 200)
	}
}
func getEntry(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "read")
		if !ok {
			return
		}
		id, ok := selectedEntry(w, r)
		if !ok {
			return
		}
		var value Entry
		err := store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			value, err = readEntry(ctx, tx, scope.ProjectID, id)
			return err
		})
		respond(w, value, err, 200)
	}
}
func listEntries(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "read", "kind", "archived", "cursor", "limit")
		if !ok {
			return
		}
		query := r.URL.Query()
		kind := query.Get("kind")
		if values, present := query["kind"]; present && !validKind(values[0]) {
			core.WriteError(w, invalid())
			return
		}
		archived := false
		if v, present := query["archived"]; present {
			if v[0] != "true" && v[0] != "false" {
				core.WriteError(w, invalid())
				return
			}
			archived = v[0] == "true"
		}
		limit, err := pageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		filter := "map.entries:id-asc:" + kind + ":" + strconv.FormatBool(archived)
		after, err := store.ParseCursor(scope, filter, query.Get("cursor"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if after != "" && !entryID.MatchString(after) {
			core.WriteError(w, invalid())
			return
		}
		result := Page[Summary]{Items: make([]Summary, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			q := `SELECT id,kind,title,state,archived,revision FROM project_map_entries WHERE project_id=? AND archived=? AND id>?`
			args := []any{scope.ProjectID, archived, after}
			if kind != "" {
				q += ` AND kind=?`
				args = append(args, kind)
			}
			q += ` ORDER BY id LIMIT ?`
			args = append(args, limit+1)
			rows, err := tx.QueryContext(ctx, q, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item Summary
				if err = rows.Scan(&item.ID, &item.Kind, &item.Title, &item.State, &item.Archived, &item.Revision); err != nil {
					return err
				}
				if !entryID.MatchString(item.ID) || !validKind(item.Kind) || !named(item.Title, 240) || !short(item.State, 240) || item.Revision < 1 {
					return unavailable()
				}
				if len(result.Items) == limit {
					result.HasMore = true
					break
				}
				result.Items = append(result.Items, item)
			}
			if err = rows.Err(); err != nil {
				return err
			}
			if result.HasMore {
				result.Cursor = store.Cursor(scope, filter, result.Items[len(result.Items)-1].ID)
			}
			return nil
		})
		respond(w, result, err, 200)
	}
}
func entryHistory(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "read", "limit", "cursor")
		if !ok {
			return
		}
		id, ok := selectedEntry(w, r)
		if !ok {
			return
		}
		limit, err := pageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		filter := "map.entry-history:" + id + ":revision-desc"
		before, err := revisionCursor(store, scope, filter, r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result := Page[HistorySummary]{Items: make([]HistorySummary, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if err := entryExists(ctx, tx, scope.ProjectID, id); err != nil {
				return err
			}
			query, args := entryHistoryQuery(scope.ProjectID, id, before, limit+1)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item HistorySummary
				var actor, createdAt sql.NullString
				var revision sql.NullInt64
				if err = rows.Scan(&revision, &actor, &createdAt); err != nil {
					return err
				}
				item.ActorID, item.CreatedAt, item.Revision = actor.String, createdAt.String, revision.Int64
				if !revision.Valid || item.Revision < 1 || !actor.Valid || !validID(item.ActorID) || !createdAt.Valid || len(item.CreatedAt) > maxEntryStampBytes || !validStamp(item.CreatedAt) {
					return unavailable()
				}
				if len(result.Items) == limit {
					result.HasMore = true
					break
				}
				result.Items = append(result.Items, item)
			}
			if err = rows.Err(); err != nil {
				return err
			}
			if result.HasMore {
				result.Cursor = store.Cursor(scope, filter, strconv.FormatInt(result.Items[len(result.Items)-1].Revision, 10))
			}
			return nil
		})
		respond(w, result, err, 200)
	}
}

func entryHistoryQuery(project, id string, before int64, limit int) (string, []any) {
	query := `SELECT ` + entryRevisionProjection + `,` + entryActorProjection + `,` + entryStampProjection + ` FROM project_map_entry_history WHERE project_id=? AND entry_id=?`
	args := []any{maxProjectMapIDBytes, maxEntryStampBytes, project, id}
	if before > 0 {
		query += ` AND revision<?`
		args = append(args, before)
	}
	return query + ` ORDER BY revision DESC LIMIT ?`, append(args, limit)
}

// ReadRevision returns one exact retained map revision through the same bounded
// canonical decoder used by the authenticated history endpoint.
func ReadRevision(ctx context.Context, tx *sql.Tx, project, id string, rev int64) (Revision, error) {
	if ctx == nil || tx == nil || !validID(project) || !entryID.MatchString(id) || rev < 1 {
		return Revision{}, invalid()
	}
	return readCapturedEntryRevision(ctx, tx, project, id, rev)
}

// SQLite measures stored bytes in its database encoding. The coarse SQL
// projections bound materialization; decodeEntry and the revision checks
// enforce the exact UTF-8, identity and timestamp contracts after scanning.
const entryBodyProjection = `CASE WHEN typeof(state_json)='text' AND octet_length(state_json)<=?*` + importTextStorageScale + ` THEN state_json END`
const entryActorProjection = `CASE WHEN typeof(actor_id)='text' AND octet_length(actor_id)<=?*` + importTextStorageScale + ` THEN actor_id END`
const entryStampProjection = `CASE WHEN typeof(created_at)='text' AND octet_length(created_at)<=?*` + importTextStorageScale + ` THEN created_at END`
const entryRevisionColumns = entryRevisionProjection + `,` + entryActorProjection + `,` + entryStampProjection + `,` + entryBodyProjection
const maxEntryStampBytes = 64

func capturedEntryRevisionRow(ctx context.Context, q importIdentityReader, project, id string, rev int64) *sql.Row {
	return q.QueryRowContext(ctx, `SELECT `+entryRevisionColumns+` FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`, maxProjectMapIDBytes, maxEntryStampBytes, maxEntryBytes, project, id, rev)
}

func readCapturedEntryRevision(ctx context.Context, q importIdentityReader, project, id string, rev int64) (Revision, error) {
	var value Revision
	var actor, created, raw sql.NullString
	err := capturedEntryRevisionRow(ctx, q, project, id, rev).Scan(&value.Revision, &actor, &created, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, notFound()
	}
	if err != nil {
		return Revision{}, err
	}
	if !raw.Valid || !actor.Valid || !created.Valid || !validID(actor.String) || len(created.String) > maxEntryStampBytes {
		return Revision{}, unavailable()
	}
	value.ActorID, value.CreatedAt = actor.String, created.String
	value.State, err = decodeEntry(raw.String)
	if err != nil {
		return Revision{}, err
	}
	if value.Revision != rev || value.State.ID != id || value.State.ProjectID != project || value.State.Revision != rev || value.State.UpdatedAt != value.CreatedAt || (rev == 1 && value.State.CreatedAt != value.CreatedAt) {
		return Revision{}, unavailable()
	}
	if rev > 1 {
		var original sql.NullString
		err := q.QueryRowContext(ctx, `SELECT `+entryStampProjection+`
			FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=1`, maxEntryStampBytes, project, id).Scan(&original)
		if errors.Is(err, sql.ErrNoRows) {
			return Revision{}, unavailable()
		}
		if err != nil {
			return Revision{}, err
		}
		if !original.Valid || value.State.CreatedAt != original.String {
			return Revision{}, unavailable()
		}
	}
	return value, nil
}

func getRevision(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "read")
		if !ok {
			return
		}
		id, ok := selectedEntry(w, r)
		if !ok {
			return
		}
		rev, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
		if err != nil || rev < 1 || strconv.FormatInt(rev, 10) != r.PathValue("revision") {
			core.WriteError(w, invalid())
			return
		}
		var value Revision
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			value, err = ReadRevision(ctx, tx, scope.ProjectID, id, rev)
			return err
		})
		respond(w, value, err, 200)
	}
}

// These transaction helpers are shared by ordinary mutations and prepared
// imports. Their caller owns authorization, admission, receipt and commit.
func createEntryTx(ctx context.Context, tx *sql.Tx, scope core.Scope, value Editable) (Receipt, error) {
	if err := validateEditable(value); err != nil {
		return Receipt{}, err
	}
	at := stamp()
	e := entry(value, scope.ProjectID, core.NewID("map_entry"), 1, at, at)
	if err := writeEntry(ctx, tx, scope, e, true); err != nil {
		return Receipt{}, err
	}
	return Receipt{e.ID, 1, "created"}, nil
}
func admitEntryReplacement(current Entry, expected int64, value Editable) (bool, error) {
	if !validGuard(&expected, 1) {
		return false, invalid()
	}
	if current.Revision != expected {
		return false, conflict(current.Revision)
	}
	if err := validateEditable(value); err != nil {
		return false, err
	}
	old := editable(current)
	if old.Kind != value.Kind || !retainsPhases(old, value) {
		return false, invalid()
	}
	return !equalEditable(old, value), nil
}
func replaceEntryTx(ctx context.Context, tx *sql.Tx, scope core.Scope, id string, expected int64, value Editable) (Receipt, error) {
	current, err := readEntry(ctx, tx, scope.ProjectID, id)
	if err != nil {
		return Receipt{}, err
	}
	return replaceCurrentEntryTx(ctx, tx, scope, current, expected, value)
}

func replaceCurrentEntryTx(ctx context.Context, tx *sql.Tx, scope core.Scope, current Entry, expected int64, value Editable) (Receipt, error) {
	changed, err := admitEntryReplacement(current, expected, value)
	if err != nil {
		return Receipt{}, err
	}
	if !changed {
		return Receipt{current.ID, current.Revision, "unchanged"}, nil
	}
	next := entry(value, scope.ProjectID, current.ID, current.Revision+1, current.CreatedAt, stamp())
	if err := writeEntry(ctx, tx, scope, next, false); err != nil {
		return Receipt{}, err
	}
	return Receipt{current.ID, next.Revision, "updated"}, nil
}

type updateRequest struct {
	ExpectedRevision *int64          `json:"expected_revision"`
	Changes          json.RawMessage `json:"changes"`
}

// normalizeChanges validates only supplied fields. Kind-specific combinations
// and retained phase identities are checked after merging inside the transaction.
func normalizeChanges(data []byte) (map[string]json.RawMessage, error) {
	if strictjson.Validate(data) != nil {
		return nil, invalid()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return nil, invalid()
	}
	for name, raw := range fields {
		if name == "kind" || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, invalid()
		}
	}
	candidate := make(map[string]json.RawMessage, len(fields)+2)
	for name, raw := range fields {
		candidate[name] = raw
	}
	candidate["kind"] = json.RawMessage(`"workstream"`)
	if _, ok := candidate["title"]; !ok {
		candidate["title"] = json.RawMessage(`"partial update"`)
	}
	trigger := candidate["trigger"]
	delete(candidate, "trigger")
	encoded, _ := json.Marshal(candidate)
	var request editableRequest
	if strictjson.Decode(encoded, &request) != nil {
		return nil, invalid()
	}
	value, err := request.fields()
	if err != nil {
		return nil, err
	}
	var triggerValue string
	if trigger != nil && (json.Unmarshal(trigger, &triggerValue) != nil || !text(triggerValue, 8<<10)) {
		return nil, invalid()
	}
	normalized, _ := json.Marshal(value)
	var all map[string]json.RawMessage
	_ = json.Unmarshal(normalized, &all)
	// Zero position is omitted by full snapshots, but remains an explicit change.
	all["position"], _ = json.Marshal(value.Position)
	for name := range fields {
		if name == "trigger" {
			fields[name], _ = json.Marshal(triggerValue)
		} else {
			fields[name] = all[name]
		}
	}
	return fields, nil
}

func updateEntry(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "write")
		if !ok {
			return
		}
		id, ok := selectedEntry(w, r)
		if !ok {
			return
		}
		var request updateRequest
		if err := core.ReadJSON(w, r, &request); err != nil {
			core.WriteError(w, err)
			return
		}
		if !validGuard(request.ExpectedRevision, 1) {
			core.WriteError(w, invalid())
			return
		}
		changes, err := normalizeChanges(request.Changes)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		normalized := struct {
			ExpectedRevision int64                      `json:"expected_revision"`
			Changes          map[string]json.RawMessage `json:"changes"`
		}{*request.ExpectedRevision, changes}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "map.entries.update", Target: id, Key: key, Request: normalized}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			current, err := readEntry(ctx, tx, scope.ProjectID, id)
			if err != nil {
				return nil, err
			}
			value := editable(current)
			// Decode may reuse slice backing arrays; keep the current snapshot immutable
			// until validation and equality checks complete.
			value.Phases = append([]Phase{}, current.Phases...)
			value.Links = append([]Link{}, current.Links...)
			encoded, _ := json.Marshal(changes)
			if strictjson.Decode(encoded, &value) != nil {
				return nil, invalid()
			}
			return replaceCurrentEntryTx(ctx, tx, scope, current, normalized.ExpectedRevision, value)
		})
		respond(w, json.RawMessage(result), err, http.StatusOK)
	}
}
