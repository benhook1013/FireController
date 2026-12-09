package projectmap

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/benhook1013/FireController/internal/core"
)

// Match the editor's supported integer range. Missing positions use zero.
// Keep invalid positions NULL in selected rows, so retained malformed rows
// are never accepted as ordinary zero-position entries.
const editorialPositionProjection = `CASE WHEN json_valid(state_json) THEN
 CASE COALESCE(json_type(state_json,'$.position'),'null')
 WHEN 'null' THEN 0
 WHEN 'integer' THEN CASE WHEN json_extract(state_json,'$.position') BETWEEN 0 AND 1000000
 THEN json_extract(state_json,'$.position') END END END`

// The index and seek share a fixed integer sentinel for invalid positions.
// In particular, an unrelated archived row cannot store a large text key.
const editorialPositionSQL = `COALESCE(` + editorialPositionProjection + `,-1)`

// Bound response fields before SQLite transfers them into Go, independently
// of the index key.
const editorialBaseColumns = `SELECT
 CASE WHEN typeof(id)='text' AND octet_length(id)<=42*` + importTextStorageScale + ` THEN id END,
 CASE WHEN typeof(kind)='text' AND octet_length(kind)<=16*` + importTextStorageScale + ` THEN kind END,
 CASE WHEN typeof(title)='text' AND octet_length(title)<=240*` + importTextStorageScale + ` THEN title END,
 CASE WHEN typeof(state)='text' AND octet_length(state)<=240*` + importTextStorageScale + ` THEN state END,
 CASE WHEN typeof(archived)='integer' THEN archived END,
 CASE WHEN typeof(revision)='integer' THEN revision END,` + entryBodyProjection + `,` + editorialPositionProjection + ` FROM project_map_entries WHERE project_id=? AND archived=0`
const editorialColumns = editorialBaseColumns + ` AND `
const editorialFirstPageQuery = editorialBaseColumns + ` ORDER BY ` + editorialPositionSQL + `,id LIMIT ?`
const editorialSamePositionQuery = editorialColumns + editorialPositionSQL + `=? AND id>? ORDER BY id LIMIT ?`
const editorialLaterPositionQuery = editorialColumns + editorialPositionSQL + `>? ORDER BY ` + editorialPositionSQL + `,id LIMIT ?`

const editorialCursorScope = "map.editorial:position-id-asc:v1"

type editorialPosition struct {
	Position int64  `json:"position"`
	ID       string `json:"id"`
}

func editorialEntries(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFor(store, w, r, "read", "limit", "cursor")
		if !ok {
			return
		}
		limit := 5
		if _, present := r.URL.Query()["limit"]; present {
			var err error
			limit, err = core.PageLimit(r)
			if err != nil || limit > 10 {
				core.WriteError(w, invalid())
				return
			}
		}
		cursor := r.URL.Query().Get("cursor")
		if _, present := r.URL.Query()["cursor"]; present && cursor == "" {
			core.WriteError(w, invalid())
			return
		}
		raw, err := store.ParseCursor(scope, editorialCursorScope, cursor)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if cursor != "" && raw == "" {
			core.WriteError(w, invalid())
			return
		}
		after := editorialPosition{Position: -1}
		if raw != "" {
			if json.Unmarshal([]byte(raw), &after) != nil || after.Position < 0 || after.Position > 1000000 || !entryID.MatchString(after.ID) {
				core.WriteError(w, invalid())
				return
			}
			canonical, _ := json.Marshal(after)
			if string(canonical) != raw {
				core.WriteError(w, invalid())
				return
			}
		}
		result := Page[Entry]{Items: make([]Entry, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			// Equality on position plus an ID seek handles a tied-position suffix;
			// the second range starts at later positions. Together they decode at most
			// limit+1 full entries, without scanning an earlier cursor prefix.
			readPage := func(query string, args ...any) error {
				rows, err := tx.QueryContext(ctx, query, args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var id, kind, title, state, body sql.NullString
					var archived, revision, pos sql.NullInt64
					if err := rows.Scan(&id, &kind, &title, &state, &archived, &revision, &body, &pos); err != nil {
						return err
					}
					if !id.Valid || !kind.Valid || !title.Valid || !state.Valid || !archived.Valid || archived.Int64 != 0 ||
						!revision.Valid || !body.Valid || !pos.Valid || pos.Int64 < 0 || pos.Int64 > 1000000 {
						return unavailable()
					}
					summary := Summary{id.String, kind.String, title.String, state.String, false, revision.Int64}
					value, err := decodeEntry(body.String)
					if err != nil {
						return err
					}
					if value.ProjectID != scope.ProjectID || summary != (Summary{value.ID, value.Kind, value.Title, value.State, value.Archived, value.Revision}) || value.Archived || value.Position != pos.Int64 {
						return unavailable()
					}
					result.Items = append(result.Items, value)
				}
				return rows.Err()
			}
			if raw == "" {
				if err := readPage(editorialFirstPageQuery, maxEntryBytes, scope.ProjectID, limit+1); err != nil {
					return err
				}
			} else {
				if err := readPage(editorialSamePositionQuery, maxEntryBytes, scope.ProjectID, after.Position, after.ID, limit+1); err != nil {
					return err
				}
				if remaining := limit + 1 - len(result.Items); remaining > 0 {
					if err := readPage(editorialLaterPositionQuery, maxEntryBytes, scope.ProjectID, after.Position, remaining); err != nil {
						return err
					}
				}
			}
			if len(result.Items) > limit {
				result.Items = result.Items[:limit]
				result.HasMore = true
			}

			if result.HasMore {
				last := result.Items[len(result.Items)-1]
				encoded, _ := json.Marshal(editorialPosition{last.Position, last.ID})
				result.Cursor = store.Cursor(scope, editorialCursorScope, string(encoded))
			}
			return nil
		})
		respond(w, result, err, http.StatusOK)
	}
}
