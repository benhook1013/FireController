package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxProjectHandleBytes = 63

// ValidRetainedProjectID checks whether a retained project identity can be
// carried in browser sessions. It is not a stored project ID format.
func ValidRetainedProjectID(value string) bool {
	return value != "" && len(value) <= 128 && utf8.ValidString(value) && value != "." && value != ".." && !strings.ContainsAny(value, "/\\%?#") && strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

var projectHandleSchema = [][]string{{
	`CREATE TABLE project_handles(project_id TEXT PRIMARY KEY REFERENCES projects(id),handle TEXT NOT NULL UNIQUE CHECK(length(handle) BETWEEN 1 AND 63 AND handle=lower(handle) AND handle NOT GLOB '*[^a-z0-9-]*' AND substr(handle,1,1)<>'-' AND substr(handle,-1,1)<>'-'))`,
}}

func (s *Store) ensureProjectHandles(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, "project_handles", projectHandleSchema, validateProjectHandleLayout, backfillProjectHandles)
}

func validateProjectHandleLayout(ctx context.Context, conn *sql.Conn, version int) error {
	if version == 0 {
		var occupied bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE name='project_handles' COLLATE NOCASE AND type IN ('table','index','view'))`).Scan(&occupied); err != nil {
			return storageError(err)
		}
		if occupied {
			return Fail("schema_invalid", "The unstamped project handle namespace is already in use.", 500)
		}
		// The earlier storage schema permits opaque text identities. Invalid
		// SQLite storage classes cannot survive string scanning and rebinding.
		valid, err := StoredProjectHandlePredecessorValid(ctx, conn)
		if err != nil {
			return storageError(err)
		}
		if !valid {
			return Fail("schema_invalid", "The retained project identities or names are invalid.", 500)
		}
		return validateRetainedPublicationNamespace(ctx, conn)
	}
	valid, err := ProjectHandleTableValid(ctx, conn)
	if err != nil {
		return storageError(err)
	}
	if !valid {
		return Fail("schema_invalid", "The installed project handle schema is missing or incompatible.", 500)
	}
	valid, err = ProjectHandleBindingsValid(ctx, conn)
	if err != nil {
		return storageError(err)
	}
	if !valid {
		return Fail("schema_invalid", "The installed project handle bindings are incomplete or incompatible.", 500)
	}
	publications, err := retainedProjectPublicationTableInstalled(ctx, conn)
	if err != nil {
		return err
	}
	valid, err = ProjectHandleAddressesValid(ctx, conn, publications)
	if err != nil {
		return storageError(err)
	}
	if !valid {
		return Fail("schema_invalid", "The installed project handle addresses are invalid or conflict with another project identity.", 500)
	}
	return nil
}

// StoredProjectHandlePredecessorValid checks the inputs required by the
// unstamped domain's backfill. A NULL project name cannot be scanned into the
// handle generator's string; an empty name is supported.
func StoredProjectHandlePredecessorValid(ctx context.Context, q interface {
	projectHandleReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM projects WHERE name IS NULL)").Scan(&valid)
	if err != nil || !valid {
		return valid, err
	}
	return StoredProjectIDsValid(ctx, q)
}

const invalidStoredProjectID = `typeof(id)<>'text' OR length(CAST(id AS BLOB))=0`

// StoredProjectIDsValid checks the storage class and representation needed
// before backfill reads and rebinds opaque identities. Validate UTF-16 bytes
// before SQLite converts them for the Go driver: decoded replacement scalars
// cannot represent an invalid retained key when it is rebound.
func StoredProjectIDsValid(ctx context.Context, q interface {
	projectHandleReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (bool, error) {
	available, err := retainedProjectRowIDAvailable(ctx, q)
	if err != nil || !available {
		return false, err
	}
	var valid bool
	var encoding string
	err = q.QueryRowContext(ctx, `SELECT
		NOT EXISTS(SELECT 1 FROM projects WHERE `+invalidStoredProjectID+`),
		(SELECT encoding FROM pragma_encoding)`).Scan(&valid, &encoding)
	if err != nil || !valid {
		return valid, err
	}
	var order binary.ByteOrder
	switch encoding {
	case "UTF-16le":
		order = binary.LittleEndian
	case "UTF-16be":
		order = binary.BigEndian
	default:
		return true, nil
	}
	return validateRetainedUTF16ProjectIDs(ctx, q, order)
}

func validUTF16ProjectID(id []byte, order binary.ByteOrder) bool {
	if len(id) == 0 || len(id)%2 != 0 {
		return false
	}
	pendingLow := false
	for offset := 0; offset < len(id); offset += 2 {
		unit := order.Uint16(id[offset:])
		low := 0xdc00 <= unit && unit <= 0xdfff
		if pendingLow != low {
			return false
		}
		pendingLow = 0xd800 <= unit && unit <= 0xdbff
	}
	return !pendingLow
}

// ProjectHandleTableValid is the shared startup and backup physical layout test.
func ProjectHandleTableValid(ctx context.Context, q projectHandleReader) (bool, error) {
	return exactTableWithoutSideEffects(ctx, q, "project_handles", projectHandleSchema[0][0])
}

// ProjectHandleBindingsValid checks the one-to-one bindings of the canonical
// layout using exact stored identities, not the browser transport grammar.
func ProjectHandleBindingsValid(ctx context.Context, q interface {
	projectHandleReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (bool, error) {
	valid, err := StoredProjectIDsValid(ctx, q)
	if err != nil || !valid {
		return valid, err
	}
	err = q.QueryRowContext(ctx, `SELECT NOT EXISTS(
		SELECT 1 FROM projects p WHERE NOT EXISTS(SELECT 1 FROM project_handles h WHERE h.project_id=p.id)
	) AND NOT EXISTS(
		SELECT 1 FROM project_handles h WHERE typeof(h.project_id)<>'text'
		OR NOT EXISTS(SELECT 1 FROM projects p WHERE p.id=h.project_id)
	)`).Scan(&valid)
	return valid, err
}

// ProjectHandleAddressesValid is the startup and backup address predicate.
// Bound the SQL projection for both SQLite encodings, including malformed
// text with an embedded NUL; ValidProjectHandle checks ASCII and byte length.
// Keep project IDs opaque, and allow a handle to match its own project ID or
// publication slug. The caller indicates whether publication is installed.
func ProjectHandleAddressesValid(ctx context.Context, q interface {
	projectHandleReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, publications bool) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT CASE
		WHEN typeof(h.handle)='text' AND length(CAST(h.handle AS BLOB))<=?
		AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.id=h.handle AND p.id<>h.project_id)
		THEN h.handle END
		FROM project_handles h`, 2*maxProjectHandleBytes)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var handle sql.NullString
		if err = rows.Scan(&handle); err != nil {
			return false, err
		}
		if !handle.Valid || !ValidProjectHandle(handle.String) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if !publications {
		return true, nil
	}
	var available bool
	err = q.QueryRowContext(ctx, `SELECT NOT EXISTS(
		SELECT 1 FROM project_handles h JOIN project_publications p ON p.slug=h.handle
		WHERE p.project_id<>h.project_id)`).Scan(&available)
	if err != nil || !available {
		return available, err
	}
	return ProjectPublicationIDsAvailable(ctx, q)
}

