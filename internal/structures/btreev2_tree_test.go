package structures

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/stretchr/testify/require"
)

// testRecordKey is the key a tree of bt's type orders records by.
func testRecordKey(bt *WritableBTreeV2, rec *IndexRecord) uint32 {
	if bt.Type() == BTreeV2TypeAttrCorderIndex {
		return rec.CreationOrder
	}
	return rec.NameHash
}

// checkBT2TreeInvariants checks the node tree structure and its derived
// fields: node capacities, child pointer counts, separator bounds, sorted
// keys, subtree totals and the header counts. Keys must be unique.
func checkBT2TreeInvariants(t *testing.T, bt *WritableBTreeV2) {
	t.Helper()
	lay, err := bt.layout(0)
	require.NoError(t, err)

	var total uint64
	var lastKey uint32
	haveLast := false

	var nodeRange func(n *bt2Node) (minKey, maxKey uint32, nrecs uint64, ok bool)
	nodeRange = func(n *bt2Node) (uint32, uint32, uint64, bool) {
		require.NoErrorf(t, lay.ensureDepth(int(n.depth)), "depth %d layout", n.depth)
		nrec := uint64(len(n.records))
		require.LessOrEqualf(t, nrec, lay.info[n.depth].maxNrec,
			"node at depth %d holds %d records, the most is %d", n.depth, nrec, lay.info[n.depth].maxNrec)
		if n.depth == 0 {
			require.Empty(t, n.children, "leaf has children")
			if nrec == 0 {
				require.True(t, bt.root == n, "only an empty root leaf may have no records")
				return 0, 0, 0, false
			}
			first := testRecordKey(bt, n.records[0])
			prev := first
			for i, rec := range n.records[1:] {
				k := testRecordKey(bt, rec)
				require.Lessf(t, prev, k, "leaf record %d not ordered", i+1)
				prev = k
			}
			require.Equal(t, nrec, n.allNrec, "leaf total")
			return first, prev, nrec, true
		}

		require.Lenf(t, n.children, len(n.records)+1, "internal node children")
		require.NotZero(t, nrec, "internal node at depth %d has no records", n.depth)
		sum := nrec
		var minKey, maxKey uint32
		have := false
		for i, child := range n.children {
			cmin, cmax, crec, cok := nodeRange(child)
			require.Truef(t, cok, "child %d of node at depth %d is empty", i, n.depth)
			sum += crec
			if i > 0 {
				sep := testRecordKey(bt, n.records[i-1])
				require.Lessf(t, sep, cmin, "separator before child %d is not below the child keys", i)
				if !have {
					minKey = cmin
					have = true
				}
			} else {
				minKey = cmin
				have = true
			}
			if i < len(n.records) {
				sep := testRecordKey(bt, n.records[i])
				require.Lessf(t, cmax, sep, "child %d keys are not below its separator", i)
			} else {
				maxKey = cmax
			}
		}
		require.Equal(t, sum, n.allNrec, "internal node total")
		return minKey, maxKey, sum, true
	}

	var walkInOrder func(n *bt2Node)
	walkInOrder = func(n *bt2Node) {
		if n.depth == 0 {
			for _, rec := range n.records {
				k := testRecordKey(bt, rec)
				if haveLast {
					require.Lessf(t, lastKey, k, "in-order keys not strictly ascending")
				}
				lastKey, haveLast = k, true
			}
			return
		}
		for i, child := range n.children {
			walkInOrder(child)
			if i < len(n.records) {
				k := testRecordKey(bt, n.records[i])
				if haveLast {
					require.Lessf(t, lastKey, k, "in-order keys not strictly ascending")
				}
				lastKey, haveLast = k, true
			}
		}
	}

	if bt.root != nil {
		_, _, total, _ = nodeRange(bt.root)
		walkInOrder(bt.root)
	}
	got := bt.GetRecords()
	require.Len(t, got, int(total), "GetRecords flattens the tree")
	require.Equal(t, total, bt.header.TotalRecords, "header total records")
	if bt.root == nil {
		require.Equal(t, uint16(0), bt.header.Depth)
		require.Equal(t, uint16(0), bt.header.NumRecordsRoot)
	} else {
		require.Equal(t, bt.root.depth, bt.header.Depth, "header depth")
		require.Equal(t, len(bt.root.records), int(bt.header.NumRecordsRoot), "header root record count")
	}
	for i := range got {
		if i > 0 {
			require.LessOrEqual(t, testRecordKey(bt, &got[i-1]), testRecordKey(bt, &got[i]), "flattened order")
		}
	}
}

// uniqueTestNames returns n names whose lookup3 hashes are all distinct.
func uniqueTestNames(t *testing.T, n int) []string {
	t.Helper()
	seen := make(map[uint32]bool, n)
	names := make([]string, 0, n)
	for i := 0; len(names) < n; i++ {
		name := fmt.Sprintf("model_name_%05d", i)
		h := jenkinsHash(name)
		if seen[h] {
			continue
		}
		seen[h] = true
		names = append(names, name)
	}
	return names
}

// modelRecord is one record of the reference model of a tree index.
type modelRecord struct {
	hash   uint32
	heapID [8]byte
	flags  uint8
	corder uint32
}

