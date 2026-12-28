package structures

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// bt2NodeShape is the structure of one node at a point in time: its identity,
// record pointers and child pointers.
type bt2NodeShape struct {
	node     *bt2Node
	records  []*IndexRecord
	children []*bt2Node
}

// bt2TreeShape is a pointer-for-pointer snapshot of the in-memory tree: the
// root pointer, the header value and every node reachable from the root.
type bt2TreeShape struct {
	root   *bt2Node
	header BTreeV2Header
	nodes  []bt2NodeShape // preorder
}

// takeBT2TreeShape records the current tree structure.
func takeBT2TreeShape(bt *WritableBTreeV2) bt2TreeShape {
	s := bt2TreeShape{root: bt.root, header: *bt.header}
	var walk func(n *bt2Node)
	walk = func(n *bt2Node) {
		s.nodes = append(s.nodes, bt2NodeShape{
			node:     n,
			records:  slices.Clone(n.records),
			children: slices.Clone(n.children),
		})
		for _, child := range n.children {
			walk(child)
		}
	}
	if bt.root != nil {
		walk(bt.root)
	}
	return s
}

// requireBT2TreeShapeUnchanged requires that bt has exactly the root pointer,
// header and node/record/child structure captured in want.
func requireBT2TreeShapeUnchanged(t *testing.T, bt *WritableBTreeV2, want bt2TreeShape) {
	t.Helper()
	require.Same(t, want.root, bt.root, "root node pointer")
	require.Equal(t, want.header, *bt.header, "B-tree header")
	got := takeBT2TreeShape(bt)
	require.Len(t, got.nodes, len(want.nodes), "reachable node count")
	for i := range want.nodes {
		w, g := want.nodes[i], got.nodes[i]
		require.Samef(t, w.node, g.node, "node %d pointer", i)
		require.Lenf(t, g.records, len(w.records), "node %d record count", i)
		for j := range w.records {
			require.Samef(t, w.records[j], g.records[j], "node %d record %d pointer", i, j)
		}
		require.Lenf(t, g.children, len(w.children), "node %d child count", i)
		for j := range w.children {
			require.Samef(t, w.children[j], g.children[j], "node %d child %d pointer", i, j)
		}
	}
}

// collisionRecords returns the record helper and hash used by the
// failure-atomicity tests: the target is name "d" with hash h, and records
// are placed relative to h so only the intended unresolved equal-hash record
// makes a comparison fail.
func collisionRecords(t *testing.T) (h uint32, rec func(hash uint32, name string) *IndexRecord) {
	t.Helper()
	h = jenkinsHash("d")
	require.GreaterOrEqual(t, h, uint32(64), "jenkins hash of d leaves room below")
	require.LessOrEqual(t, h, ^uint32(0)-64, "jenkins hash of d leaves room above")
	rec = func(hash uint32, name string) *IndexRecord {
		r := &IndexRecord{NameHash: hash, HeapID: [8]byte{1}}
		r.name = name
		return r
	}
	return h, rec
}

// TestBTreeV2_InsertNameErrorNoSiblingPromotionMutation covers a depth-1
// root whose middle leaf is full and whose siblings take part in
// redistribute3: the redistribution promotes the left sibling's fifth
// record, which has the target's hash and no known name. Relocating the
// child then fails in ensureRecordName. The failed insert must leave the
// root, children, record slices and header exactly as they were.
func TestBTreeV2_InsertNameErrorNoSiblingPromotionMutation(t *testing.T) {
	h, rec := collisionRecords(t)
	left := &bt2Node{depth: 0, records: []*IndexRecord{
		rec(0, ""), rec(1, ""), rec(2, ""), rec(3, ""), rec(h, ""), rec(h, "b"),
	}}
	middle := &bt2Node{depth: 0, records: []*IndexRecord{
		rec(h+1, ""), rec(h+2, ""), rec(h+3, ""), rec(h+4, ""), rec(h+5, ""), rec(h+6, ""),
	}}
	right := &bt2Node{depth: 0, records: []*IndexRecord{rec(h+8, "")}}
	root := &bt2Node{depth: 1,
		records:  []*IndexRecord{rec(h, "c"), rec(h+7, "")},
		children: []*bt2Node{left, middle, right},
	}
	bt := NewAttributeNameIndex(128)
	bt.root = root
	bt.syncHeaderFromRoot()
	before := takeBT2TreeShape(bt)
	promoted := left.records[4]

	err := bt.InsertNameRecord("d", [8]byte{0xff}, 0, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no known name")
	requireBT2TreeShapeUnchanged(t, bt, before)
	require.Same(t, promoted, left.records[4], "the unresolved sibling record stays in place")
	require.Equal(t, uint64(15), bt.header.TotalRecords, "no record was added")
}

// TestBTreeV2_InsertNameErrorAfterSplitRootLeavesTreeUnchanged is the deeper
// variant: the full depth-1 root is split (split_root changes the root, the
// depth and the header), then the insertion descends into a depth-1 node
// where redistribute3 promotes an unresolved equal-hash record from the left
// sibling and re-location fails. The failed insert must also roll back the
// root split: root pointer, node structure and header unchanged.
func TestBTreeV2_InsertNameErrorAfterSplitRootLeavesTreeUnchanged(t *testing.T) {
	h, rec := collisionRecords(t)
	l0 := &bt2Node{depth: 0, records: []*IndexRecord{
		rec(0, ""), rec(1, ""), rec(2, ""), rec(3, ""), rec(h, ""), rec(h, "b"),
	}}
	l1 := &bt2Node{depth: 0, records: []*IndexRecord{
		rec(h+1, ""), rec(h+2, ""), rec(h+3, ""), rec(h+4, ""), rec(h+5, ""), rec(h+6, ""),
	}}
	l2 := &bt2Node{depth: 0, records: []*IndexRecord{rec(h+8, "")}}
	l3 := &bt2Node{depth: 0, records: []*IndexRecord{rec(h+21, "")}}
	l4 := &bt2Node{depth: 0, records: []*IndexRecord{rec(h+31, "")}}
	root := &bt2Node{depth: 1,
		records: []*IndexRecord{
			rec(h, "c"), rec(h+7, ""), rec(h+20, ""), rec(h+30, ""),
		},
		children: []*bt2Node{l0, l1, l2, l3, l4},
	}
	bt := NewAttributeNameIndex(128)
	bt.root = root
	bt.syncHeaderFromRoot()
	require.Equal(t, uint16(1), bt.header.Depth)
	require.Equal(t, uint16(4), bt.header.NumRecordsRoot)
	before := takeBT2TreeShape(bt)

	err := bt.InsertNameRecord("d", [8]byte{0xff}, 0, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no known name")
	requireBT2TreeShapeUnchanged(t, bt, before)
	require.Equal(t, uint16(1), bt.header.Depth, "root split rolled back")
	require.Len(t, bt.root.records, 4, "root still holds its four separators")
	require.Len(t, bt.root.children, 5, "root still holds its five leaves")
}