// ProjectPublicationIDsAvailable keeps publication aliases distinct from
// another project's retained identity before handles exist as well as after.
func ProjectPublicationIDsAvailable(ctx context.Context, q projectHandleReader) (bool, error) {
	var available bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(
		SELECT 1 FROM project_publications publication JOIN projects p ON p.id=publication.slug
		WHERE publication.project_id<>p.id)`).Scan(&available)
	return available, err
}

func validateRetainedPublicationNamespace(ctx context.Context, conn *sql.Conn) error {
	publications, err := retainedProjectPublicationTableInstalled(ctx, conn)
	if err != nil {
		return err
	}
	if publications {
		available, err := ProjectPublicationIDsAvailable(ctx, conn)
		if err != nil {
			return storageError(err)
		}
		if !available {
			return Fail("schema_invalid", "A retained publication slug conflicts with another project identity.", 500)
		}
	}
	return nil
}

// The live resolver and reservation path use any physically installed
// publication table, including predecessors that did not stamp the domain.
func projectPublicationTableInstalled(ctx context.Context, q projectHandleReader) (bool, error) {
	var installed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_publications' COLLATE NOCASE)`).Scan(&installed)
	return installed, err
}

// Startup must also refuse a stamped domain that has lost its physical table.
func retainedProjectPublicationTableInstalled(ctx context.Context, q projectHandleReader) (bool, error) {
	installed, err := projectPublicationTableInstalled(ctx, q)
	if err != nil {
		return false, storageError(err)
	}
	if installed {
		return true, nil
	}
	var stamped bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:public_site')`).Scan(&stamped); err != nil {
		return false, storageError(err)
	}
	if stamped {
		return false, Fail("schema_invalid", "The stamped publication table is missing.", 500)
	}
	return false, nil
}

