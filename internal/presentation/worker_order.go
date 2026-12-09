package presentation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/presentationmodel"
)

// WorkerOrderJSON reads the optional presentation module inside the caller's
// snapshot. Core-only installations retain the same alphabetical default.
func WorkerOrderJSON(ctx context.Context, tx *sql.Tx, project string) (string, error) {
	order, _, err := WorkerOrderSnapshot(ctx, tx, project)
	return order, err
}

// WorkerOrderSnapshot also returns the presentation revision from the same
// read transaction, so cursorless browser pages can bind their cache input.
func WorkerOrderSnapshot(ctx context.Context, tx *sql.Tx, project string) (string, int64, error) {
	var installed int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_presentations')`).Scan(&installed); err != nil {
		return "", 0, err
	}
	if installed == 0 {
		return "[]", 0, nil
	}
	state, err := readCurrent(ctx, tx, project)
	if err != nil {
		return "", 0, err
	}
	ids := state.WorkerOrder
	if ids == nil {
		ids = []string{}
	}
	raw, err := json.Marshal(ids)
	return string(raw), state.Revision, err
}

func validateWorkerOrder(ctx context.Context, tx *sql.Tx, project string, ids []string) error {
	exists, err := workerOrderMembersExist(ctx, tx, project, ids)
	if err != nil {
		return err
	}
	if !exists {
		return core.Fail("validation_failed", "Worker order must contain distinct workers from this project.", 400)
	}
	return nil
}

func workerOrderMembersExist(ctx context.Context, tx *sql.Tx, project string, ids []string) (bool, error) {
	if len(ids) == 0 {
		return true, nil
	}
	args := []any{project}
	for _, id := range ids {
		args = append(args, id)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM workers WHERE project_id=? AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, args...).Scan(&count); err != nil {
		return false, err
	}
	return count == len(ids), nil
}

// WorkerDisplayNameIndexSQL retains SQLite's existing lower(name) ordering.
const WorkerDisplayNameIndexSQL = core.PresentationWorkerDisplayNameIndexSQL

// UnconfiguredWorkerRank is above every allowed zero-based presentation rank.
const UnconfiguredWorkerRank = presentationmodel.MaxWorkerOrderEntries

// ConfiguredWorkerPageSQL seeks only the bounded override list, not every
// project worker. CROSS JOIN keeps the JSON order list the outer loop.
const ConfiguredWorkerPageSQL = `SELECT w.id,w.project_id,w.name,
 EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)
 FROM json_each(?) p CROSS JOIN workers w ON w.project_id=? AND w.id=p.value
 WHERE CAST(p.key AS INTEGER)>? AND (? OR NOT EXISTS(
  SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id))
 ORDER BY CAST(p.key AS INTEGER) LIMIT ?`

// WorkerOrderCTE and WorkerOrderTail retain the delivery projection contract.
// The ordinary worker listing uses the bounded page selectors above.
var WorkerOrderCTE = `WITH ordered_workers AS (
 SELECT w.id,w.project_id,w.name,COALESCE(CAST(p.key AS INTEGER),` + strconv.Itoa(UnconfiguredWorkerRank) + `) AS worker_rank
 FROM workers w LEFT JOIN json_each(?) p ON p.value=w.id WHERE w.project_id=?
) `

const WorkerOrderTail = ` WHERE (?='' OR (w.worker_rank,lower(w.name),w.id) >
 (SELECT worker_rank,lower(name),id FROM ordered_workers WHERE id=?))
 ORDER BY w.worker_rank,lower(w.name),w.id LIMIT ?`

// WorkerOrderCursorKind binds a display walk to the exact configured sequence.
// A changed sequence requires a fresh walk; legacy ID ordering is separate.
func WorkerOrderCursorKind(collection, order string) string {
	sum := sha256.Sum256([]byte(order))
	return workerOrderCursorPrefix(collection) + hex.EncodeToString(sum[:])
}

// IsWorkerOrderCursorKind validates the filter shape without reading presentation state.
func IsWorkerOrderCursorKind(collection, filter string) bool {
	digest, found := strings.CutPrefix(filter, workerOrderCursorPrefix(collection))
	if !found || len(digest) != 2*sha256.Size || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func workerOrderCursorPrefix(collection string) string { return collection + ":display:v2:" }

// WorkerDisplaySeek selects a disjoint alphabetical range. A nonempty After
// seeks only the remaining IDs at Name; an empty After seeks later names.
type WorkerDisplaySeek struct {
	Name  string
	After string
}

// AlphabeticalWorkerPageSQL fills the remaining page using the display-name
// range; configured workers have already been considered in the prefix.
func AlphabeticalWorkerPageSQL(project string, includeRetired bool, seek *WorkerDisplaySeek, limit int, configured string) (string, []any) {
	statement := `SELECT w.id,w.project_id,w.name,EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id) FROM workers w INDEXED BY workers_project_display_name WHERE w.project_id=? AND (? OR NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id))`
	return alphabeticalWorkerTail(statement, []any{project, includeRetired}, seek, limit, configured)
}

// ActiveAlphabeticalWorkerPageSQL walks the ordered projection without scanning
// a retired prefix. Its cursor can still advance from a retired worker's position.
func ActiveAlphabeticalWorkerPageSQL(project string, seek *WorkerDisplaySeek, limit int, configured string) (string, []any) {
	const statement = `SELECT w.id,w.project_id,w.name,0 FROM active_worker_display w INDEXED BY active_worker_display_order WHERE w.project_id=?`
	return alphabeticalWorkerTail(statement, []any{project}, seek, limit, configured)
}

func alphabeticalWorkerTail(statement string, args []any, seek *WorkerDisplaySeek, limit int, configured string) (string, []any) {
	// Match the legacy ID listing: a retained empty ID is unusable as
	// a display cursor anchor because "" means there is no anchor.
	statement += ` AND w.id<>''`

	if configured != "[]" {
		statement += ` AND NOT EXISTS(SELECT 1 FROM json_each(?) p WHERE p.value=w.id)`
		args = append(args, configured)
	}
	if seek != nil && seek.After != "" {
		// The equality range already fixes the name. Ordering only by ID
		// lets SQLite use the index suffix without a temporary sort.
		statement += ` AND lower(w.name)=? AND w.id>? ORDER BY w.id LIMIT ?`
		return statement, append(args, seek.Name, seek.After, limit)
	} else if seek != nil {
		statement += ` AND lower(w.name)>?`
		args = append(args, seek.Name)
	}
	return statement + ` ORDER BY lower(w.name),w.id LIMIT ?`, append(args, limit)
}
