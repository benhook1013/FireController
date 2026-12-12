package reviewqueueprojection

import (
	"fmt"
	"slices"
	"testing"
)

type countTree struct {
	nodes map[NodeID]Node
	puts  int
}

func (s *countTree) Get(id NodeID) (Node, error) {
	n, ok := s.nodes[id]
	if !ok {
		return Node{}, fmt.Errorf("missing node")
	}
	return n, nil
}
func (s *countTree) Put(id NodeID, n Node) error {
	s.puts++
	if prior, ok := s.nodes[id]; ok && prior.ID() != id {
		return fmt.Errorf("bad existing node")
	}
	n.Pairs = slices.Clone(n.Pairs)
	s.nodes[id] = n
	return nil
}

func TestTreeSharesPositionsAndPinsSparsePages(t *testing.T) {
	store := &countTree{nodes: map[NodeID]Node{}}
	pairs := make([]Pair, 10000)
	for i := range pairs {
		pairs[i] = Pair{Position: i * 2, Number: int64(i + 1)}
	}
	old, err := BuildTree(t.Context(), store, NodeID{}, pairs)
	if err != nil {
		t.Fatal(err)
	}
	n, puts := len(store.nodes), store.puts
	next := slices.Insert(slices.Clone(pairs), 5000, Pair{Position: 9999, Number: 10001})
	current, err := BuildTree(t.Context(), store, old, next)
	if err != nil {
		t.Fatal(err)
	}
	if added := len(store.nodes) - n; added < 1 || added > treeBits-leafBits+1 {
		t.Fatalf("one changed position stored %d new nodes", added)
	}
	if calls := store.puts - puts; calls < 1 || calls > treeBits-leafBits+1 {
		t.Fatalf("one changed position attempted %d node writes", calls)
	}

	for _, tc := range []struct {
		root NodeID
		want []Pair
	}{
		{old, pairs[4999:5002]}, {current, next[4999:5002]},
	} {
		got, err := ReadTree(store, tc.root, 9997, 3)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("readTree=%v,%v; want %v", got, err, tc.want)
		}
	}
	again, err := BuildTree(t.Context(), store, current, pairs)
	if err != nil || again != old {
		t.Fatalf("reverted selection=%x,%v; want %x", again, err, old)
	}
}

func TestTreeRejectsTamperedNode(t *testing.T) {
	store := &countTree{nodes: map[NodeID]Node{}}
	root, err := BuildTree(t.Context(), store, NodeID{}, []Pair{{Position: 4, Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	n := store.nodes[root]
	n.Count++
	store.nodes[root] = n
	if _, err := ReadTree(store, root, -1, 1); err == nil {
		t.Fatal("read accepted a modified root")
	}
}