const (
	projectHandleBackfillBatchSize   = 128
	projectHandleBackfillInlineBytes = 4096
	projectHandleChunkBytes          = 4096
)

func backfillProjectHandles(ctx context.Context, conn *sql.Conn) error {
	return backfillProjectHandlesOn(ctx, conn)
}

func backfillProjectHandlesOn(ctx context.Context, conn retainedProjectBackfill) error {
	type project struct {
		id, nameKind string
		name         sql.NullString
		bound        bool
	}
	available, err := retainedProjectRowIDAvailable(ctx, conn)
	if err != nil {
		return err
	}
	if !available {
		return Fail("schema_invalid", "The retained projects table does not have the required rowid layout.", 500)
	}
	var position retainedProjectPosition
	var encoding string
	readEncoding := func() error {
		if encoding != "" {
			return nil
		}
		return conn.QueryRowContext(ctx, `PRAGMA encoding`).Scan(&encoding)
	}
	for {
		tail, args := position.seek()
		// Keep a bounded ID as the keyset cursor even if its name needs
		// chunking. An oversized ID uses its hidden rowid to resume.
		small := `length(CAST(p.id AS BLOB))+length(CAST(p.name AS BLOB))<=?`
		rows, err := conn.QueryContext(ctx, `SELECT CASE WHEN length(CAST(p.id AS BLOB))<=? THEN p.id END,
			CASE WHEN `+small+` THEN p.name END, typeof(p.name),
			EXISTS(SELECT 1 FROM project_handles WHERE project_id=p.id),p._rowid_`+
			tail, append(append([]any{projectHandleBackfillInlineBytes, projectHandleBackfillInlineBytes}, args...), projectHandleBackfillBatchSize)...)
		if err != nil {
			return err
		}
		var batch []project
		var large bool
		var rowID int64
		for rows.Next() {
			var id, name sql.NullString
			var nameKind string
			var bound bool
			if err := rows.Scan(&id, &name, &nameKind, &bound, &rowID); err != nil {
				rows.Close()
				return err
			}
			if !id.Valid {
				large = true
				break
			}
			batch = append(batch, project{id.String, nameKind, name, bound})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, item := range batch {
			if !item.bound {
				var base string
				if item.name.Valid {
					base = derivedProjectHandle(item.name.String, item.id)
				} else {
					if err := readEncoding(); err != nil {
						return err
					}
					d, err := wideProjectHandleDerivation(ctx, conn, retainedProjectLocator{id: &item.id}, item.nameKind, encoding)
					if err != nil {
						return err
					}
					base = d.value(item.id)
				}
				if err := backfillProjectHandleBase(ctx, conn, item.id, base); err != nil {
					return err
				}
			}
			position.advance(item.id, sql.NullInt64{})
		}
		if large {
			if err := readEncoding(); err != nil {
				return err
			}
			if err := backfillWideProjectHandle(ctx, conn, retainedProjectLocator{rowID: rowID}, encoding); err != nil {
				return err
			}
			position.advance("", sql.NullInt64{Int64: rowID, Valid: true})
		} else if len(batch) < projectHandleBackfillBatchSize {
			return nil
		}
	}
}

func readProjectHandleChunks(id string, order binary.ByteOrder, read func(int64, int) ([]byte, error)) (string, error) {
	handle, err := readProjectHandleDerivation(order, read)
	if err != nil {
		return "", err
	}
	return handle.value(id), nil
}

func readProjectHandleDerivation(order binary.ByteOrder, read func(int64, int) ([]byte, error)) (projectHandleDerivation, error) {
	const chunkSize = projectHandleChunkBytes
	var handle projectHandleDerivation
	var pending [utf8.UTFMax]byte
	var nPending int
	for offset := int64(1); ; offset += chunkSize {
		chunk, err := read(offset, chunkSize)
		if err != nil {
			return projectHandleDerivation{}, err
		}
		last := len(chunk) < chunkSize
		data := chunk
		if nPending != 0 {
			data = append(pending[:nPending:nPending], chunk...)
		}
		for len(data) != 0 {
			var r rune
			var size int
			if order == nil {
				if !last && !utf8.FullRune(data) {
					break
				}
				r, size = utf8.DecodeRune(data)
			} else {
				if len(data) < 2 { // SQLite drops any final partial code unit.
					break
				}
				r, size = rune(order.Uint16(data)), 2
				if r >= 0xd800 && r < 0xe000 {
					if !last && len(data) < 4 {
						break
					}
					// Match SQLite's UTF-16-to-UTF-8 translation: any
					// surrogate takes the following unit when present,
					// even in malformed retained text. The translated
					// scalar never contributes an ASCII handle character.
					if len(data) >= 4 {
						size = 4
					}
					r = utf8.RuneError
				}
			}
			if handle.add(r) {
				return handle, nil
			}
			data = data[size:]
		}
		if last {
			return handle, nil
		}
		nPending = copy(pending[:], data)
	}
}

func backfillProjectHandleBase(ctx context.Context, conn projectHandleQuerier, id, base string) error {
	_, err := assignDerivedProjectHandle(ctx, conn, id, base)
	var conflict *Error
	if !errors.As(err, &conflict) || conflict.Code != "project_handle_conflict" {
		return err
	}
	// Preserve all earlier automatic assignments. For a predecessor store,
	// continue rather than making the routine creation bound a failure.
	_, err = assignMigrationFallbackHandleBase(ctx, conn, id, base)
	return err
}

// ValidProjectHandle is the public syntax shared by project creation and URL
// consumers. Handles are canonical lowercase ASCII path segments.
func ValidProjectHandle(value string) bool {
	if value == "" || len(value) > maxProjectHandleBytes || value[0] == '-' || value[len(value)-1] == '-' {
		return false
	}
	for _, c := range []byte(value) {
		if c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

type projectHandleDerivation struct {
	bytes     [maxProjectHandleBytes]byte
	n         int
	separator bool
}

func (d *projectHandleDerivation) add(r rune) bool {
	r = unicode.ToLower(r)
	if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
		if d.separator && d.n != 0 {
			d.bytes[d.n] = '-'
			d.n++
		}
		d.separator = false
		if d.n < len(d.bytes) {
			d.bytes[d.n] = byte(r)
			d.n++
		}
	} else if d.n != 0 {
		d.separator = true
	}
	return d.n == len(d.bytes)
}

func (d *projectHandleDerivation) value(projectID string) string {
	if d.n == 0 {
		return "project-" + stableHandleSuffix(projectID, 0)
	}
	return strings.TrimRight(string(d.bytes[:d.n]), "-")
}

func derivedProjectHandle(name, projectID string) string {
	var handle projectHandleDerivation
	for _, r := range name {
		if handle.add(r) {
			break
		}
	}
	return handle.value(projectID)
}

func stableHandleSuffix(projectID string, attempt int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("firecontroller/project-handle/v1\x00%s\x00%d", projectID, attempt)))
	return fmt.Sprintf("%x", sum[:4])
}

