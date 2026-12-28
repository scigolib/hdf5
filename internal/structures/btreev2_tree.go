// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"slices"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// B-tree v2 node layout constants (H5B2pkg.h:63-74, H5B2cache.c).
const (
	// bt2NodePrefixSize is signature(4), version(1), type(1): the bytes
	// before the records of a leaf or internal node (H5B2_LEAF_PREFIX_SIZE,
	// H5B2_INT_PREFIX_SIZE).
	bt2NodePrefixSize = 4 + 1 + 1
	// bt2ChecksumSize is the lookup3 metadata checksum at the end of a node.
	bt2ChecksumSize = 4
	// bt2NodeOverhead is the prefix and checksum, the bytes of a node that
	// hold no record or pointer.
	bt2NodeOverhead = bt2NodePrefixSize + bt2ChecksumSize

	// maxBT2TreeDepth caps the depth of a tree the writer loads or builds.
	maxBT2TreeDepth = 64
)

// bt2Node is one node of the writable v2 B-tree: a leaf (depth 0, no
// children) or an internal node (depth > 0, len(records)+1 children). The
// node tree is the single source of truth of the writable tree; records are
// pointers, so resolving a name or rewriting a heap ID once is visible
// everywhere.
type bt2Node struct {
	depth     uint16
	records   []*IndexRecord
	children  []*bt2Node // len == len(records)+1 for internal nodes; nil for leaves
	addr      uint64     // file address; meaningful when addressed is true
	addressed bool       // true when loaded from a file or placed by a write
	allNrec   uint64     // subtree record total; derived by refreshTotals/load
}

// bt2NodeInfo is the per-depth node information of H5B2__hdr_init
// (H5B2hdr.c:138-190).
type bt2NodeInfo struct {
	maxNrec        uint64
	splitNrec      uint64
	mergeNrec      uint64
	cumMaxNrec     uint64
	cumMaxNrecSize int
}

// bt2Layout holds the node capacities of a v2 B-tree for its header
// parameters. Depth 0 is the leaf; depth d > 0 is an internal node whose
// children are at depth d-1.
type bt2Layout struct {
	typ         uint8
	nodeSize    uint64
	recSize     uint64
	addrSize    uint64
	maxNrecSize int
	splitPct    uint8
	mergePct    uint8
	info        []bt2NodeInfo
}

// bt2LimitEncSize is H5VM_limit_enc_size: the bytes needed to hold a value
// from 0 to limit (H5VMprivate.h:448-451), log2(limit)/8 + 1.
func bt2LimitEncSize(limit uint64) int {
	if limit == 0 {
		return 1
	}
	return (bits.Len64(limit)-1)/8 + 1
}

// bt2Count64 converts a record count or byte size to uint64. Callers pass
// slice lengths, non-negative counts and validated sizes.
func bt2Count64(n int) uint64 {
	return uint64(n) //nolint:gosec // G115: counts, sizes and slice lengths are non-negative
}

// bt2IntSize converts a layout size to int. Layout sizes are bounded by the
// node size cap (16 MiB) or an address size of at most 8 bytes.
func bt2IntSize(n uint64) int {
	return int(n) //nolint:gosec // G115: layout sizes fit in int on every supported platform
}

// newBT2Layout computes the leaf node information for the header parameters
// (H5B2hdr.c:95-212). Deeper levels are added on demand by ensureDepth.
func newBT2Layout(typ uint8, nodeSize uint32, addrSize int, splitPct, mergePct uint8) (*bt2Layout, error) {
	recSize, known := recordSizeOf(typ)
	if !known {
		return nil, fmt.Errorf("%w: B-tree type %d", ErrInvalidBTreeType, typ)
	}
	if addrSize != 2 && addrSize != 4 && addrSize != 8 {
		return nil, fmt.Errorf("%w: B-tree address size %d", ErrInvalidBTreeType, addrSize)
	}
	if nodeSize == 0 || uint64(nodeSize) > maxBTreeV2NodeSize {
		return nil, fmt.Errorf("%w: B-tree node size %d is outside 1..%d", ErrInvalidNodeSize, nodeSize, maxBTreeV2NodeSize)
	}
	if splitPct == 0 || splitPct > 100 {
		return nil, fmt.Errorf("%w: B-tree split percent %d is outside 1..100", ErrInvalidBTreeType, splitPct)
	}
	if mergePct == 0 || mergePct > 100 || uint(mergePct) >= uint(splitPct)/2 {
		return nil, fmt.Errorf("%w: B-tree merge percent %d does not fit split percent %d",
			ErrInvalidBTreeType, mergePct, splitPct)
	}
	recSize64 := bt2Count64(recSize)
	if uint64(nodeSize) <= bt2NodeOverhead+recSize64 {
		return nil, fmt.Errorf("%w: node size %d holds no %d-byte record", ErrInvalidNodeSize, nodeSize, recSize)
	}

	leafMax := (uint64(nodeSize) - bt2NodeOverhead) / recSize64
	maxNrecSize := bt2LimitEncSize(leafMax)
	if maxNrecSize > 2 {
		return nil, fmt.Errorf("%w: node size %d holds %d records, more than a 2-byte count",
			ErrInvalidNodeSize, nodeSize, leafMax)
	}

	l := &bt2Layout{
		typ:         typ,
		nodeSize:    uint64(nodeSize),
		recSize:     recSize64,
		addrSize:    bt2Count64(addrSize),
		maxNrecSize: maxNrecSize,
		splitPct:    splitPct,
		mergePct:    mergePct,
	}
	info := bt2NodeInfo{
		maxNrec:    leafMax,
		cumMaxNrec: leafMax,
	}
	info, err := applySplitMerge(info, splitPct, mergePct)
	if err != nil {
		return nil, err
	}
	l.info = []bt2NodeInfo{info}
	return l, nil
}