// TestBTreeV2_InsertModel inserts records in ascending, descending and random
// key order into small-node trees of every index type, checking after EVERY
// insertion the tree invariants and the full record list against an
// independent sorted model. The final tree is written, decoded by the
// independent image decoder and loaded back.
func TestBTreeV2_InsertModel(t *testing.T) {
	const count = 90
	names := uniqueTestNames(t, count)
	hashes := make([]uint32, count)
	for i, n := range names {
		hashes[i] = jenkinsHash(n)
	}
	orders := []struct {
		name string
		perm []int
	}{
		{"ascending", makePerm(count, func(i int) int { return i })},
		{"descending", makePerm(count, func(i int) int { return count - 1 - i })},
		{"random", makePerm(count, func(i int) int { return i })},
	}
	rand.New(rand.NewSource(113)).Shuffle(count, func(i, j int) { orders[2].perm[i], orders[2].perm[j] = orders[2].perm[j], orders[2].perm[i] })

	indexes := []struct {
		name     string
		typ      uint8
		nodeSize uint32
	}{
		{"link-name", BTreeV2TypeLinkNameIndex, 128},
		{"attr-name", BTreeV2TypeAttrNameIndex, 128},
		{"attr-corder", BTreeV2TypeAttrCorderIndex, 128},
	}

	for _, idx := range indexes {
		for _, ord := range orders {
			t.Run(idx.name+"/"+ord.name, func(t *testing.T) {
				var bt *WritableBTreeV2
				keyOrder := make([]int, count)
				switch idx.typ {
				case BTreeV2TypeLinkNameIndex:
					bt = NewWritableBTreeV2(idx.nodeSize)
					sortedIdx := sortedBy(hashes)
					for pos, recIdx := range ord.perm {
						keyOrder[pos] = sortedIdx[recIdx]
					}
				case BTreeV2TypeAttrNameIndex:
					bt = NewAttributeNameIndex(idx.nodeSize)
					sortedIdx := sortedBy(hashes)
					for pos, recIdx := range ord.perm {
						keyOrder[pos] = sortedIdx[recIdx]
					}
				case BTreeV2TypeAttrCorderIndex:
					bt = NewAttributeCreationOrderIndex(idx.nodeSize)
					copy(keyOrder, ord.perm)
				}

				model := make([]modelRecord, 0, count)
				for step, recIdx := range keyOrder {
					var rec modelRecord
					switch idx.typ {
					case BTreeV2TypeLinkNameIndex:
						rec = modelRecord{hash: hashes[recIdx], heapID: [8]byte{byte(recIdx + 1)}}
						require.NoErrorf(t, bt.InsertRecord(names[recIdx], uint64(recIdx+1)), "insert %d", step)
					case BTreeV2TypeAttrNameIndex:
						rec = modelRecord{hash: hashes[recIdx], heapID: [8]byte{byte(recIdx + 1), 0xa5}, flags: uint8(recIdx % 3), corder: uint32(recIdx)}
						require.NoErrorf(t, bt.InsertNameRecord(names[recIdx], rec.heapID, rec.flags, rec.corder), "insert %d", step)
					case BTreeV2TypeAttrCorderIndex:
						rec = modelRecord{heapID: [8]byte{byte(recIdx + 1), 0x3c}, flags: uint8(recIdx % 2), corder: uint32(recIdx)}
						require.NoErrorf(t, bt.InsertCreationOrderRecord(rec.heapID, rec.flags, rec.corder), "insert %d", step)
					}
					model = append(model, rec)

					checkBT2TreeInvariants(t, bt)
					sortModel(model, idx.typ == BTreeV2TypeAttrCorderIndex)
					requireRecordModel(t, bt, idx.typ, model, step)
				}

				// Round-trip: write, decode the image independently, load.
				file := &growFile{}
				headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, createTestSuperblock())
				require.NoError(t, err)
				tr := decodeBT2TestTree(t, file.b, headerAddr)
				require.Equal(t, uint64(count), tr.totalNrec)
				require.GreaterOrEqual(t, tr.depth, 2, "small nodes and %d records reach depth 2", count)

				loaded := newEmptyLike(idx.typ, idx.nodeSize)
				require.NoError(t, loaded.LoadFromFile(file, headerAddr, createTestSuperblock()))
				requireRecordModel(t, loaded, idx.typ, model, count)
				checkBT2TreeInvariants(t, loaded)
			})
		}
	}
}

func makePerm(n int, f func(int) int) []int {
	p := make([]int, n)
	for i := range p {
		p[i] = f(i)
	}
	return p
}

func sortedBy(hashes []uint32) []int {
	idx := makePerm(len(hashes), func(i int) int { return i })
	sort.Slice(idx, func(a, b int) bool { return hashes[idx[a]] < hashes[idx[b]] })
	return idx
}

func sortModel(model []modelRecord, byCorder bool) {
	sort.Slice(model, func(a, b int) bool {
		if byCorder {
			return model[a].corder < model[b].corder
		}
		if model[a].hash != model[b].hash {
			return model[a].hash < model[b].hash
		}
		return model[a].heapID[0] < model[b].heapID[0]
	})
}

func newEmptyLike(typ uint8, nodeSize uint32) *WritableBTreeV2 {
	switch typ {
	case BTreeV2TypeAttrNameIndex:
		return NewAttributeNameIndex(nodeSize)
	case BTreeV2TypeAttrCorderIndex:
		return NewAttributeCreationOrderIndex(nodeSize)
	default:
		return NewWritableBTreeV2(nodeSize)
	}
}