func suffixedProjectHandle(base, projectID string, attempt int) string {
	suffix := "-" + stableHandleSuffix(projectID, attempt)
	if len(base)+len(suffix) > maxProjectHandleBytes {
		base = strings.TrimRight(base[:maxProjectHandleBytes-len(suffix)], "-")
	}
	return base + suffix
}

// AssignProjectHandle creates the immutable initial handle in the caller's
// project-creation transaction. An explicit collision is never rewritten.
func AssignProjectHandle(ctx context.Context, tx *sql.Tx, projectID, name, explicit string) (string, error) {
	return assignProjectHandle(ctx, tx, projectID, name, explicit)
}

type projectHandleReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type projectHandleQuerier interface {
	projectHandleReader
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func assignProjectHandle(ctx context.Context, q projectHandleQuerier, projectID, name, explicit string) (string, error) {
	if explicit != "" {
		if !ValidProjectHandle(explicit) {
			return "", Fail("validation_failed", "Provide a lowercase project handle using letters, numbers, and interior hyphens.", 400)
		}
		assigned, err := insertProjectHandle(ctx, q, projectID, explicit)
		if err != nil {
			return "", err
		}
		if !assigned {
			return "", Fail("project_handle_conflict", "This project handle is already in use.", 409)
		}
		return explicit, nil
	}
	return assignDerivedProjectHandle(ctx, q, projectID, derivedProjectHandle(name, projectID))
}

func assignDerivedProjectHandle(ctx context.Context, q projectHandleQuerier, projectID, base string) (string, error) {
	for attempt := -1; attempt < 1024; attempt++ {
		handle := base
		if attempt >= 0 {
			handle = suffixedProjectHandle(base, projectID, attempt)
		}
		assigned, err := insertProjectHandle(ctx, q, projectID, handle)
		if err != nil {
			return "", err
		}
		if assigned {
			return handle, nil
		}
	}
	return "", Fail("project_handle_conflict", "A unique project handle could not be allocated.", 409)
}

func migrationFallbackHandle(base, projectID string, ordinal uint64) string {
	// Fixed-width ordinals keep candidates distinct for this project, even
	// when the base has to be shortened. Retained IDs/handles/slugs still
	// share the authoritative insertion check.
	suffix := fmt.Sprintf("-m%s-%016x", stableHandleSuffix(projectID, 0), ordinal)
	if len(base)+len(suffix) > maxProjectHandleBytes {
		base = strings.TrimRight(base[:maxProjectHandleBytes-len(suffix)], "-")
	}
	return base + suffix
}

func assignMigrationFallbackHandle(ctx context.Context, q projectHandleQuerier, projectID, name string) (string, error) {
	return assignMigrationFallbackHandleBase(ctx, q, projectID, derivedProjectHandle(name, projectID))
}

func assignMigrationFallbackHandleBase(ctx context.Context, q projectHandleQuerier, projectID, base string) (string, error) {
	// Only older schema backfill uses this branch, inside the existing
	// exclusive startup transaction and schema migration deadline.
	for ordinal := uint64(0); ; ordinal++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		handle := migrationFallbackHandle(base, projectID, ordinal)
		assigned, err := insertProjectHandle(ctx, q, projectID, handle)
		if err != nil {
			return "", err
		}
		if assigned {
			return handle, nil
		}
		if ordinal == ^uint64(0) {
			return "", Fail("project_handle_conflict", "A unique project handle could not be allocated.", 409)
		}
	}
}

