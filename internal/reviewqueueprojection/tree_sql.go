package reviewqueueprojection

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
)

// TreeNodeTable defines one immutable record per content-addressed subtree.
// The explicit edges permit indexed orphan collection without parsing blobs.
const TreeNodeTable = `CREATE TABLE review_active_queue_nodes (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id BLOB NOT NULL CHECK(typeof(id)='blob' AND length(id)=32),
 left_id BLOB,
 right_id BLOB,
 contents BLOB NOT NULL CHECK(typeof(contents)='blob' AND length(contents) BETWEEN 81 AND 1105),
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,left_id) REFERENCES review_active_queue_nodes(project_id,id),
 FOREIGN KEY(project_id,right_id) REFERENCES review_active_queue_nodes(project_id,id),
 CHECK(left_id IS NULL OR (typeof(left_id)='blob' AND length(left_id)=32)),
 CHECK(right_id IS NULL OR (typeof(right_id)='blob' AND length(right_id)=32))
) WITHOUT ROWID`

const TreeLeftIndex = `CREATE INDEX review_active_queue_nodes_left ON review_active_queue_nodes(project_id,left_id) WHERE left_id IS NOT NULL`
const TreeRightIndex = `CREATE INDEX review_active_queue_nodes_right ON review_active_queue_nodes(project_id,right_id) WHERE right_id IS NOT NULL`

type TreeQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type TreeWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// SQLTree scopes every lookup, node edge and insert to a single project.
type SQLTree struct {
	Context context.Context
	Project string
	Query   TreeQuery
	Writer  TreeWriter
}

func (s SQLTree) Get(id NodeID) (Node, error) {
	var b, left, right []byte
	err := s.Query.QueryRowContext(s.Context, `SELECT contents,left_id,right_id
 FROM review_active_queue_nodes WHERE project_id=? AND id=?`, s.Project, id[:]).Scan(&b, &left, &right)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, historyInconsistent()
	}
	if err != nil {
		return Node{}, err
	}
	if len(b) < 81 || len(b) > 81+leafWidth*16 || (len(b)-81)%16 != 0 {
		return Node{}, historyInconsistent()
	}
	n := Node{Level: b[0], Prefix: binary.BigEndian.Uint64(b[1:]), Count: binary.BigEndian.Uint64(b[9:])}
	copy(n.Left[:], b[17:49])
	copy(n.Right[:], b[49:81])
	if !sameTreeEdge(n.Left, left) || !sameTreeEdge(n.Right, right) {
		return Node{}, historyInconsistent()
	}
	for i := 81; i < len(b); i += 16 {
		pos := binary.BigEndian.Uint64(b[i:])
		if uint64(int(pos)) != pos || int(pos) < 0 {
			return Node{}, historyInconsistent()
		}
		n.Pairs = append(n.Pairs, Pair{int(pos), int64(binary.BigEndian.Uint64(b[i+8:]))})
	}
	if n.Level < leafBits || n.Level > treeBits || n.Prefix >= 1<<(treeBits-n.Level) || !n.valid(id, n.Level, n.Prefix) {
		return Node{}, historyInconsistent()
	}
	return n, nil
}

func sameTreeEdge(id NodeID, b []byte) bool {
	if len(b) == 0 {
		return id == (NodeID{})
	}
	return len(b) == len(id) && NodeID(b) == id && id != (NodeID{})
}

func nullableTreeEdge(id NodeID) []byte {
	if id == (NodeID{}) {
		return nil
	}
	return id[:]
}

func (s SQLTree) Put(id NodeID, n Node) error {
	// The requested contents must match their key before either the insert or
	// the existing-row path. Get only proves the integrity of the stored row.
	if n.Level < leafBits || n.Level > treeBits || n.Prefix >= 1<<(treeBits-n.Level) || !n.valid(id, n.Level, n.Prefix) {
		return historyInconsistent()
	}
	r, err := s.Writer.ExecContext(s.Context, `INSERT INTO review_active_queue_nodes(project_id,id,left_id,right_id,contents)
 VALUES(?,?,?,?,?) ON CONFLICT(project_id,id) DO NOTHING`, s.Project, id[:], nullableTreeEdge(n.Left), nullableTreeEdge(n.Right), n.encode())
	if err != nil {
		return err
	}
	inserted, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		_, err = s.Get(id)
		return err
	}
	if inserted != 1 {
		return historyInconsistent()
	}
	return nil
}

const TreeRootsTable = `CREATE TABLE review_active_queue_roots (
 project_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 root_id BLOB,
 PRIMARY KEY(project_id,version_id),
 FOREIGN KEY(project_id,version_id) REFERENCES review_active_queue_versions(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,root_id) REFERENCES review_active_queue_nodes(project_id,id),
 CHECK(root_id IS NULL OR (typeof(root_id)='blob' AND length(root_id)=32))
) WITHOUT ROWID`