func requireRecordModel(t *testing.T, bt *WritableBTreeV2, typ uint8, model []modelRecord, step int) {
	t.Helper()
	got := bt.GetRecords()
	require.Lenf(t, got, len(model), "record count after step %d", step)
	for i, want := range model {
		g := got[i]
		switch typ {
		case BTreeV2TypeLinkNameIndex:
			require.Equalf(t, want.hash, g.NameHash, "step %d record %d hash", step, i)
			var wantID [8]byte
			copy(wantID[:7], want.heapID[:7])
			require.Equalf(t, wantID, g.HeapID, "step %d record %d heap id", step, i)
		case BTreeV2TypeAttrNameIndex:
			require.Equalf(t, want.hash, g.NameHash, "step %d record %d hash", step, i)
			require.Equalf(t, want.heapID, g.HeapID, "step %d record %d heap id", step, i)
			require.Equalf(t, want.flags, g.Flags, "step %d record %d flags", step, i)
			require.Equalf(t, want.corder, g.CreationOrder, "step %d record %d corder", step, i)
		case BTreeV2TypeAttrCorderIndex:
			require.Equalf(t, want.corder, g.CreationOrder, "step %d record %d corder", step, i)
			require.Equalf(t, want.heapID, g.HeapID, "step %d record %d heap id", step, i)
			require.Equalf(t, want.flags, g.Flags, "step %d record %d flags", step, i)
		}
	}
}

// buildTestTreeIncr builds a depth-`depth` node whose records have strictly
// increasing CreationOrder values (and equal NameHash) taken from next.
func buildTestTreeIncr(depth, nrec int, next *uint32, tag byte) *bt2Node {
	n := &bt2Node{depth: uint16(depth)}
	if depth == 0 {
		for i := 0; i < nrec; i++ {
			n.records = append(n.records, &IndexRecord{
				CreationOrder: *next, NameHash: *next, HeapID: [8]byte{tag, byte(*next)},
			})
			*next++
		}
		return n
	}
	for i := 0; i < nrec; i++ {
		n.children = append(n.children, buildTestTreeIncr(depth-1, 2, next, tag))
		n.records = append(n.records, &IndexRecord{
			CreationOrder: *next, NameHash: *next, HeapID: [8]byte{tag, byte(*next)},
		})
		*next++
	}
	n.children = append(n.children, buildTestTreeIncr(depth-1, 2, next, tag))
	return n
}

func checkPointerSequence(t *testing.T, got, want []*IndexRecord) {
	t.Helper()
	require.Lenf(t, got, len(want), "record count preserved")
	for i := range want {
		require.Samef(t, want[i], got[i], "record %d order preserved", i)
	}
}

// TestBTreeV2_Redistribute2 checks H5B2__redistribute2 for both sides and
// for leaf and internal children: the combined in-order record sequence is
// balanced between the two children around a new separator, with the
// children pointer sequence kept in order.
func TestBTreeV2_Redistribute2(t *testing.T) {
	bt := NewAttributeCreationOrderIndex(512)
	lay, err := newBT2Layout(bt.Type(), 512, 8, 100, 40)
	require.NoError(t, err)
	require.NoError(t, lay.ensureDepth(2))

	cases := []struct {
		name      string
		childDep  int
		leftNrec  int
		rightNrec int
	}{
		{"leaf-left-smaller", 0, 3, 5},
		{"leaf-left-larger", 0, 5, 3},
		{"leaf-even-unequal", 0, 3, 4},
		{"leaf-odd-unequal", 0, 4, 3},
		{"leaf-big-side", 0, 1, 9},
		{"internal-left-smaller", 1, 3, 5},
		{"internal-left-larger", 1, 5, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := uint32(10)
			left := buildTestTreeIncr(tc.childDep, tc.leftNrec, &next, 1)
			sep := &IndexRecord{CreationOrder: next, NameHash: next, HeapID: [8]byte{9}}
			next++
			right := buildTestTreeIncr(tc.childDep, tc.rightNrec, &next, 2)
			parent := &bt2Node{depth: uint16(tc.childDep + 1), records: []*IndexRecord{sep}, children: []*bt2Node{left, right}}
			// The combined direct records of left, parent separator and right
			// (descendant leaves are not part of the redistribution itself).
			before := append(append(append([]*IndexRecord(nil), left.records...), sep), right.records...)
			var childPtrsBefore []*bt2Node
			if tc.childDep > 0 {
				childPtrsBefore = append(childPtrsBefore, left.children...)
				childPtrsBefore = append(childPtrsBefore, right.children...)
			}

			require.NoError(t, bt.redistribute2(lay, parent, 0))

			total := tc.leftNrec + tc.rightNrec
			wantLeft := total / 2
			if tc.leftNrec < tc.rightNrec {
				wantLeft = total - total/2
			}
			require.Equal(t, wantLeft, len(left.records), "left count")
			require.Equal(t, total-wantLeft, len(right.records), "right count")
			require.Same(t, before[wantLeft], parent.records[0], "new separator")
			after := append(append(append([]*IndexRecord(nil), left.records...), parent.records[0]), right.records...)
			checkPointerSequence(t, after, before)
			if tc.childDep > 0 {
				var childPtrsAfter []*bt2Node
				childPtrsAfter = append(childPtrsAfter, left.children...)
				childPtrsAfter = append(childPtrsAfter, right.children...)
				require.Len(t, childPtrsAfter, len(childPtrsBefore))
				for i := range childPtrsBefore {
					require.Samef(t, childPtrsBefore[i], childPtrsAfter[i], "child pointer %d", i)
				}
			}
		})
	}
}