// applySplitMerge fills the split and merge thresholds of a depth
// (H5B2hdr.c:142-143, :174-175).
func applySplitMerge(info bt2NodeInfo, splitPct, mergePct uint8) (bt2NodeInfo, error) {
	info.splitNrec = info.maxNrec * uint64(splitPct) / 100
	info.mergeNrec = info.maxNrec * uint64(mergePct) / 100
	if info.splitNrec == 0 {
		return info, fmt.Errorf("%w: split percent %d of %d records rounds to zero", ErrInvalidBTreeType, splitPct, info.maxNrec)
	}
	return info, nil
}

// ensureDepth extends the node information to depth d, rejecting a tree
// this deep or a node too small to hold a record at that depth.
func (l *bt2Layout) ensureDepth(d int) error {
	if d < 0 || d > maxBT2TreeDepth {
		return fmt.Errorf("%w: v2 B-tree depth %d is outside 0..%d", utils.ErrCorrupt, d, maxBT2TreeDepth)
	}
	for len(l.info) <= d {
		depth := len(l.info)
		prev := l.info[depth-1]
		ptr := l.pointerSize(depth)
		if l.nodeSize <= bt2NodeOverhead+ptr {
			return fmt.Errorf("%w: node size %d holds no child pointer at depth %d", ErrInvalidNodeSize, l.nodeSize, depth)
		}
		maxNrec := (l.nodeSize - (bt2NodeOverhead + ptr)) / (l.recSize + ptr)
		if maxNrec == 0 {
			return fmt.Errorf("%w: node size %d holds no record at depth %d", ErrInvalidNodeSize, l.nodeSize, depth)
		}
		cum, err := utils.SafeMultiply(maxNrec+1, prev.cumMaxNrec)
		if err == nil {
			cum, err = utils.SafeAdd(cum, maxNrec)
		}
		if err != nil {
			return fmt.Errorf("%w: v2 B-tree depth %d overflows the record count", utils.ErrCorrupt, depth)
		}
		info := bt2NodeInfo{
			maxNrec:        maxNrec,
			cumMaxNrec:     cum,
			cumMaxNrecSize: bt2LimitEncSize(cum),
		}
		if info, err = applySplitMerge(info, l.splitPct, l.mergePct); err != nil {
			return err
		}
		l.info = append(l.info, info)
	}
	return nil
}

// pointerSize is H5B2_INT_POINTER_SIZE of a node at depth d >= 1: the child
// address, its record count and, below depth 1, its subtree record count.
func (l *bt2Layout) pointerSize(d int) uint64 {
	ptr := l.addrSize + bt2Count64(l.maxNrecSize)
	if d > 1 {
		ptr += bt2Count64(l.info[d-1].cumMaxNrecSize)
	}
	return ptr
}

// layout returns the layout for the current header and address size.
func (bt *WritableBTreeV2) layout(addrSize int) (*bt2Layout, error) {
	if addrSize == 0 {
		addrSize = int(bt.addrSize)
	}
	if addrSize == 0 {
		addrSize = 8
	}
	lay, err := newBT2Layout(bt.header.Type, bt.header.NodeSize, addrSize,
		bt.header.SplitPercent, bt.header.MergePercent)
	if err != nil {
		return nil, err
	}
	if err := lay.ensureDepth(int(bt.header.Depth)); err != nil {
		return nil, err
	}
	return lay, nil
}

// ensureRecordName returns the name of rec, resolving and caching it with
// the tree's resolver when needed.
func (bt *WritableBTreeV2) ensureRecordName(rec *IndexRecord) (string, error) {
	if rec.name != "" {
		return rec.name, nil
	}
	if bt.resolve == nil {
		return "", fmt.Errorf("cannot order record with hash 0x%X: no known name and no name resolver", rec.NameHash)
	}
	name, err := bt.resolve(*rec)
	if err != nil {
		return "", fmt.Errorf("resolve name of index record: %w", err)
	}
	rec.name = name
	return name, nil
}

// compareRecords orders a before b as the C compare callbacks of the index
// types do: name records by lookup3 hash then strcmp of the names
// (H5A__dense_btree2_name_compare, H5G__dense_btree2_name_compare), creation
// order records by creation index (H5A__dense_btree2_corder_compare).
func (bt *WritableBTreeV2) compareRecords(a, b *IndexRecord) (int, error) {
	if bt.header.Type == BTreeV2TypeAttrCorderIndex {
		switch {
		case a.CreationOrder < b.CreationOrder:
			return -1, nil
		case a.CreationOrder > b.CreationOrder:
			return 1, nil
		default:
			return 0, nil
		}
	}
	switch {
	case a.NameHash < b.NameHash:
		return -1, nil
	case a.NameHash > b.NameHash:
		return 1, nil
	}
	an, err := bt.ensureRecordName(a)
	if err != nil {
		return 0, err
	}
	bn, err := bt.ensureRecordName(b)
	if err != nil {
		return 0, err
	}
	return compareLinkNames(an, bn), nil
}

