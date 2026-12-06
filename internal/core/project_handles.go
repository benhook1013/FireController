package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
		// The earlier storage schema permits opaque text identities. Invalid
		// SQLite storage classes cannot survive string scanning and rebinding.
		valid, err := StoredProjectIDsValid(ctx, conn)
		if err != nil {
			return storageError(err)
		}
		if !valid {
			return Fail("schema_invalid", "The retained project identities are invalid.", 500)
		}
		return nil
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
	var publications bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:public_site')`).Scan(&publications); err != nil {
		return storageError(err)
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

const invalidStoredProjectID = `typeof(id)<>'text' OR length(CAST(id AS BLOB))=0`

// StoredProjectIDsValid checks the storage class and nonemptiness needed
// for rebinding retained opaque identities, including before handle backfill.
func StoredProjectIDsValid(ctx context.Context, q projectHandleReader) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM projects WHERE `+invalidStoredProjectID+`)`).Scan(&valid)
	return valid, err
}

// ProjectHandleTableValid is the shared startup and backup physical layout test.
func ProjectHandleTableValid(ctx context.Context, q projectHandleReader) (bool, error) {
	return exactTableWithoutExplicitIndexes(ctx, q, "project_handles", projectHandleSchema[0][0])
}

// ProjectHandleBindingsValid checks the one-to-one bindings of the canonical
// layout using exact stored identities, not the browser transport grammar.
func ProjectHandleBindingsValid(ctx context.Context, q projectHandleReader) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(
		SELECT 1 FROM projects p WHERE `+invalidStoredProjectID+`
		OR NOT EXISTS(SELECT 1 FROM project_handles h WHERE h.project_id=p.id)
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
	return available, err
}

const projectHandleBackfillBatchSize = 128

func backfillProjectHandles(ctx context.Context, conn *sql.Conn) error {
	type project struct{ id, name string }
	var lastID string
	var hasLastID bool
	for {
		query := `SELECT id,name FROM projects WHERE NOT EXISTS
			(SELECT 1 FROM project_handles WHERE project_id=projects.id)`
		var args []any
		if hasLastID {
			query += ` AND id > ?`
			args = append(args, lastID)
		}
		query += ` ORDER BY id LIMIT ?`
		args = append(args, projectHandleBackfillBatchSize)
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		projects := make([]project, 0, projectHandleBackfillBatchSize)
		for rows.Next() {
			var value project
			if err = rows.Scan(&value.id, &value.name); err != nil {
				rows.Close()
				return err
			}
			projects = append(projects, value)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, value := range projects {
			if _, err = assignProjectHandle(ctx, conn, value.id, value.name, ""); err != nil {
				return err
			}
		}
		if len(projects) < projectHandleBackfillBatchSize {
			return nil
		}
		lastID = projects[len(projects)-1].id
		hasLastID = true
	}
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

func derivedProjectHandle(name, projectID string) string {
	var b strings.Builder
	separator := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if separator && b.Len() > 0 && b.Len() < maxProjectHandleBytes {
				b.WriteByte('-')
			}
			separator = false
			if b.Len() < maxProjectHandleBytes {
				b.WriteByte(byte(r))
			}
		} else if b.Len() > 0 {
			separator = true
		}
	}
	base := strings.Trim(b.String(), "-")
	if base == "" {
		base = "project-" + stableHandleSuffix(projectID, 0)
	}
	return strings.TrimRight(base, "-")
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
		if assigned, err := insertProjectHandle(ctx, q, projectID, explicit); err != nil || !assigned {
			if err == nil || handleConstraint(err) {
				return "", Fail("project_handle_conflict", "This project handle is already in use.", 409)
			}
			return "", err
		}
		return explicit, nil
	}
	base := derivedProjectHandle(name, projectID)
	for attempt := -1; attempt < 1024; attempt++ {
		handle := base
		if attempt >= 0 {
			handle = suffixedProjectHandle(base, projectID, attempt)
		}
		if assigned, err := insertProjectHandle(ctx, q, projectID, handle); err == nil && assigned {
			return handle, nil
		} else if err != nil && !handleConstraint(err) {
			return "", err
		}
	}
	return "", Fail("project_handle_conflict", "A unique project handle could not be allocated.", 409)
}

func insertProjectHandle(ctx context.Context, q projectHandleQuerier, projectID, handle string) (bool, error) {
	available, err := publicationSlugAvailable(ctx, q, projectID, handle)
	if err != nil || !available {
		return false, err
	}
	result, err := q.ExecContext(ctx, `INSERT INTO project_handles(project_id,handle) SELECT ?,? WHERE NOT EXISTS(SELECT 1 FROM projects WHERE id=? AND id<>?)`, projectID, handle, handle, projectID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func publicationSlugAvailable(ctx context.Context, q projectHandleQuerier, projectID, handle string) (bool, error) {
	var installed int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_publications')`).Scan(&installed); err != nil {
		return false, err
	}
	if installed == 0 {
		return true, nil
	}
	var owner string
	err := q.QueryRowContext(ctx, `SELECT project_id FROM project_publications WHERE slug=? AND project_id<>? LIMIT 1`, handle, projectID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return false, err
}

func handleConstraint(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&255 == 19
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
	var installed int
	if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_publications')`).Scan(&installed); err != nil {
		return "", storageError(err)
	}
	if installed == 0 {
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