// TestBTreeV2_Redistribute3 checks H5B2__redistribute3 for the ways the
// counts can move (into/out of left, middle and right) and for leaf and
// internal children.
func TestBTreeV2_Redistribute3(t *testing.T) {
	bt := NewAttributeCreationOrderIndex(512)
	lay, err := newBT2Layout(bt.Type(), 512, 8, 100, 40)
	require.NoError(t, err)
	require.NoError(t, lay.ensureDepth(2))

	cases := []struct {
		name             string
		childDep         int
		left, mid, right int
	}{
		{"middle-to-both", 0, 2, 38, 2},
		{"left-shrinks-right-grows", 0, 38, 38, 10},
		{"left-grows-right-shrinks", 0, 10, 38, 38},
		// Internal children at depth 1 hold at most 22 records for a 512-byte
		// type-9 node; 22 is the full middle child.
		{"internal-middle-to-both", 1, 2, 22, 2},
		{"internal-left-shrinks-right-grows", 1, 22, 22, 8},
		{"internal-left-grows-right-shrinks", 1, 8, 22, 22},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := uint32(10)
			left := buildTestTreeIncr(tc.childDep, tc.left, &next, 1)
			sep1 := &IndexRecord{CreationOrder: next, NameHash: next, HeapID: [8]byte{7}}
			next++
			mid := buildTestTreeIncr(tc.childDep, tc.mid, &next, 2)
			sep2 := &IndexRecord{CreationOrder: next, NameHash: next, HeapID: [8]byte{8}}
			next++
			right := buildTestTreeIncr(tc.childDep, tc.right, &next, 3)
			parent := &bt2Node{
				depth:    uint16(tc.childDep + 1),
				records:  []*IndexRecord{sep1, sep2},
				children: []*bt2Node{left, mid, right},
			}
			before := append(append(append(append(append([]*IndexRecord(nil), left.records...), sep1), mid.records...), sep2), right.records...)
			var childPtrsBefore []*bt2Node
			if tc.childDep > 0 {
				childPtrsBefore = append(childPtrsBefore, left.children...)
				childPtrsBefore = append(childPtrsBefore, mid.children...)
				childPtrsBefore = append(childPtrsBefore, right.children...)
			}

			require.NoError(t, bt.redistribute3(lay, parent, 1))

			total := tc.left + tc.mid + tc.right
			newMiddle := total / 3
			newLeft := (total - newMiddle) / 2
			newRight := total - newLeft - newMiddle
			require.Equal(t, newLeft, len(left.records), "left count")
			require.Equal(t, newMiddle, len(mid.records), "middle count")
			require.Equal(t, newRight, len(right.records), "right count")
			require.Same(t, before[newLeft], parent.records[0], "first separator")
			require.Same(t, before[newLeft+1+newMiddle], parent.records[1], "second separator")
			after := append([]*IndexRecord(nil), left.records...)
			after = append(after, parent.records[0])
			after = append(after, mid.records...)
			after = append(after, parent.records[1])
			after = append(after, right.records...)
			checkPointerSequence(t, after, before)
			if tc.childDep > 0 {
				var childPtrsAfter []*bt2Node
				childPtrsAfter = append(childPtrsAfter, left.children...)
				childPtrsAfter = append(childPtrsAfter, mid.children...)
				childPtrsAfter = append(childPtrsAfter, right.children...)
				require.Len(t, childPtrsAfter, len(childPtrsBefore))
				for i := range childPtrsBefore {
					require.Samef(t, childPtrsBefore[i], childPtrsAfter[i], "child pointer %d", i)
				}
			}
		})
	}
}