// lowerBound returns the first position in recs whose record does not
// compare lower than target, and whether that record equals target.
func (bt *WritableBTreeV2) lowerBound(recs []*IndexRecord, target *IndexRecord) (int, bool, error) {
	lo, hi := 0, len(recs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		c, err := bt.compareRecords(recs[mid], target)
		if err != nil {
			return 0, false, err
		}
		if c < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(recs) {
		c, err := bt.compareRecords(recs[lo], target)
		if err != nil {
			return 0, false, err
		}
		if c == 0 {
			return lo, true, nil
		}
	}
	return lo, false, nil
}

// duplicateRecordError reports a record whose key is already in the index,
// with the wording of InsertNameRecord and InsertCreationOrderRecord.
func duplicateRecordError(rec *IndexRecord) error {
	if rec.name != "" {
		return fmt.Errorf("name %q already in the index", rec.name)
	}
	return fmt.Errorf("creation index %d already in the index", rec.CreationOrder)
}

// checkDuplicate searches the tree for target without changing it: the
// duplicate error, a missing-resolver error on a hash collision, or nil.
func (bt *WritableBTreeV2) checkDuplicate(target *IndexRecord) error {
	node := bt.root
	for node != nil {
		pos, found, err := bt.lowerBound(node.records, target)
		if err != nil {
			return err
		}
		if found {
			return duplicateRecordError(target)
		}
		if node.depth == 0 {
			return nil
		}
		node = node.children[pos]
	}
	return nil
}

// cloneBT2Node returns a structural copy of node: new node values, record
// slices and child pointers, sharing the record pointers. It is how an
// insertion mutates a working copy of the tree without touching the
// committed nodes; a resolved record name cached during the attempt stays on
// the shared record, which is safe because a name does not change.
func cloneBT2Node(n *bt2Node) *bt2Node {
	if n == nil {
		return nil
	}
	c := &bt2Node{
		depth:     n.depth,
		addr:      n.addr,
		addressed: n.addressed,
		allNrec:   n.allNrec,
	}
	if n.records != nil {
		c.records = slices.Clone(n.records)
	}
	if n.children != nil {
		c.children = make([]*bt2Node, len(n.children))
		for i, child := range n.children {
			c.children[i] = cloneBT2Node(child)
		}
	}
	return c
}

// insertTreeRecord inserts rec into the in-memory node tree, splitting and
// redistributing nodes as the C library does: the root is split when full
// (H5B2__split_root), a full child is redistributed (H5B2__redistribute2/3)
// or split (H5B2__split1) on the way down. A duplicate must be rejected with
// checkDuplicate before the call.
//
// The insertion works on a structural clone of the tree and commits it only
// when every step succeeded. A comparison can fail with a missing-resolver
// error only after a redistribution or split (a promoted record whose hash
// equals the target's), possibly several levels below an already changed
// ancestor. On any error the root, every node and child pointer, and the
// header stay exactly as they were; only names resolved on shared records
// may be cached.
func (bt *WritableBTreeV2) insertTreeRecord(rec *IndexRecord) error {
	lay, err := bt.layout(0)
	if err != nil {
		return err
	}
	root := bt.root
	if root == nil {
		root = &bt2Node{depth: 0}
	} else {
		root = cloneBT2Node(root)
	}
	if err := lay.ensureDepth(int(root.depth)); err != nil {
		return err
	}
	if uint64(len(root.records)) == lay.info[root.depth].splitNrec {
		if root, err = bt.splitRoot(lay, root); err != nil {
			return err
		}
	}
	if err := bt.insertIntoNode(lay, root, rec); err != nil {
		return err
	}
	bt.root = root
	bt.syncHeaderFromRoot()
	return nil
}

// insertIntoNode inserts rec below node. It mirrors H5B2__insert_internal
// and H5B2__insert_leaf: before entering a child that holds split_nrec
// records, it redistributes the child with its sibling(s) (up to two
// attempts) or splits it, locates the child again after every structural
// change, and finally descends.
func (bt *WritableBTreeV2) insertIntoNode(lay *bt2Layout, node *bt2Node, rec *IndexRecord) error {
	if node.depth == 0 {
		return bt.insertIntoLeaf(node, rec)
	}
	pos, found, err := bt.lowerBound(node.records, rec)
	if err != nil {
		return err
	}
	if found {
		return duplicateRecordError(rec)
	}
	childIdx := pos
	for retries := 2; ; retries-- {
		child := node.children[childIdx]
		if err := lay.ensureDepth(int(child.depth)); err != nil {
			return err
		}
		if uint64(len(child.records)) != lay.info[child.depth].splitNrec {
			return bt.insertIntoNode(lay, child, rec)
		}
		if err := bt.rebalanceFullChild(lay, node, childIdx, retries > 0); err != nil {
			return err
		}
		// The promoted or moved records change where rec belongs.
		pos, found, err = bt.lowerBound(node.records, rec)
		if err != nil {
			return err
		}
		if found {
			return duplicateRecordError(rec)
		}
		childIdx = pos
	}
}

// insertIntoLeaf inserts rec into a leaf node in key order.
func (bt *WritableBTreeV2) insertIntoLeaf(leaf *bt2Node, rec *IndexRecord) error {
	pos, found, err := bt.lowerBound(leaf.records, rec)
	if err != nil {
		return err
	}
	if found {
		return duplicateRecordError(rec)
	}
	leaf.records = slices.Insert(leaf.records, pos, rec)
	return nil
}

// rebalanceFullChild makes room in the full child childIdx of node before
// rec descends into it: with allowRedistribute and an eligible sibling it
// redistributes records (H5B2__redistribute2/3), otherwise it splits the
// child (H5B2__split1).
func (bt *WritableBTreeV2) rebalanceFullChild(lay *bt2Layout, node *bt2Node, childIdx int, allowRedistribute bool) error {
	splitNrec := lay.info[node.children[childIdx].depth].splitNrec
	lastChild := len(node.records) // children are 0..len(records)
	switch childIdx {
	case 0:
		if allowRedistribute && uint64(len(node.children[1].records)) < splitNrec {
			return bt.redistribute2(lay, node, 0)
		}
		return bt.splitChild(lay, node, 0)
	case lastChild:
		if allowRedistribute && uint64(len(node.children[childIdx-1].records)) < splitNrec {
			return bt.redistribute2(lay, node, childIdx-1)
		}
		return bt.splitChild(lay, node, childIdx)
	default:
		if allowRedistribute && (uint64(len(node.children[childIdx+1].records)) < splitNrec ||
			uint64(len(node.children[childIdx-1].records)) < splitNrec) {
			return bt.redistribute3(lay, node, childIdx)
		}
		return bt.splitChild(lay, node, childIdx)
	}
}

// splitRoot returns a new internal root one level higher whose first child is
// oldRoot and splits the old root (H5B2__split_root, H5B2int.c:331-397). It
// does not change bt.root or the header: the caller commits the returned
// root after the whole insertion succeeds.
func (bt *WritableBTreeV2) splitRoot(lay *bt2Layout, oldRoot *bt2Node) (*bt2Node, error) {
	newDepth := int(oldRoot.depth) + 1
	if err := lay.ensureDepth(newDepth); err != nil {
		return nil, err
	}
	oldInfo := lay.info[oldRoot.depth]
	if oldInfo.splitNrec < 3 {
		return nil, fmt.Errorf("%w: a node of %d bytes holds %d records, too few to split",
			ErrInvalidNodeSize, lay.nodeSize, oldInfo.maxNrec)
	}
	newRoot := &bt2Node{
		depth:    uint16(newDepth), //nolint:gosec // G115: ensureDepth bounds the depth
		children: []*bt2Node{oldRoot},
	}
	if err := bt.splitChild(lay, newRoot, 0); err != nil {
		return nil, err
	}
	return newRoot, nil
}

// splitChild splits the child at idx of parent into two nodes and promotes
// the middle record into parent (H5B2__split1, H5B2int.c:129-318): the old
// child becomes the left node with records [0,mid), the middle record
// (mid = old/2) moves into parent, and a new right node gets records
// (mid,old]. All checks run before the first mutation.
func (bt *WritableBTreeV2) splitChild(lay *bt2Layout, parent *bt2Node, idx int) error {
	if parent.depth == 0 || idx < 0 || idx >= len(parent.children) {
		return fmt.Errorf("%w: invalid child %d of a depth-%d B-tree node", utils.ErrCorrupt, idx, parent.depth)
	}
	if err := lay.ensureDepth(int(parent.depth)); err != nil {
		return err
	}
	if uint64(len(parent.records)) >= lay.info[parent.depth].maxNrec {
		return fmt.Errorf("%w: parent node holds %d records, the most is %d",
			ErrInvalidNodeSize, len(parent.records), lay.info[parent.depth].maxNrec)
	}
	left := parent.children[idx]
	if err := lay.ensureDepth(int(left.depth)); err != nil {
		return err
	}
	oldNrec := len(left.records)
	if oldNrec < 3 {
		return fmt.Errorf("%w: a node of %d bytes cannot split %d records into two non-empty nodes",
			ErrInvalidNodeSize, lay.nodeSize, oldNrec)
	}
	if uint64(oldNrec) > lay.info[left.depth].maxNrec {
		return fmt.Errorf("%w: node holds %d records, the most at depth %d is %d",
			utils.ErrCorrupt, oldNrec, left.depth, lay.info[left.depth].maxNrec)
	}

	mid := oldNrec / 2
	promoted := left.records[mid]
	right := &bt2Node{depth: left.depth}

	leftRecords := append([]*IndexRecord(nil), left.records[:mid]...)
	rightRecords := append([]*IndexRecord(nil), left.records[mid+1:]...)
	var leftChildren, rightChildren []*bt2Node
	if left.depth > 0 {
		oldChildren := left.children
		if len(oldChildren) != oldNrec+1 {
			return fmt.Errorf("%w: internal node holds %d children for %d records",
				utils.ErrCorrupt, len(oldChildren), oldNrec)
		}
		leftChildren = append([]*bt2Node(nil), oldChildren[:mid+1]...)
		rightChildren = append([]*bt2Node(nil), oldChildren[mid+1:]...)
	}
	left.records = leftRecords
	right.records = rightRecords
	if left.depth > 0 {
		left.children = leftChildren
		right.children = rightChildren
	}

	parent.records = slices.Insert(parent.records, idx, promoted)
	parent.children = slices.Insert(parent.children, idx+1, right)
	return nil
}

// redistribute2 balances two child nodes of parent at idx and idx+1 with
// their parent separator record (H5B2__redistribute2, H5B2int.c:409-665).
// The combined in-order records are split at the separator that gives the
// fuller child (the one not being entered) the smaller half, as C does:
// ceil(T/2) records on the left when the left child is smaller, floor(T/2)
// otherwise.
func (bt *WritableBTreeV2) redistribute2(lay *bt2Layout, parent *bt2Node, idx int) error {
	if idx < 0 || idx+1 >= len(parent.children) || idx >= len(parent.records) {
		return fmt.Errorf("%w: redistribute2 of children %d,%d under %d records",
			utils.ErrCorrupt, idx, idx+1, len(parent.records))
	}
	left, right := parent.children[idx], parent.children[idx+1]
	if left.depth != right.depth {
		return fmt.Errorf("%w: redistribute2 children at depths %d and %d", utils.ErrCorrupt, left.depth, right.depth)
	}
	lNrec, rNrec := len(left.records), len(right.records)
	total := lNrec + rNrec
	var newLeft int
	if lNrec < rNrec {
		newLeft = total - total/2
	} else {
		newLeft = total / 2
	}
	newRight := total - newLeft
	if newLeft == 0 || newRight == 0 {
		return fmt.Errorf("%w: redistribute2 would empty a node of %d and %d records", utils.ErrCorrupt, lNrec, rNrec)
	}
	if err := lay.ensureDepth(int(left.depth)); err != nil {
		return err
	}
	maxNrec := lay.info[left.depth].maxNrec
	if bt2Count64(newLeft) > maxNrec || bt2Count64(newRight) > maxNrec {
		return fmt.Errorf("%w: redistribute2 gives %d and %d records, the most is %d",
			utils.ErrCorrupt, newLeft, newRight, maxNrec)
	}

	combined := make([]*IndexRecord, 0, total+1)
	combined = append(combined, left.records...)
	combined = append(combined, parent.records[idx])
	combined = append(combined, right.records...)
	var combinedChildren []*bt2Node
	if left.depth > 0 {
		if len(left.children) != lNrec+1 || len(right.children) != rNrec+1 {
			return fmt.Errorf("%w: redistribute2 child pointers do not match records", utils.ErrCorrupt)
		}
		combinedChildren = make([]*bt2Node, 0, total+2)
		combinedChildren = append(combinedChildren, left.children...)
		combinedChildren = append(combinedChildren, right.children...)
	}

	separator := combined[newLeft]
	left.records = append([]*IndexRecord(nil), combined[:newLeft]...)
	right.records = append([]*IndexRecord(nil), combined[newLeft+1:]...)
	if left.depth > 0 {
		left.children = append([]*bt2Node(nil), combinedChildren[:newLeft+1]...)
		right.children = append([]*bt2Node(nil), combinedChildren[newLeft+1:]...)
	}
	parent.records[idx] = separator
	return nil
}

// redistribute3 balances three child nodes of parent at idx-1, idx, idx+1
// with the two parent separator records (H5B2__redistribute3,
// H5B2int.c:677-1091): the combined in-order records determine how many
// each node receives, then all three are rebuilt from the combined sequence.
func (bt *WritableBTreeV2) redistribute3(lay *bt2Layout, parent *bt2Node, idx int) error {
	if idx <= 0 || idx+1 >= len(parent.children) || idx >= len(parent.records) {
		return fmt.Errorf("%w: redistribute3 of children %d..%d under %d records",
			utils.ErrCorrupt, idx-1, idx+1, len(parent.records))
	}
	left, middle, right := parent.children[idx-1], parent.children[idx], parent.children[idx+1]
	if left.depth != middle.depth || middle.depth != right.depth {
		return fmt.Errorf("%w: redistribute3 children at depths %d, %d and %d",
			utils.ErrCorrupt, left.depth, middle.depth, right.depth)
	}
	lNrec, mNrec, rNrec := len(left.records), len(middle.records), len(right.records)
	newLeft, newMiddle, newRight, err := redistribute3Sizes(lNrec, mNrec, rNrec)
	if err != nil {
		return err
	}
	if err := lay.ensureDepth(int(left.depth)); err != nil {
		return err
	}
	maxNrec := lay.info[left.depth].maxNrec
	if bt2Count64(newLeft) > maxNrec || bt2Count64(newMiddle) > maxNrec || bt2Count64(newRight) > maxNrec {
		return fmt.Errorf("%w: redistribute3 gives %d, %d and %d records, the most is %d",
			utils.ErrCorrupt, newLeft, newMiddle, newRight, maxNrec)
	}
	combined, combinedChildren, err := combineThreeNodes(parent, idx, left, middle, right)
	if err != nil {
		return err
	}

	sep1 := combined[newLeft]
	sep2 := combined[newLeft+1+newMiddle]
	left.records = append([]*IndexRecord(nil), combined[:newLeft]...)
	middle.records = append([]*IndexRecord(nil), combined[newLeft+1:newLeft+1+newMiddle]...)
	right.records = append([]*IndexRecord(nil), combined[newLeft+newMiddle+2:]...)
	if left.depth > 0 {
		left.children = append([]*bt2Node(nil), combinedChildren[:newLeft+1]...)
		middle.children = append([]*bt2Node(nil), combinedChildren[newLeft+1:newLeft+1+newMiddle+1]...)
		right.children = append([]*bt2Node(nil), combinedChildren[newLeft+newMiddle+2:]...)
	}
	parent.records[idx-1] = sep1
	parent.records[idx] = sep2
	return nil
}

// redistribute3Sizes returns how many records each of the three children
// receives, computing the split points as C does (H5B2__redistribute3): the
// middle node gets a third of the total, the left half the rest, the right
// the remainder.
func redistribute3Sizes(lNrec, mNrec, rNrec int) (newLeft, newMiddle, newRight int, err error) {
	total := lNrec + mNrec + rNrec
	newMiddle = total / 3
	newLeft = (total - newMiddle) / 2
	newRight = total - newLeft - newMiddle
	if newLeft == 0 || newMiddle == 0 || newRight == 0 {
		return 0, 0, 0, fmt.Errorf("%w: redistribute3 would empty a node of %d, %d and %d records",
			utils.ErrCorrupt, lNrec, mNrec, rNrec)
	}
	return newLeft, newMiddle, newRight, nil
}

// combineThreeNodes returns the in-order records of three children with
// their two parent separators, and the combined child pointers of an
// internal level.
func combineThreeNodes(parent *bt2Node, idx int, left, middle, right *bt2Node) ([]*IndexRecord, []*bt2Node, error) {
	total := len(left.records) + len(middle.records) + len(right.records)
	combined := make([]*IndexRecord, 0, total+2)
	combined = append(combined, left.records...)
	combined = append(combined, parent.records[idx-1])
	combined = append(combined, middle.records...)
	combined = append(combined, parent.records[idx])
	combined = append(combined, right.records...)
	if left.depth == 0 {
		return combined, []*bt2Node{}, nil
	}
	if len(left.children) != len(left.records)+1 ||
		len(middle.children) != len(middle.records)+1 ||
		len(right.children) != len(right.records)+1 {
		return nil, nil, fmt.Errorf("%w: redistribute3 child pointers do not match records", utils.ErrCorrupt)
	}
	children := make([]*bt2Node, 0, total+3)
	children = append(children, left.children...)
	children = append(children, middle.children...)
	children = append(children, right.children...)
	return combined, children, nil
}

// refreshTotals derives allNrec of every node from the records and children
// and returns the root total.
func refreshTotals(n *bt2Node) uint64 {
	if n == nil {
		return 0
	}
	total := uint64(len(n.records))
	for _, child := range n.children {
		total += refreshTotals(child)
	}
	n.allNrec = total
	return total
}

// syncHeaderFromRoot derives the header counts and depth from the node tree.
func (bt *WritableBTreeV2) syncHeaderFromRoot() {
	if bt.root == nil {
		bt.header.Depth = 0
		bt.header.NumRecordsRoot = 0
		bt.header.TotalRecords = 0
		return
	}
	total := refreshTotals(bt.root)
	bt.header.Depth = bt.root.depth
	bt.header.NumRecordsRoot = uint16(len(bt.root.records)) //nolint:gosec // G115: a node holds at most 65535 records
	bt.header.TotalRecords = total
}

// visitRecords calls fn for every record of the tree in key order, stopping
// at the first error.
func (bt *WritableBTreeV2) visitRecords(fn func(*IndexRecord) error) error {
	if bt.root == nil {
		return nil
	}
	var walk func(n *bt2Node) error
	walk = func(n *bt2Node) error {
		if n.depth == 0 {
			for _, rec := range n.records {
				if err := fn(rec); err != nil {
					return err
				}
			}
			return nil
		}
		for i, child := range n.children {
			if err := walk(child); err != nil {
				return err
			}
			if i < len(n.records) {
				if err := fn(n.records[i]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(bt.root)
}

// recordPointers returns the records of the tree in key order as pointers
// into the nodes.
func (bt *WritableBTreeV2) recordPointers() []*IndexRecord {
	var out []*IndexRecord
	_ = bt.visitRecords(func(rec *IndexRecord) error {
		out = append(out, rec)
		return nil
	})
	return out
}

// encodeNode serializes one node as its full node-size image: signature,
// version, type, records, child pointers for an internal node, checksum over
// the used bytes, rest zero (H5B2cache.c H5B2__cache_leaf_serialize and
// H5B2__cache_int_serialize).
func (bt *WritableBTreeV2) encodeNode(n *bt2Node, lay *bt2Layout, sb *core.Superblock) ([]byte, error) {
	if n.depth > 0 && len(n.children) != len(n.records)+1 {
		return nil, fmt.Errorf("%w: internal node holds %d children for %d records",
			utils.ErrCorrupt, len(n.children), len(n.records))
	}
	if uint64(len(n.records)) > lay.info[n.depth].maxNrec {
		return nil, fmt.Errorf("%w: node at depth %d holds %d records, the most is %d",
			utils.ErrCorrupt, n.depth, len(n.records), lay.info[n.depth].maxNrec)
	}

	buf := make([]byte, lay.nodeSize)
	off := 0
	if n.depth == 0 {
		copy(buf[off:], BTreeV2LeafSignature)
	} else {
		copy(buf[off:], BTreeV2InternalSignature)
	}
	off += 4
	buf[off] = 0 // version
	off++
	buf[off] = lay.typ
	off++

	recSize := bt2IntSize(lay.recSize)
	addrSize := bt2IntSize(lay.addrSize)
	for _, rec := range n.records {
		encodeRecord(buf[off:off+recSize], lay.typ, rec)
		off += recSize
	}

	if n.depth > 0 {
		for _, child := range n.children {
			if !child.addressed {
				return nil, fmt.Errorf("v2 B-tree child node has no file address")
			}
			if uint64(len(child.records)) > lay.info[n.depth-1].maxNrec {
				return nil, fmt.Errorf("%w: child node holds %d records, the most at depth %d is %d",
					utils.ErrCorrupt, len(child.records), n.depth-1, lay.info[n.depth-1].maxNrec)
			}
			writeUint64(buf[off:], child.addr, addrSize, sb.Endianness)
			off += addrSize
			writeUint64(buf[off:], uint64(len(child.records)), lay.maxNrecSize, binary.LittleEndian)
			off += lay.maxNrecSize
			if n.depth > 1 {
				width := lay.info[n.depth-1].cumMaxNrecSize
				writeUint64(buf[off:], child.allNrec, width, binary.LittleEndian)
				off += width
			}
		}
	}

	checksum := core.JenkinsChecksum(buf[:off])
	binary.LittleEndian.PutUint32(buf[off:], checksum)
	return buf, nil
}

// loadFromCoreTree validates a tree read by core.ReadBT2Tree against the
// writer's policies (supported type, record size, node size cap, split and
// merge percentages, layout) and adopts it as the writable tree. Every node
// keeps its file address; an empty leaf our writer left at the header's root
// address is kept so that new records are written at that address.
func (bt *WritableBTreeV2) loadFromCoreTree(tree *core.BT2Tree, r io.ReaderAt, sb *core.Superblock) error {
	lay, err := bt2LayoutForTree(tree, int(sb.OffsetSize))
	if err != nil {
		return err
	}
	root, hasRoot, err := bt2RootFromCore(tree, r, lay)
	if err != nil {
		return err
	}
	if hasRoot {
		if err := checkBT2RootTotals(root, tree, lay); err != nil {
			return err
		}
	}
	bt.adoptLoadedTree(tree, root, sb)
	return nil
}

// bt2LayoutForTree validates the header fields of a tree read from a file
// against the writer's policies (supported type, record size, node size cap,
// split and merge percentages) and returns the layout of its depth.
func bt2LayoutForTree(tree *core.BT2Tree, addrSize int) (*bt2Layout, error) {
	recSize, known := recordSizeOf(tree.Type)
	if !known {
		return nil, fmt.Errorf("%w: got %d, want %d, %d or %d", ErrInvalidBTreeType, tree.Type,
			BTreeV2TypeLinkNameIndex, BTreeV2TypeAttrNameIndex, BTreeV2TypeAttrCorderIndex)
	}
	if int(tree.RrecSize) != recSize {
		return nil, fmt.Errorf("%w: B-tree type %d record size %d, want %d", utils.ErrCorrupt,
			tree.Type, tree.RrecSize, recSize)
	}
	if uint64(tree.NodeSize) > maxBTreeV2NodeSize {
		return nil, fmt.Errorf("%w: B-tree node size %d, more than %d",
			utils.ErrCorrupt, tree.NodeSize, maxBTreeV2NodeSize)
	}
	lay, err := newBT2Layout(tree.Type, tree.NodeSize, addrSize, tree.SplitPercent, tree.MergePercent)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", utils.ErrCorrupt, err)
	}
	if err := lay.ensureDepth(int(tree.Depth)); err != nil {
		return nil, fmt.Errorf("%w: %w", utils.ErrCorrupt, err)
	}
	return lay, nil
}

// bt2RootFromCore converts the root of a tree read from a file and reports
// whether the tree has one. A tree with no records keeps a leaf node at the
// header's root address when it was written by this library.
func bt2RootFromCore(tree *core.BT2Tree, r io.ReaderAt, lay *bt2Layout) (*bt2Node, bool, error) {
	if tree.Root != nil {
		root, err := bt2RootFromCoreNode(tree, lay)
		if err != nil {
			return nil, false, err
		}
		return root, true, nil
	}
	switch {
	case tree.RootAddr == undefinedBTreeV2Addr:
		if tree.Depth != 0 || tree.RootNrec != 0 || tree.TotalRecords != 0 {
			return nil, false, fmt.Errorf("%w: B-tree with no root holds %d records at depth %d",
				utils.ErrCorrupt, tree.TotalRecords, tree.Depth)
		}
		return nil, false, nil
	case tree.TotalRecords == 0 && tree.RootNrec == 0:
		root, err := bt2EmptyRootLeaf(tree, r)
		if err != nil {
			return nil, false, err
		}
		return root, true, nil
	default:
		return nil, false, fmt.Errorf("%w: v2 B-tree root has no records", utils.ErrCorrupt)
	}
}

// bt2RootFromCoreNode validates the root's header fields and converts it.
func bt2RootFromCoreNode(tree *core.BT2Tree, lay *bt2Layout) (*bt2Node, error) {
	root := tree.Root
	if root.Depth != int(tree.Depth) || root.Addr != tree.RootAddr {
		return nil, fmt.Errorf("%w: v2 B-tree root at 0x%X at depth %d, header says 0x%X at depth %d",
			utils.ErrCorrupt, root.Addr, root.Depth, tree.RootAddr, tree.Depth)
	}
	if root.Nrec != int(tree.RootNrec) {
		return nil, fmt.Errorf("%w: v2 B-tree root has %d records, header says %d",
			utils.ErrCorrupt, root.Nrec, tree.RootNrec)
	}
	return convertBT2Node(root, lay)
}

// bt2EmptyRootLeaf returns the empty root leaf of a tree with no records.
// An empty tree written by this library keeps a leaf node at the root
// address; it must lie in the file to be rewritten in place.
func bt2EmptyRootLeaf(tree *core.BT2Tree, r io.ReaderAt) (*bt2Node, error) {
	if tree.Depth != 0 {
		return nil, fmt.Errorf("%w: B-tree root at depth %d holds no records", utils.ErrCorrupt, tree.Depth)
	}
	if size, ok := utils.ReaderSize(r); ok && (tree.RootAddr > size || uint64(tree.NodeSize) > size-tree.RootAddr) {
		return nil, fmt.Errorf("%w: v2 B-tree leaf of %d bytes at 0x%X passes the end of the file at %d",
			utils.ErrCorrupt, tree.NodeSize, tree.RootAddr, size)
	}
	return &bt2Node{depth: 0, addr: tree.RootAddr, addressed: true}, nil
}

// checkBT2RootTotals verifies the root's record count against its depth and
// the tree's total against the header.
func checkBT2RootTotals(root *bt2Node, tree *core.BT2Tree, lay *bt2Layout) error {
	if uint64(len(root.records)) > lay.info[root.depth].maxNrec {
		return fmt.Errorf("%w: v2 B-tree root holds %d records, the most at depth %d is %d",
			utils.ErrCorrupt, len(root.records), root.depth, lay.info[root.depth].maxNrec)
	}
	if got := refreshTotals(root); got != tree.TotalRecords {
		return fmt.Errorf("%w: v2 B-tree holds %d records, its header says %d",
			utils.ErrCorrupt, got, tree.TotalRecords)
	}
	return nil
}

// adoptLoadedTree installs the loaded header and node tree as the writer's
// state.
func (bt *WritableBTreeV2) adoptLoadedTree(tree *core.BT2Tree, root *bt2Node, sb *core.Superblock) {
	bt.header = &BTreeV2Header{
		Signature:      [4]byte{'B', 'T', 'H', 'D'},
		Version:        0,
		Type:           tree.Type,
		NodeSize:       tree.NodeSize,
		RecordSize:     tree.RrecSize,
		Depth:          tree.Depth,
		SplitPercent:   tree.SplitPercent,
		MergePercent:   tree.MergePercent,
		RootNodeAddr:   tree.RootAddr,
		NumRecordsRoot: tree.RootNrec,
		TotalRecords:   tree.TotalRecords,
	}
	bt.nodeSize = tree.NodeSize
	bt.addrSize = sb.OffsetSize
	bt.root = root
}

// convertBT2Node turns a validated core B-tree node into the writer's node,
// decoding each raw record of its type.
func convertBT2Node(src *core.BT2TreeNode, lay *bt2Layout) (*bt2Node, error) {
	if err := lay.ensureDepth(src.Depth); err != nil {
		return nil, fmt.Errorf("%w: %w", utils.ErrCorrupt, err)
	}
	if src.Nrec != len(src.Records) {
		return nil, fmt.Errorf("%w: v2 B-tree node at 0x%X has %d records, listed %d",
			utils.ErrCorrupt, src.Addr, src.Nrec, len(src.Records))
	}
	if bt2Count64(src.Nrec) > lay.info[src.Depth].maxNrec {
		return nil, fmt.Errorf("%w: v2 B-tree node at 0x%X has %d records, the most is %d",
			utils.ErrCorrupt, src.Addr, src.Nrec, lay.info[src.Depth].maxNrec)
	}
	node := &bt2Node{
		depth:     uint16(src.Depth), //nolint:gosec // G115: ensureDepth bounds the depth
		records:   make([]*IndexRecord, src.Nrec),
		addr:      src.Addr,
		addressed: true,
		allNrec:   src.AllNrec,
	}
	for i, raw := range src.Records {
		if len(raw) != bt2IntSize(lay.recSize) {
			return nil, fmt.Errorf("%w: v2 B-tree node at 0x%X record %d has %d bytes, want %d",
				utils.ErrCorrupt, src.Addr, i, len(raw), lay.recSize)
		}
		rec := decodeRecord(raw, lay.typ)
		node.records[i] = &rec
	}
	if src.Depth == 0 {
		return node, nil
	}
	if len(src.Children) != src.Nrec+1 {
		return nil, fmt.Errorf("%w: v2 B-tree internal node at 0x%X has %d children for %d records",
			utils.ErrCorrupt, src.Addr, len(src.Children), src.Nrec)
	}
	node.children = make([]*bt2Node, len(src.Children))
	for i, child := range src.Children {
		converted, err := convertBT2Node(child, lay)
		if err != nil {
			return nil, err
		}
		if converted.depth != node.depth-1 {
			return nil, fmt.Errorf("%w: v2 B-tree child at 0x%X at depth %d under a depth-%d node",
				utils.ErrCorrupt, converted.addr, converted.depth, node.depth)
		}
		node.children[i] = converted
	}
	return node, nil
}