// An unavailable candidate yields zero rows, not a SQLite error. The caller
// holds the writer transaction, so a constraint error is a storage failure.
func insertProjectHandle(ctx context.Context, q projectHandleQuerier, projectID, handle string) (bool, error) {
	available, err := publicationSlugAvailable(ctx, q, projectID, handle)
	if err != nil || !available {
		return false, err
	}
	result, err := q.ExecContext(ctx, `INSERT INTO project_handles(project_id,handle) SELECT ?,?
		WHERE NOT EXISTS(SELECT 1 FROM projects WHERE id=? AND id<>?)
		  AND NOT EXISTS(SELECT 1 FROM project_handles WHERE handle=?)`, projectID, handle, handle, projectID, handle)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func publicationSlugAvailable(ctx context.Context, q projectHandleQuerier, projectID, handle string) (bool, error) {
	installed, err := projectPublicationTableInstalled(ctx, q)
	if err != nil {
		return false, err
	}
	if !installed {
		return true, nil
	}
	var available bool
	err = q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM project_publications WHERE slug=? AND project_id<>?)`,
		handle, projectID).Scan(&available)
	return available, err
}

// ResolveProjectID resolves an opaque ID first, then a handle, then an enabled
// publication slug. It performs no authorization and must only be called after
// credential authentication.
func (s *Store) ResolveProjectID(ctx context.Context, reference string) (string, error) {
	return s.resolveProjectID(ctx, reference, true)
}

// resolveRequestProjectID keeps durable request identity independent of mutable
// publication aliases. Navigation may opt in through its read-only path.
func (s *Store) resolveRequestProjectID(r *http.Request, reference string) (string, error) {
	return s.resolveProjectID(r.Context(), reference, r.Method == http.MethodGet || r.Method == http.MethodHead)
}

func (s *Store) resolveProjectID(ctx context.Context, reference string, allowPublicationAlias bool) (string, error) {
	if reference == "" {
		return "", nil
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM projects WHERE id=?`, reference).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", storageError(err)
	}
	err = s.db.QueryRowContext(ctx, `SELECT project_id FROM project_handles WHERE handle=?`, reference).Scan(&id)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return "", storageError(err)
		}
	} else {
		return id, nil
	}
	if !allowPublicationAlias {
		return reference, nil
	}
	installed, err := projectPublicationTableInstalled(ctx, s.db)
	if err != nil {
		return "", storageError(err)
	}
	if !installed {
		return reference, nil
	}
	err = s.db.QueryRowContext(ctx, `SELECT project_id FROM project_publications WHERE slug=? AND enabled=1`, reference).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return reference, nil
	}
	if err != nil {
		return "", storageError(err)
	}
	return id, nil
}

// ProjectHandle reads the canonical handle for an already-authorized project.
func (s *Store) ProjectHandle(ctx context.Context, projectID string) (string, error) {
	var handle string
	if err := s.db.QueryRowContext(ctx, `SELECT handle FROM project_handles WHERE project_id=?`, projectID).Scan(&handle); err != nil {
		return "", storageError(err)
	}
	return handle, nil
}