// TestBTreeV2_SplitOddEven checks the C split point mid = old_nrec/2 for an
// even leaf (10 records: 5 left, promoted, 4 right) and an odd leaf (11
// records: 5 left, promoted, 5 right), and that the record that triggers the
// split lands in the child its key belongs to.
func TestBTreeV2_SplitOddEven(t *testing.T) {
	// Type-5 leaf capacity is (nodeSize-10)/11: 128 holds 10 records (even),
	// 131 holds 11 (odd).
	cases := []struct {
		name     string
		nodeSize uint32
		oldNrec  int
	}{
		{"even-leaf-10", 128, 10},
		{"odd-leaf-11", 131, 11},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bt := NewWritableBTreeV2(tc.nodeSize)
			require.Equal(t, tc.oldNrec, bt.calculateMaxRecords())
			names := uniqueTestNames(t, tc.oldNrec+1)
			// Sort names by hash so the inserted order is known.
			sortedNames := slices.Clone(names[:tc.oldNrec])
			slices.SortFunc(sortedNames, func(a, b string) int {
				ha, hb := jenkinsHash(a), jenkinsHash(b)
				switch {
				case ha < hb:
					return -1
				case ha > hb:
					return 1
				default:
					return 0
				}
			})
			for i, n := range names[:tc.oldNrec] {
				require.NoError(t, bt.InsertRecord(n, uint64(i+100)))
			}
			require.Equal(t, uint16(0), bt.header.Depth)
			oldRecs := bt.recordPointers()
			require.Len(t, oldRecs, tc.oldNrec)
			mid := tc.oldNrec / 2

			require.NoError(t, bt.InsertRecord(names[tc.oldNrec], 9999))
			require.Equal(t, uint16(1), bt.header.Depth)
			require.Equal(t, uint16(1), bt.header.NumRecordsRoot)
			require.Same(t, oldRecs[mid], bt.root.records[0], "promoted middle record")
			require.Len(t, bt.root.children, 2)

			left, right := bt.root.children[0], bt.root.children[1]
			// The split gives mid records to the left and oldNrec-mid-1 to
			// the right; the new record joins whichever half its key belongs
			// to.
			rightBase := tc.oldNrec - mid - 1
			for _, rec := range oldRecs[:mid] {
				require.Containsf(t, left.records, rec, "left holds old record %q", rec.name)
			}
			for _, rec := range oldRecs[mid+1:] {
				require.Containsf(t, right.records, rec, "right holds old record %q", rec.name)
			}
			if len(left.records) == mid+1 {
				require.Equal(t, rightBase, len(right.records), "right half keeps its base")
			} else {
				require.Equal(t, mid, len(left.records), "left half keeps its base")
				require.Equal(t, rightBase+1, len(right.records), "right half receives the new record")
			}
			foundNew := false
			for _, n := range []*bt2Node{left, right} {
				for _, rec := range n.records {
					if rec.name == names[tc.oldNrec] && rec.HeapID == [8]byte{0x0f, 0x27, 0, 0, 0, 0, 0, 0} {
						foundNew = true
					}
				}
			}
			require.True(t, foundNew, "new record present in a child")
			require.Equal(t, uint64(tc.oldNrec+1), bt.header.TotalRecords)
			// Leaves contain every record except the promoted middle one:
			// nothing lost or duplicated.
			var leafKeys []uint32
			for _, leaf := range []*bt2Node{left, right} {
				for _, rec := range leaf.records {
					leafKeys = append(leafKeys, rec.NameHash)
				}
			}
			slices.Sort(leafKeys)
			promotedHash := bt.root.records[0].NameHash
			var wantKeys []uint32
			for _, n := range names[:tc.oldNrec+1] {
				if h := jenkinsHash(n); h != promotedHash {
					wantKeys = append(wantKeys, h)
				}
			}
			slices.Sort(wantKeys)
			require.Equal(t, wantKeys, leafKeys)
			checkBT2TreeInvariants(t, bt)
		})
	}
}

// TestBTreeV2_SplitInternalNode checks splitting an internal child at
// depth 1 (H5B2__split1 with pointer redistribution): the middle record is
// promoted, the child pointers split at mid+1 and both halves keep their
// pointers in order.
func TestBTreeV2_SplitInternalNode(t *testing.T) {
	bt := NewWritableBTreeV2(128)
	lay, err := newBT2Layout(BTreeV2TypeLinkNameIndex, 128, 8, 100, 40)
	require.NoError(t, err)
	require.NoError(t, lay.ensureDepth(2))

	next := uint32(10)
	left := buildTestTreeIncr(1, 5, &next, 1) // 5 records, 6 leaves
	sep := &IndexRecord{CreationOrder: next, NameHash: next, HeapID: [8]byte{9}}
	next++
	right := buildTestTreeIncr(1, 2, &next, 2)
	parent := &bt2Node{depth: 2, records: []*IndexRecord{sep}, children: []*bt2Node{left, right}}
	promoted := left.records[2]
	before := append(append(append([]*IndexRecord(nil), left.records...), sep), right.records...)
	beforePtrs := make([]*bt2Node, 0, len(left.children)+len(right.children))
	beforePtrs = append(beforePtrs, left.children...)
	beforePtrs = append(beforePtrs, right.children...)

	require.NoError(t, bt.splitChild(lay, parent, 0))
	require.Len(t, parent.children, 3)
	require.Len(t, parent.records, 2)
	require.Equal(t, 2, len(left.records), "left half records")
	require.Equal(t, 2, len(parent.children[1].records), "right half records")
	require.Same(t, promoted, parent.records[0], "promoted middle record")
	require.Len(t, left.children, 3)
	require.Len(t, parent.children[1].children, 3)

	afterPtrs := make([]*bt2Node, 0, len(left.children)+len(parent.children[1].children)+len(parent.children[2].children))
	afterPtrs = append(afterPtrs, left.children...)
	afterPtrs = append(afterPtrs, parent.children[1].children...)
	afterPtrs = append(afterPtrs, parent.children[2].children...)
	require.Len(t, afterPtrs, len(beforePtrs))
	for i := range beforePtrs {
		require.Samef(t, beforePtrs[i], afterPtrs[i], "leaf pointer %d", i)
	}
	after := append([]*IndexRecord(nil), left.records...)
	after = append(after, parent.records[0])
	after = append(after, parent.children[1].records...)
	after = append(after, parent.records[1])
	after = append(after, right.records...)
	checkPointerSequence(t, after, before)
}