const TreeRootIndex = `CREATE INDEX review_active_queue_roots_node ON review_active_queue_roots(project_id,root_id) WHERE root_id IS NOT NULL`

const TreeGCTable = `CREATE TABLE review_active_queue_node_gc (
 project_id TEXT NOT NULL,
 node_id BLOB NOT NULL,
 PRIMARY KEY(project_id,node_id),
 FOREIGN KEY(project_id,node_id) REFERENCES review_active_queue_nodes(project_id,id)
) WITHOUT ROWID`

// RootID decodes SQLite's nullable root pointer without accepting an encoded
// zero sentinel as a real reachable identifier.
func RootID(b []byte) (NodeID, error) {
	if b == nil {
		return NodeID{}, nil
	}
	if len(b) != len(NodeID{}) || NodeID(b) == (NodeID{}) {
		return NodeID{}, historyInconsistent()
	}
	return NodeID(b), nil
}

func (s SQLTree) PutRoot(version string, id NodeID) error {
	_, err := s.Writer.ExecContext(s.Context, `INSERT INTO review_active_queue_roots(project_id,version_id,root_id)
 VALUES(?,?,?)`, s.Project, version, nullableTreeEdge(id))
	return err
}

func (s SQLTree) Root(version string) (NodeID, error) {
	var b []byte
	err := s.Query.QueryRowContext(s.Context, `SELECT root_id FROM review_active_queue_roots WHERE project_id=? AND version_id=?`, s.Project, version).Scan(&b)
	if err != nil {
		return NodeID{}, err
	}
	return RootID(b)
}

// collectPendingTreeVersion removes exactly one unlinked projection version
// and queues its former root for collection. Never follow cascade as a
// retention work unit; detach the root explicitly so every row is counted.
func collectPendingTreeVersion(ctx context.Context, tx *sql.Tx, project, version string) (int, error) {
	var id []byte
	err := tx.QueryRowContext(ctx, `DELETE FROM review_active_queue_roots WHERE project_id=? AND version_id=? RETURNING root_id`, project, version).Scan(&id)
	if err != nil {
		return 0, err
	}
	n := 1
	if id != nil {
		marked, err := markTreeGarbage(ctx, tx, project, id)
		if err != nil {
			return 0, err
		}
		n += marked
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM review_active_queue_versions WHERE project_id=?1 AND id=?2 AND gc_pending=1
 AND NOT EXISTS(SELECT 1 FROM review_active_queue_positions WHERE project_id=?1 AND version_id=?2)`, project, version)
	if err != nil {
		return 0, err
	}
	if changed, err := res.RowsAffected(); err != nil || changed != 1 {
		return 0, historyInconsistent()
	}
	return n + 1, nil
}

func markTreeGarbage(ctx context.Context, tx *sql.Tx, project string, id []byte) (int, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_node_gc(project_id,node_id) VALUES(?,?)
 ON CONFLICT(project_id,node_id) DO NOTHING`, project, id)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// collectOneTreeNode spends at most four writes: the explicit candidate
// deletion, at most one node deletion, and at most two child candidates.
// Checking inbound edges uses per-project partial indexes.
func collectOneTreeNode(ctx context.Context, tx *sql.Tx, project string) (int, error) {
	var id []byte
	err := tx.QueryRowContext(ctx, `DELETE FROM review_active_queue_node_gc
 WHERE project_id=?1 AND node_id=(SELECT node_id FROM review_active_queue_node_gc WHERE project_id=?1 ORDER BY node_id LIMIT 1)
 RETURNING node_id`, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var left, right []byte
	err = tx.QueryRowContext(ctx, `DELETE FROM review_active_queue_nodes
 WHERE project_id=?1 AND id=?2
 AND NOT EXISTS(SELECT 1 FROM review_active_queue_roots WHERE project_id=?1 AND root_id=?2)
 AND NOT EXISTS(SELECT 1 FROM review_active_queue_nodes WHERE project_id=?1 AND left_id=?2)
 AND NOT EXISTS(SELECT 1 FROM review_active_queue_nodes WHERE project_id=?1 AND right_id=?2)
 RETURNING left_id,right_id`, project, id).Scan(&left, &right)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	n := 2
	for _, edge := range [][]byte{left, right} {
		if edge != nil {
			marked, err := markTreeGarbage(ctx, tx, project, edge)
			if err != nil {
				return 0, err
			}
			n += marked
		}
	}
	return n, nil
}
