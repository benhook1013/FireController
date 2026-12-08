package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The project set is stable during exclusive backfill and read-only
// validation. Keep oversized keys in SQLite, including when resuming a page.
type retainedProjectPosition struct {
	last    string
	started bool
	rowID   sql.NullInt64
}

type retainedProjectLocator struct {
	id    *string
	rowID int64
}

// Point reads use the original bounded ID or the proven hidden rowid;
// the latter never compares or transfers an oversized project ID.
func (p retainedProjectLocator) where(alias string) (string, any) {
	if p.id != nil {
		return alias + "id=?1", *p.id
	}
	return alias + "_rowid_=?1", p.rowID
}

// FireController's retained projects table is an ordinary main-database
// rowid table. Refuse layouts that cannot use the canonical bookmark.
func retainedProjectRowIDAvailable(ctx context.Context, q projectHandleReader) (bool, error) {
	var available bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='projects' COLLATE NOCASE AND type='table' AND wr=0
	) AND NOT EXISTS(
		SELECT 1 FROM pragma_table_list WHERE schema='temp' AND name='projects' COLLATE NOCASE
	) AND NOT EXISTS(
		SELECT 1 FROM pragma_table_xinfo('projects','main') WHERE name='_rowid_' COLLATE NOCASE
	)`).Scan(&available)
	return available, err
}

func (p retainedProjectPosition) seek() (string, []any) {
	const tail = " ORDER BY p.id LIMIT ?"
	switch {
	case p.rowID.Valid:
		return " FROM projects p WHERE p.id>(SELECT id FROM projects WHERE _rowid_=?)" + tail, []any{p.rowID.Int64}
	case p.started:
		return " FROM projects p WHERE p.id>?" + tail, []any{p.last}
	default:
		return " FROM projects p" + tail, nil
	}
}

func (p *retainedProjectPosition) advance(id string, rowID sql.NullInt64) {
	p.last, p.started, p.rowID = id, true, rowID
}

type retainedProjectChunkReader interface {
	projectHandleReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type retainedProjectBackfill interface {
	retainedProjectChunkReader
	projectHandleQuerier
}

func validateRetainedUTF16ProjectIDs(ctx context.Context, q retainedProjectChunkReader, order binary.ByteOrder) (bool, error) {
	var position retainedProjectPosition
	for {
		tail, args := position.seek()
		rows, err := q.QueryContext(ctx, `SELECT CASE WHEN octet_length(p.id)<=? THEN p.id END,
			CASE WHEN octet_length(p.id)<=? THEN CAST(p.id AS BLOB) END,p._rowid_`+tail,
			append(append([]any{projectHandleChunkBytes, projectHandleChunkBytes}, args...), projectHandleBackfillBatchSize)...)
		if err != nil {
			return false, err
		}
		count, wide := 0, false
		var rowID int64
		for rows.Next() {
			var id sql.NullString
			var raw []byte
			if err := rows.Scan(&id, &raw, &rowID); err != nil {
				rows.Close()
				return false, err
			}
			if !id.Valid {
				wide = true
				break
			}
			if !validUTF16ProjectID(raw, order) {
				rows.Close()
				return false, nil
			}
			position.advance(id.String, sql.NullInt64{})
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
		if wide {
			valid, err := walkWideProjectID(ctx, q, retainedProjectLocator{rowID: rowID}, order, nil)
			if err != nil || !valid {
				return valid, err
			}
			position.advance("", sql.NullInt64{Int64: rowID, Valid: true})
		} else if count < projectHandleBackfillBatchSize {
			return true, nil
		}
	}
}

func retainedProjectByteOrder(encoding string) binary.ByteOrder {
	switch encoding {
	case "UTF-16le":
		return binary.LittleEndian
	case "UTF-16be":
		return binary.BigEndian
	default:
		return nil
	}
}

// projectColumnChunks uses once-evaluated scalar subqueries for both the
// retained cell and its byte length; no per-chunk id/name lookup or Go-side
// binding of an oversized identity. The only column expressions are owned
// constants from callers below.
func projectColumnChunks(ctx context.Context, q retainedProjectChunkReader, column string, locator retainedProjectLocator) (*sql.Rows, error) {
	predicate, argument := locator.where("")
	source := ` FROM projects WHERE ` + predicate
	return q.QueryContext(ctx, `WITH RECURSIVE offsets(byte_offset) AS (
		SELECT 1 WHERE EXISTS(SELECT 1`+source+`)
		UNION ALL SELECT byte_offset+?2 FROM offsets WHERE byte_offset+?2 <=
		(SELECT octet_length(`+column+`)`+source+`)
	) SELECT substr((SELECT CAST(`+column+` AS BLOB)`+source+`),byte_offset,?2) FROM offsets`, argument, projectHandleChunkBytes)
}

// walkWideProjectID validates UTF-16 pairing across chunk boundaries and
// optionally emits the same UTF-8 bytes the SQLite driver ordinarily scans.
// UTF-8 database text is kept byte-for-byte, including opaque retained bytes.
func walkWideProjectID(ctx context.Context, q retainedProjectChunkReader, locator retainedProjectLocator, order binary.ByteOrder, out io.Writer) (bool, error) {
	rows, err := projectColumnChunks(ctx, q, "id", locator)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var pending rune
	var seen bool
	var buffer [projectHandleChunkBytes * 2]byte
	for rows.Next() {
		var chunk sql.RawBytes
		if err := rows.Scan(&chunk); err != nil {
			return false, err
		}
		seen = seen || len(chunk) != 0
		if order != nil {
			if len(chunk)%2 != 0 {
				return false, nil
			}
			data := buffer[:0]
			for i := 0; i < len(chunk); i += 2 {
				unit := rune(order.Uint16(chunk[i:]))
				low := unit >= 0xdc00 && unit <= 0xdfff
				if (pending != 0) != low {
					return false, nil
				}
				if pending != 0 {
					unit, pending = utf16.DecodeRune(pending, unit), 0
				} else if unit >= 0xd800 && unit <= 0xdbff {
					pending = unit
					continue
				}
				if out != nil {
					data = utf8.AppendRune(data, unit)
				}
			}
			chunk = data
		}
		if out != nil {
			if _, err := out.Write(chunk); err != nil {
				return false, err
			}
		}
	}
	err = rows.Err()
	return err == nil && seen && pending == 0, err
}

func wideProjectHandleDerivation(ctx context.Context, q retainedProjectChunkReader, locator retainedProjectLocator, kind, encoding string) (projectHandleDerivation, error) {
	if kind != "text" && kind != "blob" {
		var name string
		predicate, argument := locator.where("")
		if err := q.QueryRowContext(ctx, `SELECT name FROM projects WHERE `+predicate, argument).Scan(&name); err != nil {
			return projectHandleDerivation{}, err
		}
		var handle projectHandleDerivation
		for _, r := range name {
			if handle.add(r) {
				break
			}
		}
		return handle, nil
	}
	var order binary.ByteOrder
	if kind == "text" {
		order = retainedProjectByteOrder(encoding)
	}
	rows, err := projectColumnChunks(ctx, q, "name", locator)
	if err != nil {
		return projectHandleDerivation{}, err
	}
	defer rows.Close()
	return readProjectHandleDerivation(order, func(offset int64, _ int) ([]byte, error) {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return nil, err
			}
			if offset == 1 {
				return nil, sql.ErrNoRows
			}
			return nil, nil
		}
		var chunk []byte
		err := rows.Scan(&chunk)
		return chunk, err
	})
}

func wideStableHandleSuffix(ctx context.Context, q retainedProjectChunkReader, locator retainedProjectLocator, order binary.ByteOrder) func(int) (string, error) {
	var state []byte
	return func(attempt int) (string, error) {
		h := sha256.New()
		if state == nil {
			io.WriteString(h, "firecontroller/project-handle/v1\x00")
			valid, err := walkWideProjectID(ctx, q, locator, order, h)
			if err != nil {
				return "", err
			}
			if !valid {
				return "", Fail("schema_invalid", "The retained project identity is invalid.", 500)
			}
			state, err = h.(encoding.BinaryMarshaler).MarshalBinary()
			if err != nil {
				return "", err
			}
		} else if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
			return "", err
		}
		io.WriteString(h, "\x00"+strconv.Itoa(attempt))
		return fmt.Sprintf("%x", h.Sum(nil)[:4]), nil
	}
}

func backfillWideProjectHandle(ctx context.Context, conn retainedProjectBackfill, locator retainedProjectLocator, dbEncoding string) error {
	var nameKind string
	var bound bool
	predicate, argument := locator.where("p.")
	if err := conn.QueryRowContext(ctx, `SELECT typeof(name),EXISTS(SELECT 1 FROM project_handles h WHERE h.project_id=p.id)
 FROM projects p WHERE `+predicate, argument).Scan(&nameKind, &bound); err != nil || bound {
		return err
	}
	d, err := wideProjectHandleDerivation(ctx, conn, locator, nameKind, dbEncoding)
	if err != nil {
		return err
	}
	suffix := wideStableHandleSuffix(ctx, conn, locator, retainedProjectByteOrder(dbEncoding))
	base := strings.TrimRight(string(d.bytes[:d.n]), "-")
	if base == "" {
		hash, err := suffix(0)
		if err != nil {
			return err
		}
		base = "project-" + hash
	}
	publications, err := projectPublicationTableInstalled(ctx, conn)
	if err != nil {
		return err
	}
	sql := `INSERT INTO project_handles(project_id,handle) SELECT p.id,?2
 FROM projects p WHERE ` + predicate + `
 AND NOT EXISTS(SELECT 1 FROM projects other WHERE other.id=?2 AND other.id<>p.id)
 AND NOT EXISTS(SELECT 1 FROM project_handles h WHERE h.handle=?2)`
	if publications {
		sql += ` AND NOT EXISTS(SELECT 1 FROM project_publications u WHERE u.slug=?2 AND u.project_id<>p.id)`
	}
	insert := func(handle string) (bool, error) {
		res, err := conn.ExecContext(ctx, sql, argument, handle)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	appendSuffix := func(s string) string {
		prefix := base
		if len(prefix)+len(s) > maxProjectHandleBytes {
			prefix = strings.TrimRight(prefix[:maxProjectHandleBytes-len(s)], "-")
		}
		return prefix + s
	}
	if ok, err := insert(base); err != nil || ok {
		return err
	}
	for attempt := 0; attempt < 1024; attempt++ {
		digest, err := suffix(attempt)
		if err != nil {
			return err
		}
		if ok, err := insert(appendSuffix("-" + digest)); err != nil || ok {
			return err
		}
	}
	digest, err := suffix(0)
	if err != nil {
		return err
	}
	for ordinal := uint64(0); ; ordinal++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ok, err := insert(appendSuffix(fmt.Sprintf("-m%s-%016x", digest, ordinal))); err != nil || ok {
			return err
		}
		if ordinal == ^uint64(0) {
			return Fail("project_handle_conflict", "A unique project handle could not be allocated.", 409)
		}
	}
}