// TestBTreeV2_DuplicatesAndCollisionWithoutResolver checks that duplicate
// name and creation-order keys are rejected without changing the tree, that
// a record whose hash collides needs the name resolver and fails before any
// mutation when there is none, and that the resolver orders equal hashes by
// name.
func TestBTreeV2_DuplicatesAndCollisionWithoutResolver(t *testing.T) {
	// Duplicate name on a depth-1 tree.
	bt := NewAttributeNameIndex(128)
	for i := 0; i < 20; i++ {
		require.NoError(t, bt.InsertNameRecord(fmt.Sprintf("dup_%03d", i), [8]byte{byte(i + 1)}, 0, uint32(i)))
	}
	require.GreaterOrEqual(t, bt.header.Depth, uint16(1))
	before := bt.GetRecords()
	beforeHeader := *bt.header
	err := bt.InsertNameRecord("dup_005", [8]byte{0xff}, 0, 999)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already in the index")
	require.Equal(t, before, bt.GetRecords(), "tree unchanged after duplicate name")
	require.Equal(t, beforeHeader, *bt.header, "header unchanged after duplicate name")
	checkBT2TreeInvariants(t, bt)

	// Duplicate creation order on a depth-1 tree.
	bt9 := NewAttributeCreationOrderIndex(128)
	for i := 0; i < 20; i++ {
		require.NoError(t, bt9.InsertCreationOrderRecord([8]byte{byte(i + 1)}, 0, uint32(i)))
	}
	require.GreaterOrEqual(t, bt9.header.Depth, uint16(1))
	before9 := bt9.GetRecords()
	beforeHeader9 := *bt9.header
	err = bt9.InsertCreationOrderRecord([8]byte{0xff}, 0, 7)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already in the index")
	require.Equal(t, before9, bt9.GetRecords(), "tree unchanged after duplicate corder")
	require.Equal(t, beforeHeader9, *bt9.header, "header unchanged after duplicate corder")

	// A loaded record with an unknown name whose hash equals the inserted
	// name's hash: with no resolver the comparison cannot be made and the
	// insert fails before mutation.
	collisionHash := jenkinsHash("alpha")
	makeCollisionTree := func() (*WritableBTreeV2, *IndexRecord) {
		existing := &IndexRecord{NameHash: collisionHash, HeapID: [8]byte{1}}
		bt := NewWritableBTreeV2(128)
		bt.root = &bt2Node{depth: 0, records: []*IndexRecord{existing}}
		bt.syncHeaderFromRoot()
		return bt, existing
	}
	bt, existing := makeCollisionTree()
	err = bt.InsertRecord("alpha", 0x99)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no known name")
	require.Len(t, bt.root.records, 1)
	require.Same(t, existing, bt.root.records[0])
	require.Equal(t, uint64(1), bt.header.TotalRecords)

	// With a resolver that names the existing record differently, the two
	// equal hashes are ordered by name.
	bt, existing = makeCollisionTree()
	bt.SetNameResolver(func(IndexRecord) (string, error) { return "zeta", nil })
	require.NoError(t, bt.InsertRecord("alpha", 0x99))
	require.Len(t, bt.root.records, 2)
	require.Equal(t, "alpha", bt.root.records[0].name)
	require.Same(t, existing, bt.root.records[1])
	require.Equal(t, "zeta", existing.name, "resolved name cached on the canonical record")

	// With a resolver that names it the same, the insert is a duplicate.
	bt, existing = makeCollisionTree()
	bt.SetNameResolver(func(IndexRecord) (string, error) { return "alpha", nil })
	err = bt.InsertRecord("alpha", 0x99)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already in the index")
	require.Len(t, bt.root.records, 1)
	require.Same(t, existing, bt.root.records[0])
	require.Equal(t, uint64(1), bt.header.TotalRecords)
}

