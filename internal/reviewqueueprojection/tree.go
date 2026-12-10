package reviewqueueprojection

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sort"
)

// Pair is an eligible pull at its sparse, snapshot-relative position.
type Pair struct {
	Position int
	Number   int64
}

// NodeID identifies the immutable contents of a projection node. The zero ID
// represents an empty subtree and is never persisted.
type NodeID [sha256.Size]byte

const (
	leafBits  = 6
	treeBits  = 63
	leafWidth = 1 << leafBits
)

// Node stores either a fixed-size-position leaf or two immutable subtree
// references. Count is checked by readers following child links.
type Node struct {
	Level       uint8
	Prefix      uint64
	Count       uint64
	Left, Right NodeID
	Pairs       []Pair
}

func (n Node) ID() NodeID { return sha256.Sum256(n.encode()) }

func (n Node) encode() []byte {
	b := make([]byte, 81, 81+16*len(n.Pairs))
	b[0] = n.Level
	binary.BigEndian.PutUint64(b[1:], n.Prefix)
	binary.BigEndian.PutUint64(b[9:], n.Count)
	copy(b[17:], n.Left[:])
	copy(b[49:], n.Right[:])
	for _, p := range n.Pairs {
		b = binary.BigEndian.AppendUint64(b, uint64(p.Position))
		b = binary.BigEndian.AppendUint64(b, uint64(p.Number))
	}
	return b
}

func (n Node) valid(id NodeID, level uint8, prefix uint64) bool {
	if n.Level != level || n.Prefix != prefix || n.Count == 0 || n.ID() != id {
		return false
	}
	if level != leafBits {
		return len(n.Pairs) == 0 && (n.Left != (NodeID{}) || n.Right != (NodeID{}))
	}
	if n.Left != (NodeID{}) || n.Right != (NodeID{}) || n.Count != uint64(len(n.Pairs)) || n.Count > leafWidth {
		return false
	}
	last := -1
	for _, p := range n.Pairs {
		if p.Position <= last || uint64(p.Position)>>leafBits != prefix || p.Number < 1 || p.Number > 2147483647 {
			return false
		}
		last = p.Position
	}
	return true
}

// TreeStore is scoped to one project and one SQLite transaction. Put must
// insert at most one logical row (or verify an identical existing row).
type TreeStore interface {
	Get(NodeID) (Node, error)
	Put(NodeID, Node) error
}

// BuildTree persists only the changed branches of a positional radix tree.
// Position, not list offset, selects the leaf, so an eligibility insertion
// into an existing gap doesn't shift any unrelated subtree. A one-position
// change emits at most treeBits-leafBits+1 constant-size nodes.
func BuildTree(ctx context.Context, store TreeStore, previous NodeID, pairs []Pair) (NodeID, error) {
	last := -1
	if err := ctx.Err(); err != nil {
		return NodeID{}, err
	}
	for i, p := range pairs {
		if i%leafWidth == 0 && ctx.Err() != nil {
			return NodeID{}, ctx.Err()
		}
		if p.Position <= last || p.Number < 1 || p.Number > 2147483647 {
			return NodeID{}, historyInconsistent()
		}
		last = p.Position
	}
	var build func(uint8, uint64, []Pair) (NodeID, error)
	nodes := make(map[NodeID]Node)
	build = func(level uint8, prefix uint64, p []Pair) (NodeID, error) {
		if err := ctx.Err(); err != nil {
			return NodeID{}, err
		}
		if len(p) == 0 {
			return NodeID{}, nil
		}
		n := Node{Level: level, Prefix: prefix, Count: uint64(len(p))}
		if level == leafBits {
			n.Pairs = p
		} else {
			middle := (prefix*2 + 1) << (level - 1)
			k := sort.Search(len(p), func(i int) bool { return uint64(p[i].Position) >= middle })
			var err error
			n.Left, err = build(level-1, prefix*2, p[:k])
			if err != nil {
				return NodeID{}, err
			}
			n.Right, err = build(level-1, prefix*2+1, p[k:])
			if err != nil {
				return NodeID{}, err
			}
		}
		id := n.ID()
		nodes[id] = n
		return id, nil
	}
	var publish func(NodeID, NodeID) error
	publish = func(id, old NodeID) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if id == (NodeID{}) || id == old {
			return nil
		}
		n := nodes[id]
		var prior Node
		if old != (NodeID{}) {
			var err error
			prior, err = store.Get(old)
			if err != nil {
				return err
			}
			if !prior.valid(old, n.Level, n.Prefix) {
				return historyInconsistent()
			}
		}
		if err := publish(n.Left, prior.Left); err != nil {
			return err
		}
		if err := publish(n.Right, prior.Right); err != nil {
			return err
		}
		return store.Put(id, n)
	}
	root, err := build(treeBits, 0, pairs)
	if err != nil {
		return NodeID{}, err
	}
	if err := publish(root, previous); err != nil {
		return NodeID{}, err
	}
	return root, nil
}