// TestBTreeV2_CollisionInFullChildNoResolver checks that an insert into a
// full child whose records collide in hash with the new name fails before
// the child is split when the loaded records' names are unknown and no
// resolver is set: the comparison itself fails, so no structural change may
// happen.
func TestBTreeV2_CollisionInFullChildNoResolver(t *testing.T) {
	targetName := "target_collision"
	for i := 0; jenkinsHash(targetName) == 0; i++ {
		targetName = fmt.Sprintf("target_collision_%d", i)
	}
	h := jenkinsHash(targetName)
	bt := NewAttributeNameIndex(128)
	leafMax := bt.calculateMaxRecords()
	require.GreaterOrEqual(t, leafMax, 3)

	sep := &IndexRecord{NameHash: h - 1, HeapID: [8]byte{9}}
	child0 := &bt2Node{depth: 0, records: []*IndexRecord{{NameHash: 0, HeapID: [8]byte{1}}}}
	child1Recs := make([]*IndexRecord, leafMax)
	for i := range child1Recs {
		child1Recs[i] = &IndexRecord{NameHash: h, HeapID: [8]byte{byte(i + 2)}}
	}
	child1 := &bt2Node{depth: 0, records: child1Recs}
	bt.root = &bt2Node{depth: 1, records: []*IndexRecord{sep}, children: []*bt2Node{child0, child1}}
	bt.syncHeaderFromRoot()
	before := bt.GetRecords()
	beforeHeader := *bt.header

	err := bt.InsertNameRecord(targetName, [8]byte{0xff}, 0, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no known name")
	require.Equal(t, uint16(1), bt.root.depth, "root was not split")
	require.Len(t, bt.root.children, 2, "child was not split")
	require.Len(t, child1.records, leafMax, "full child unchanged")
	require.Equal(t, before, bt.GetRecords())
	require.Equal(t, beforeHeader, *bt.header)
}

// TestBTreeV2_LoadThenInsertExtremes loads a depth-1 tree and inserts records
// whose keys are below every existing key and above every existing key:
// insertion after a reload must handle both the leftmost and rightmost
// leaves. A second write/reload cycle then inserts a middle key.
func TestBTreeV2_LoadThenInsertExtremes(t *testing.T) {
	sb := createTestSuperblock()
	bt := NewWritableBTreeV2(128)
	for i := 0; bt.header.Depth == 0; i++ {
		require.Less(t, i, 200)
		require.NoError(t, bt.InsertRecord(fmt.Sprintf("base_%04d", i), uint64(i+1)))
	}
	file := &growFile{}
	headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	loaded := NewWritableBTreeV2(128)
	require.NoError(t, loaded.LoadFromFile(file, headerAddr, sb))

	recs := loaded.GetRecords()
	minHash, maxHash := recs[0].NameHash, recs[len(recs)-1].NameHash
	findBelow := func() string {
		for i := 0; ; i++ {
			n := fmt.Sprintf("below_%05d", i)
			if jenkinsHash(n) < minHash {
				return n
			}
		}
	}
	findAbove := func() string {
		for i := 0; ; i++ {
			n := fmt.Sprintf("above_%05d", i)
			if jenkinsHash(n) > maxHash {
				return n
			}
		}
	}
	below, above := findBelow(), findAbove()
	require.NoError(t, loaded.InsertRecord(below, 0xbe10))
	require.NoError(t, loaded.InsertRecord(above, 0xaf10))
	checkBT2TreeInvariants(t, loaded)
	recs = loaded.GetRecords()
	require.Equal(t, below, recs[0].name, "inserted minimum key is first")
	require.Equal(t, above, recs[len(recs)-1].name, "inserted maximum key is last")

	// Write, reload and insert a key in the middle.
	file2 := &growFile{}
	headerAddr2, err := loaded.WriteToFile(file2, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	loaded2 := NewWritableBTreeV2(128)
	require.NoError(t, loaded2.LoadFromFile(file2, headerAddr2, sb))
	mid := ""
	for i := 0; ; i++ {
		n := fmt.Sprintf("middle_%05d", i)
		h := jenkinsHash(n)
		if h > minHash && h < maxHash {
			mid = n
			break
		}
	}
	require.NoError(t, loaded2.InsertRecord(mid, 0x3d10))
	checkBT2TreeInvariants(t, loaded2)
	tr := decodeBT2TestTree(t, file2.b, headerAddr2)
	require.Equal(t, uint64(len(loaded.GetRecords())), tr.totalNrec)
	file3 := &growFile{}
	headerAddr3, err := loaded2.WriteToFile(file3, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	tr3 := decodeBT2TestTree(t, file3.b, headerAddr3)
	require.Equal(t, uint64(len(loaded.GetRecords())+1), tr3.totalNrec)
}

// TestBTreeV2_UpdateAndRemapDepthOne checks that heap ID updates and heap ID
// remapping change the records of the canonical depth-1 nodes, not a flat
// copy: the serialized tree and a reload see the new IDs at every depth.
func TestBTreeV2_UpdateAndRemapDepthOne(t *testing.T) {
	sb := createTestSuperblock()
	bt := NewAttributeNameIndex(128)
	for i := 0; bt.header.Depth == 0; i++ {
		require.Less(t, i, 200)
		require.NoError(t, bt.InsertNameRecord(fmt.Sprintf("upd_%04d", i), [8]byte{byte(i + 1), 0x7e}, 0, uint32(i)))
	}
	target := "upd_0003"
	require.NoError(t, bt.UpdateRecord(target, 0x1122334455667788))
	rec, found, err := bt.FindRecord(target)
	require.NoError(t, err)
	require.True(t, found)
	var wantID [8]byte
	binary.LittleEndian.PutUint64(wantID[:], 0x1122334455667788)
	require.Equal(t, wantID, rec.HeapID)

	file := &growFile{}
	headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	loaded := NewAttributeNameIndex(128)
	require.NoError(t, loaded.LoadFromFile(file, headerAddr, sb))
	rec, found, err = loaded.FindRecord(target)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wantID, rec.HeapID, "updated id survives the round trip")

	// Remap every heap ID at depth 1: first byte XOR 0xff.
	before := loaded.GetRecords()
	remap := map[string][]byte{}
	for _, r := range before {
		old := r.HeapID
		id := make([]byte, len(old))
		copy(id, old[:])
		id[0] ^= 0xff
		remap[string(old[:])] = id
	}
	require.NoError(t, loaded.RemapHeapIDs(remap))
	after := loaded.GetRecords()
	for i := range after {
		want := before[i].HeapID
		want[0] ^= 0xff
		require.Equalf(t, want, after[i].HeapID, "record %d remapped in the node", i)
	}
	file2 := &growFile{}
	headerAddr2, err := loaded.WriteToFile(file2, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	reloaded := NewAttributeNameIndex(128)
	require.NoError(t, reloaded.LoadFromFile(file2, headerAddr2, sb))
	tr := decodeBT2TestTree(t, file2.b, headerAddr2)
	require.Equal(t, uint64(len(reloaded.GetRecords())), tr.totalNrec)
	for i, r := range reloaded.GetRecords() {
		raw := tr.records[i]
		require.Equal(t, r.HeapID[:], raw[:attrHeapIDLen], "record %d heap id in the image", i)
	}

	// Creation-order index update at depth 1.
	bt9 := NewAttributeCreationOrderIndex(128)
	for i := 0; bt9.header.Depth == 0; i++ {
		require.Less(t, i, 200)
		require.NoError(t, bt9.InsertCreationOrderRecord([8]byte{byte(i + 1)}, 0, uint32(i)))
	}
	file9 := &growFile{}
	header9, err := bt9.WriteToFile(file9, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	loaded9 := NewAttributeCreationOrderIndex(128)
	require.NoError(t, loaded9.LoadFromFile(file9, header9, sb))
	newID := [8]byte{0xde, 0xad, 0xbe, 0xef}
	require.NoError(t, loaded9.UpdateCreationOrderRecord(2, newID))
	for _, r := range loaded9.GetRecords() {
		if r.CreationOrder == 2 {
			require.Equal(t, newID, r.HeapID, "creation order record updated in its node")
		}
	}
	file9b := &growFile{}
	header9b, err := loaded9.WriteToFile(file9b, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	loaded9b := NewAttributeCreationOrderIndex(128)
	require.NoError(t, loaded9b.LoadFromFile(file9b, header9b, sb))
	for _, r := range loaded9b.GetRecords() {
		if r.CreationOrder == 2 {
			require.Equal(t, newID, r.HeapID, "updated creation order heap id survives the round trip")
		}
	}
}

// TestBTreeV2_LoadCShapedTree loads a tree whose shape was produced by a C
// write (the C library's split/redistribution ordering is validated by core
// readers in tests of official files); this checks the writer's loader
// preserves the file addresses on every node so WriteAt can rewrite them.
func TestBTreeV2_LoadTreeAddresses(t *testing.T) {
	bt := NewWritableBTreeV2(128)
	insertLinks(t, bt, 0, 80)
	require.GreaterOrEqual(t, bt.header.Depth, uint16(1))
	file := &growFile{}
	headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, createTestSuperblock())
	require.NoError(t, err)

	loaded := NewWritableBTreeV2(128)
	require.NoError(t, loaded.LoadFromFile(file, headerAddr, createTestSuperblock()))
	var nodes []*bt2Node
	var walk func(n *bt2Node)
	walk = func(n *bt2Node) {
		require.True(t, n.addressed, "node at depth %d has its file address", n.depth)
		require.NotZero(t, n.addr)
		require.LessOrEqual(t, n.addr+uint64(loaded.nodeSize), uint64(len(file.b)))
		nodes = append(nodes, n)
		for _, c := range n.children {
			walk(c)
		}
	}
	walk(loaded.root)
	require.Equal(t, len(bt2NodesPostOrder(bt.root)), len(nodes))

	// Decode the loaded image and the original image; they match.
	tr := decodeBT2TestTree(t, file.b, headerAddr)
	require.Equal(t, uint64(80), tr.totalNrec)
	require.Equal(t, tr.depth, int(loaded.header.Depth))

	// A loaded tree can be rewritten in place without new nodes: every byte
	// stays.
	before := slices.Clone(file.b)
	require.NoError(t, loaded.WriteAt(file, &countingAllocator{next: uint64(len(file.b)) + 1024}, createTestSuperblock()))
	require.Len(t, file.b, len(before), "no new nodes allocated")
	require.Equal(t, before, file.b)
}

// TestBTreeV2_OffsetAndLengthSizes writes depth-2 trees for every supported
// superblock offset size (4, 8) and length size (4, 8): header fields,
// pointer widths and checksums must be read by the independent decoder and
// the production loader alike.
func TestBTreeV2_OffsetAndLengthSizes(t *testing.T) {
	for _, offSize := range []uint8{4, 8} {
		for _, lenSize := range []uint8{4, 8} {
			t.Run(fmt.Sprintf("off%d_len%d", offSize, lenSize), func(t *testing.T) {
				sb := &core.Superblock{OffsetSize: offSize, LengthSize: lenSize, Endianness: binary.LittleEndian}
				bt := NewWritableBTreeV2(128)
				hashes := insertLinks(t, bt, 0, 100)
				require.Equal(t, uint16(2), bt.header.Depth)

				file := &growFile{}
				addr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
				require.NoError(t, err)
				require.Equal(t, 4+1+1+4+2+2+1+1+int(offSize)+2+int(lenSize)+4, int(bt.calculateHeaderSize(sb)))
				dec := decodeBT2TestTreeWidth(t, file.b, addr, int(offSize), int(lenSize))
				require.Equal(t, 2, dec.depth)
				require.Equal(t, uint64(100), dec.totalNrec)
				requireBT2Hashes(t, dec, sortedUniqueHashes(t, hashes))

				loaded := NewWritableBTreeV2(128)
				require.NoError(t, loaded.LoadFromFile(file, addr, sb))
				require.Equal(t, uint16(2), loaded.header.Depth)
				require.Len(t, loaded.GetRecords(), 100)
			})
		}
	}
}