// ReadTree walks only the paths intersecting the page and seeks by original
// position. It never enumerates the prefix discarded by a signed cursor.
func ReadTree(store TreeStore, root NodeID, after, limit int) ([]Pair, error) {
	if after < -1 || limit < 0 {
		return nil, historyInconsistent()
	}
	out := make([]Pair, 0, min(limit, leafWidth))
	var read func(NodeID, uint8, uint64) error
	read = func(id NodeID, level uint8, prefix uint64) error {
		if id == (NodeID{}) || len(out) == limit || (after >= 0 && uint64(after) >= ((prefix+1)<<level)-1) {
			return nil
		}
		n, err := store.Get(id)
		if err != nil {
			return err
		}
		if !n.valid(id, level, prefix) {
			return historyInconsistent()
		}
		if level != leafBits {
			if err := read(n.Left, level-1, prefix*2); err != nil {
				return err
			}
			return read(n.Right, level-1, prefix*2+1)
		}
		for _, p := range n.Pairs {
			if p.Position > after {
				out = append(out, p)
				if len(out) == limit {
					break
				}
			}
		}
		return nil
	}
	if err := read(root, treeBits, 0); err != nil {
		return nil, err
	}
	return out, nil
}

// PrefixCount supplies the consumed offset for old signed position-only
// cursors. A full subtree is counted by its authenticated cardinality.
func PrefixCount(store TreeStore, root NodeID, through int) (uint64, error) {
	if through < 0 {
		return 0, nil
	}
	var visit func(NodeID, uint8, uint64) (uint64, error)
	visit = func(id NodeID, level uint8, prefix uint64) (uint64, error) {
		if id == (NodeID{}) || uint64(through) < prefix<<level {
			return 0, nil
		}
		n, err := store.Get(id)
		if err != nil {
			return 0, err
		}
		if !n.valid(id, level, prefix) {
			return 0, historyInconsistent()
		}
		if uint64(through) >= ((prefix+1)<<level)-1 {
			return n.Count, nil
		}
		if level == leafBits {
			return uint64(sort.Search(len(n.Pairs), func(i int) bool { return n.Pairs[i].Position > through })), nil
		}
		a, err := visit(n.Left, level-1, prefix*2)
		if err != nil {
			return 0, err
		}
		b, err := visit(n.Right, level-1, prefix*2+1)
		return a + b, err
	}
	return visit(root, treeBits, 0)
}

// CheckChildren verifies every direct edge and the cardinality equation.
// Inventory enumerates all stored nodes independently, including GC roots.
func CheckChildren(store TreeStore, id NodeID) error {
	n, err := store.Get(id)
	if err != nil {
		return err
	}
	if !n.valid(id, n.Level, n.Prefix) || n.Level < leafBits || n.Level > treeBits {
		return historyInconsistent()
	}
	if n.Level == leafBits {
		return nil
	}
	var count uint64
	for i, edge := range []NodeID{n.Left, n.Right} {
		if edge == (NodeID{}) {
			continue
		}
		child, err := store.Get(edge)
		if err != nil {
			return err
		}
		if !child.valid(edge, n.Level-1, n.Prefix*2+uint64(i)) || child.Count > n.Count-count {
			return historyInconsistent()
		}
		count += child.Count
	}
	if count != n.Count {
		return historyInconsistent()
	}
	return nil
}

// CheckRoot matches the root's position range and cardinality independently
// of the page/lookahead path.
func CheckRoot(store TreeStore, id NodeID, count uint64) error {
	if id == (NodeID{}) {
		if count != 0 {
			return historyInconsistent()
		}
		return nil
	}
	n, err := store.Get(id)
	if err != nil {
		return err
	}
	if !n.valid(id, treeBits, 0) || n.Count != count {
		return historyInconsistent()
	}
	return nil
}
