// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// writeUint64 writes a uint64 value to buffer with specified size and endianness.
// This is a helper function for encoding fields with variable sizes.
func writeUint64(buf []byte, value uint64, size int, endianness binary.ByteOrder) {
	switch size {
	case 1:
		buf[0] = byte(value) //nolint:gosec // G115: variable-size encoding
	case 2:
		endianness.PutUint16(buf, uint16(value)) //nolint:gosec // Safe: size limited to 2 bytes
	case 4:
		endianness.PutUint32(buf, uint32(value)) //nolint:gosec // Safe: size limited to 4 bytes
	case 8:
		endianness.PutUint64(buf, value)
	}
}

// B-tree v2 constants.
const (
	BTreeV2HeaderSignature   = "BTHD" // B-tree v2 header signature
	BTreeV2LeafSignature     = "BTLF" // B-tree v2 leaf node signature
	BTreeV2InternalSignature = "BTIN" // B-tree v2 internal node signature

	// BTreeV2TypeLinkNameIndex indexes the names of dense links
	// (H5B2_GRP_DENSE_NAME_ID, H5B2private.h:46).
	BTreeV2TypeLinkNameIndex = uint8(5)
	// BTreeV2TypeAttrNameIndex indexes the names of dense attributes
	// (H5B2_ATTR_DENSE_NAME_ID, H5B2private.h:50).
	BTreeV2TypeAttrNameIndex = uint8(8)
	// BTreeV2TypeAttrCorderIndex indexes the creation order of dense
	// attributes (H5B2_ATTR_DENSE_CORDER_ID, H5B2private.h:52).
	BTreeV2TypeAttrCorderIndex = uint8(9)

	DefaultBTreeV2NodeSize     = uint32(4096) // 4KB default node size
	DefaultBTreeV2SplitPercent = uint8(100)   // Split at 100% full
	DefaultBTreeV2MergePercent = uint8(40)    // Merge at 40% full

	// CreationOrderUntracked is the "bogus" creation index the C library
	// gives an attribute of an object that does not track creation order:
	// H5O_MAX_CRT_ORDER_IDX (H5Opkg.h:33; H5Oattribute.c:293, 307).
	CreationOrderUntracked = uint32(65535)

	// AttrRecordFlagShared marks a record of an attribute index whose heap
	// ID points into the shared message heap, not the object's fractal heap
	// (H5O_MSG_FLAG_SHARED, H5Oprivate.h:74; H5Abtree2.c:225-268).
	AttrRecordFlagShared = uint8(0x02)
)

// Record layouts of the index types.
const (
	// linkHeapIDLen is H5G_DENSE_FHEAP_ID_LEN (H5Gpkg.h:40).
	linkHeapIDLen = 7
	// attrHeapIDLen is H5O_FHEAP_ID_LEN (H5Oprivate.h:64).
	attrHeapIDLen = 8

	// linkNameRecordSize: hash(4), heap id(7) (H5Gbtree2.c
	// H5G__dense_btree2_name_encode).
	linkNameRecordSize = 4 + linkHeapIDLen
	// attrNameRecordSize: heap id(8), flags(1), creation order(4), hash(4)
	// (H5Abtree2.c:312-326; H5Adense.c:217).
	attrNameRecordSize = attrHeapIDLen + 1 + 4 + 4
	// attrCorderRecordSize: heap id(8), flags(1), creation order(4)
	// (H5Abtree2.c:449-462; H5Adense.c:234).
	attrCorderRecordSize = attrHeapIDLen + 1 + 4

	// leafOverhead: signature(4), version(1), type(1), checksum(4)
	// (H5B2cache.c H5B2__cache_leaf_serialize).
	leafOverhead = 4 + 1 + 1 + 4
)

// B-tree v2 error definitions.
var (
	ErrBTreeNodeFull    = errors.New("b-tree node is full")
	ErrInvalidBTreeType = errors.New("invalid b-tree type")
	ErrInvalidNodeSize  = errors.New("invalid node size")
)

// recordSizeOf returns the record size of an index type this package writes.
func recordSizeOf(typ uint8) (int, bool) {
	switch typ {
	case BTreeV2TypeLinkNameIndex:
		return linkNameRecordSize, true
	case BTreeV2TypeAttrNameIndex:
		return attrNameRecordSize, true
	case BTreeV2TypeAttrCorderIndex:
		return attrCorderRecordSize, true
	default:
		return 0, false
	}
}

// BTreeV2Header represents B-tree v2 header structure.
//
// Format (from H5B2hdr.c and HDF5 Format Spec III.A.2):
//   - Signature: "BTHD" (4 bytes)
//   - Version: 0 (1 byte)
//   - Type: 5, 8 or 9 (1 byte)
//   - Node Size: 4 bytes
//   - Record Size: 2 bytes
//   - Depth: 0 for single leaf (2 bytes)
//   - Split Percent: 100 (1 byte)
//   - Merge Percent: 40 (1 byte)
//   - Root Node Address: offsetSize bytes
//   - Number of Records in Root: 2 bytes
//   - Total Records: 8 bytes
//   - Checksum: lookup3 (4 bytes)
//
// Reference:
//   - HDF5 Format Spec: Section III.A.2 (B-tree v2)
//   - C Library: H5B2hdr.c - H5B2_hdr_t structure
//   - Serialization: H5B2cache.c - H5B2__hdr_serialize()
type BTreeV2Header struct {
	Signature      [4]byte // "BTHD"
	Version        uint8   // 0
	Type           uint8   // index type (5, 8 or 9)
	NodeSize       uint32  // Node size in bytes
	RecordSize     uint16  // Size of one record of Type
	Depth          uint16  // Tree depth (0 for MVP single leaf)
	SplitPercent   uint8   // 100
	MergePercent   uint8   // 40
	RootNodeAddr   uint64  // Address of root (leaf) node
	NumRecordsRoot uint16  // Number of records in root node
	TotalRecords   uint64  // Total records in tree
}

// BTreeV2LeafNode represents B-tree v2 leaf node structure.
//
// Format (from H5B2leaf.c and HDF5 Format Spec III.A.2):
//   - Signature: "BTLF" (4 bytes)
//   - Version: 0 (1 byte)
//   - Type: same as the header (1 byte)
//   - Records: array of records of the header's record size
//   - Checksum: lookup3 (4 bytes)
//
// Reference:
//   - HDF5 Format Spec: Section III.A.2 (B-tree v2)
//   - C Library: H5B2leaf.c - H5B2_leaf_t structure
//   - Serialization: H5B2cache.c - H5B2__leaf_serialize()
type BTreeV2LeafNode struct {
	Signature [4]byte       // "BTLF"
	Version   uint8         // 0
	Type      uint8         // same as the header
	Records   []IndexRecord // records, in index order
}

// IndexRecord is one record of a link name, attribute name or attribute
// creation order index.
//
// Which fields are stored depends on the index type:
//   - type 5 (H5Gbtree2.c H5G__dense_btree2_name_encode): NameHash and the
//     first 7 bytes of HeapID;
//   - type 8 (H5Abtree2.c H5A__dense_btree2_name_encode): HeapID, Flags,
//     CreationOrder, NameHash;
//   - type 9 (H5Abtree2.c H5A__dense_btree2_corder_encode): HeapID, Flags,
//     CreationOrder.
//
// The heap ID points to the link or attribute message in the fractal heap.
type IndexRecord struct {
	NameHash      uint32  // lookup3 of the name (types 5 and 8)
	HeapID        [8]byte // fractal heap ID; type 5 stores the first 7 bytes
	Flags         uint8   // message flags, H5O_MSG_FLAG_SHARED (types 8 and 9)
	CreationOrder uint32  // creation index (types 8 and 9)

	// name is the name the record was inserted or resolved with; empty for
	// a record read from a file and not yet resolved.
	name string
}

// NameResolver returns the name of the object a record of a name index
// points at: the link or attribute name stored in the fractal heap. The
// C library compares records with equal hashes by that name
// (H5A__dense_btree2_name_compare, H5Abtree2.c:225-268;
// H5G__dense_btree2_name_compare).
type NameResolver func(rec IndexRecord) (string, error)

// WritableBTreeV2 manages B-tree v2 construction for link name, attribute
// name and attribute creation order indexes.
//
// The node tree is the single source of truth: leaves and internal nodes of
// the layout the header describes (H5B2hdr.c), with per-node record and
// subtree counts derived from the tree. Insertion follows the C library:
// the root is split when full (H5B2__split_root), a full child is
// redistributed with its siblings (H5B2__redistribute2/3) or split
// (H5B2__split1) with the child located again after every structural change
// (H5B2__insert_internal). Records are pointers into the nodes, so name
// resolution and heap ID updates act on the canonical records.
type WritableBTreeV2 struct {
	header   *BTreeV2Header
	root     *bt2Node // nil for a tree loaded with an undefined root
	nodeSize uint32

	// resolve names records read from a file whose name is not known yet.
	resolve NameResolver

	// addrSize is the address size the node layout uses: the superblock's
	// offset size for a loaded tree, 8 (the largest HDF5 address size, hence
	// the tightest node capacities) for a new tree.
	addrSize uint8

	// loadedHeaderAddress is the address of the header read by LoadFromFile;
	// WriteAt rewrites the header there. Node addresses live on the nodes.
	loadedHeaderAddress uint64

	// lazyMu guards lazyState (the pointer and everything it points to). The
	// rest of the tree belongs to the caller's goroutine, as everywhere in
	// this package; the lazy state alone is shared with the incremental
	// rebalancer's goroutine, which drains its underflow queue in the
	// background. Lock order: lazyMu before IncrementalRebalancer.mu.
	lazyMu sync.Mutex

	// Lazy rebalancing state (nil if disabled). Guarded by lazyMu.
	lazyState *LazyRebalancingState

	// Incremental rebalancing state (nil if disabled)
	incrementalRebalancer *IncrementalRebalancer
}

// NewWritableBTreeV2 creates a new B-tree v2 for link name indexing (type 5).
//
// Parameters:
//   - nodeSize: size of the B-tree node in bytes (typically 4096)
//
// Returns:
//   - *WritableBTreeV2: B-tree structure ready for record insertion
func NewWritableBTreeV2(nodeSize uint32) *WritableBTreeV2 {
	return newWritableBTreeV2(nodeSize, BTreeV2TypeLinkNameIndex)
}

// NewAttributeNameIndex creates the name index of dense attribute storage
// (type 8), as H5A__dense_create does (H5Adense.c:211-225).
func NewAttributeNameIndex(nodeSize uint32) *WritableBTreeV2 {
	return newWritableBTreeV2(nodeSize, BTreeV2TypeAttrNameIndex)
}

// NewAttributeCreationOrderIndex creates the creation order index of dense
// attribute storage (type 9), which H5A__dense_create adds when the object
// indexes attribute creation order (H5Adense.c:227-241).
func NewAttributeCreationOrderIndex(nodeSize uint32) *WritableBTreeV2 {
	return newWritableBTreeV2(nodeSize, BTreeV2TypeAttrCorderIndex)
}

func newWritableBTreeV2(nodeSize uint32, typ uint8) *WritableBTreeV2 {
	if nodeSize == 0 {
		nodeSize = DefaultBTreeV2NodeSize
	}
	recSize, _ := recordSizeOf(typ)

	return &WritableBTreeV2{
		header: &BTreeV2Header{
			Signature:      [4]byte{'B', 'T', 'H', 'D'},
			Version:        0,
			Type:           typ,
			NodeSize:       nodeSize,
			RecordSize:     uint16(recSize), //nolint:gosec // G115: at most 17
			Depth:          0,               // Single leaf
			SplitPercent:   DefaultBTreeV2SplitPercent,
			MergePercent:   DefaultBTreeV2MergePercent,
			RootNodeAddr:   0, // Set when writing
			NumRecordsRoot: 0,
			TotalRecords:   0,
		},
		root:     &bt2Node{depth: 0},
		nodeSize: nodeSize,
		addrSize: 8,
	}
}

// Type returns the index type of the tree (5, 8 or 9).
func (bt *WritableBTreeV2) Type() uint8 {
	return bt.header.Type
}

// Depth returns the depth of the tree: 0 for a single leaf, 1 or more when
// the root is an internal node. A loaded tree reports its header's depth.
func (bt *WritableBTreeV2) Depth() uint16 {
	return bt.header.Depth
}

// NeedsSplitForInsert reports whether inserting one more record would grow
// the tree: split a full root leaf, or insert into a multi-level tree where a
// node may split or redistribute. Production dense link storage uses it to
// keep its single-leaf contract until multi-level link indexes are enabled
// (TASK-133).
func (bt *WritableBTreeV2) NeedsSplitForInsert() bool {
	if bt.root == nil {
		return false
	}
	if bt.root.depth > 0 {
		return true
	}
	lay, err := bt.layout(0)
	if err != nil {
		return true
	}
	if err := lay.ensureDepth(int(bt.root.depth)); err != nil {
		return true
	}
	return uint64(len(bt.root.records)) >= lay.info[bt.root.depth].splitNrec
}

// SetNameResolver sets how the names of records read from a file are found.
// Name lookups and inserts need it to tell apart records whose names have
// equal hashes, and MigrateToAttributeNameIndex needs it to rehash.
func (bt *WritableBTreeV2) SetNameResolver(resolve NameResolver) {
	bt.resolve = resolve
}

// isNameIndex reports whether records are keyed by name (types 5 and 8).
func (bt *WritableBTreeV2) isNameIndex() bool {
	return bt.header.Type == BTreeV2TypeLinkNameIndex || bt.header.Type == BTreeV2TypeAttrNameIndex
}

// InsertRecord adds a name record to a link name (type 5) or attribute name
// (type 8) index. An attribute record gets flags 0 and the creation index
// of an object that does not track creation order.
//
// Parameters:
//   - name: link or attribute name (hashed with lookup3)
//   - heapID: 8-byte fractal heap object ID, little-endian
//
// Returns:
//   - error if node is full, the name exists or insertion fails
func (bt *WritableBTreeV2) InsertRecord(name string, heapID uint64) error {
	var id [8]byte
	binary.LittleEndian.PutUint64(id[:], heapID)
	return bt.InsertNameRecord(name, id, 0, CreationOrderUntracked)
}

// InsertNameRecord adds a record to a name index (type 5 or 8), ordered as
// the C library orders it: by hash, then by name (strcmp) for equal hashes
// (H5A__dense_btree2_name_compare). A type-5 record keeps the first 7 bytes
// of heapID; flags and corder are stored by type 8 only.
func (bt *WritableBTreeV2) InsertNameRecord(name string, heapID [8]byte, flags uint8, corder uint32) error {
	if !bt.isNameIndex() {
		return fmt.Errorf("%w: name record in index type %d", ErrInvalidBTreeType, bt.header.Type)
	}
	if bt.header.Type == BTreeV2TypeLinkNameIndex {
		heapID[linkHeapIDLen] = 0
		flags, corder = 0, 0
	}

	record := &IndexRecord{
		NameHash:      jenkinsHash(name),
		HeapID:        heapID,
		Flags:         flags,
		CreationOrder: corder,
		name:          name,
	}

	// Reject a duplicate or an ordering error (a colliding hash without a
	// name resolver) before the tree changes.
	if err := bt.checkDuplicate(record); err != nil {
		return err
	}
	return bt.insertTreeRecord(record)
}

// InsertCreationOrderRecord adds a record to an attribute creation order
// index (type 9), ordered by creation index
// (H5A__dense_btree2_corder_compare, H5Abtree2.c).
func (bt *WritableBTreeV2) InsertCreationOrderRecord(heapID [8]byte, flags uint8, corder uint32) error {
	if bt.header.Type != BTreeV2TypeAttrCorderIndex {
		return fmt.Errorf("%w: creation order record in index type %d", ErrInvalidBTreeType, bt.header.Type)
	}

	record := &IndexRecord{HeapID: heapID, Flags: flags, CreationOrder: corder}
	if err := bt.checkDuplicate(record); err != nil {
		return err
	}
	return bt.insertTreeRecord(record)
}

// resolveRecordName returns the name of rec, resolving and caching it when
// it is not known yet. ok is false when it is unknown and no resolver is set.
func (bt *WritableBTreeV2) resolveRecordName(rec *IndexRecord) (name string, ok bool, err error) {
	if rec.name != "" {
		return rec.name, true, nil
	}
	if bt.resolve == nil {
		return "", false, nil
	}
	name, err = bt.resolve(*rec)
	if err != nil {
		return "", false, fmt.Errorf("resolve name of index record: %w", err)
	}
	rec.name = name
	return name, true, nil
}

// findByName returns the record of name in a name index and whether it was
// found.
//
// Records with an equal hash are told apart by name. A record read from a
// file without a resolver is matched by hash alone when it is the only one
// with that hash (the behavior before name resolution existed); with
// several such records the name is ambiguous and is not found.
func (bt *WritableBTreeV2) findByName(name string) (*IndexRecord, bool, error) {
	if !bt.isNameIndex() {
		return nil, false, fmt.Errorf("%w: name lookup in index type %d", ErrInvalidBTreeType, bt.header.Type)
	}
	ptrs := bt.recordPointers()
	hash := jenkinsHash(name)
	start := sort.Search(len(ptrs), func(i int) bool { return ptrs[i].NameHash >= hash })

	// The records are in hash order, but a tree loaded from a file may not
	// be; fall back to a scan for hash-unsorted legacy data.
	candidates := make([]*IndexRecord, 0, 1)
	for i := start; i < len(ptrs) && ptrs[i].NameHash == hash; i++ {
		candidates = append(candidates, ptrs[i])
	}
	if len(candidates) == 0 {
		for _, rec := range ptrs {
			if rec.NameHash == hash {
				candidates = append(candidates, rec)
			}
		}
	}

	var unknown *IndexRecord
	unknownCount := 0
	for _, rec := range candidates {
		other, ok, err := bt.resolveRecordName(rec)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			unknown = rec
			unknownCount++
			continue
		}
		if other == name {
			return rec, true, nil
		}
	}
	if unknownCount == 1 {
		return unknown, true, nil
	}
	return nil, false, nil
}

// HasKey checks if a name exists in a name index.
func (bt *WritableBTreeV2) HasKey(name string) bool {
	_, found, err := bt.findByName(name)
	return err == nil && found
}

// FindRecord returns the record of name in a name index.
func (bt *WritableBTreeV2) FindRecord(name string) (IndexRecord, bool, error) {
	rec, found, err := bt.findByName(name)
	if err != nil || !found {
		return IndexRecord{}, false, err
	}
	return *rec, true, nil
}

// SearchRecord searches for a record by name and returns its 8-byte heap ID.
//
// Reference: H5Adense.c - H5A__dense_write() searches B-tree by name.
func (bt *WritableBTreeV2) SearchRecord(name string) ([]byte, bool) {
	rec, found, err := bt.findByName(name)
	if err != nil || !found {
		return nil, false
	}
	heapID := make([]byte, 8)
	copy(heapID, rec.HeapID[:])
	return heapID, true
}

// UpdateRecord updates the heap ID of the record of name.
//
// Reference: H5Adense.c - H5A__dense_write() updates B-tree when size changes.
func (bt *WritableBTreeV2) UpdateRecord(name string, newHeapID uint64) error {
	rec, found, err := bt.findByName(name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("record not found for name: %s", name)
	}

	binary.LittleEndian.PutUint64(rec.HeapID[:], newHeapID)
	if bt.header.Type == BTreeV2TypeLinkNameIndex {
		rec.HeapID[linkHeapIDLen] = 0
	}
	return nil
}

// UpdateCreationOrderRecord sets the heap ID of the record of corder in a
// creation order index (type 9).
func (bt *WritableBTreeV2) UpdateCreationOrderRecord(corder uint32, heapID [8]byte) error {
	rec, err := bt.findByCreationOrder(corder)
	if err != nil {
		return err
	}
	rec.HeapID = heapID
	return nil
}

// DeleteCreationOrderRecord removes the record of corder from a creation
// order index (type 9). Deleting from a multi-level tree is refused with
// utils.ErrNotSupported before anything changes.
func (bt *WritableBTreeV2) DeleteCreationOrderRecord(corder uint32) error {
	if bt.root != nil && bt.root.depth > 0 {
		return fmt.Errorf("%w: deleting from a multi-level B-tree", utils.ErrNotSupported)
	}
	rec, err := bt.findByCreationOrder(corder)
	if err != nil {
		return err
	}
	return bt.deleteLeafRecord(rec)
}

func (bt *WritableBTreeV2) findByCreationOrder(corder uint32) (*IndexRecord, error) {
	if bt.header.Type != BTreeV2TypeAttrCorderIndex {
		return nil, fmt.Errorf("%w: creation order lookup in index type %d", ErrInvalidBTreeType, bt.header.Type)
	}
	for _, rec := range bt.recordPointers() {
		if rec.CreationOrder == corder {
			return rec, nil
		}
	}
	return nil, fmt.Errorf("creation index %d not in the index", corder)
}

// deleteLeafRecord removes target from a single-leaf tree (depth 0). A
// multi-level tree is refused with utils.ErrNotSupported before any change:
// deleting there needs the merge and redistribution logic of
// H5B2__remove_internal/H5B2__remove_leaf.
func (bt *WritableBTreeV2) deleteLeafRecord(target *IndexRecord) error {
	if bt.root == nil || bt.root.depth > 0 {
		return fmt.Errorf("%w: deleting from a multi-level B-tree", utils.ErrNotSupported)
	}
	for i, rec := range bt.root.records {
		if rec == target {
			bt.root.records = slices.Delete(bt.root.records, i, i+1)
			bt.syncHeaderFromRoot()
			return nil
		}
	}
	return fmt.Errorf("%w: record to delete is not in the leaf", utils.ErrCorrupt)
}

// MigrateToAttributeNameIndex turns an attribute name index that v0.14.2
// and earlier wrote as a link name index (type 5: hash and a 7-byte heap
// ID) into the attribute name index the C library expects (type 8,
// H5Adense.c:211-225). The heap IDs of that writer are at most 6 bytes long
// (fractalheap_write.go: flags, 2-byte offset, 3-byte length), so the
// eighth byte is zero. The records get flags 0 and the untracked creation
// index; their hashes are recomputed from the names (the old hash differed
// from lookup3 for names whose length is a multiple of 12) and they are
// sorted again. The resolver must be set.
func (bt *WritableBTreeV2) MigrateToAttributeNameIndex() error {
	if bt.header.Type != BTreeV2TypeLinkNameIndex {
		return fmt.Errorf("%w: migrate index type %d", ErrInvalidBTreeType, bt.header.Type)
	}
	if bt.resolve == nil {
		return errors.New("migrate attribute name index: no name resolver")
	}
	if bt.root != nil && bt.root.depth != 0 {
		return fmt.Errorf("%w: migrating an attribute name index of depth %d", utils.ErrNotSupported, bt.root.depth)
	}
	oldRecords := bt.recordPointers()
	maxRecords := int((bt.nodeSize - leafOverhead) / attrNameRecordSize)
	if len(oldRecords) > maxRecords {
		return fmt.Errorf("%w: %d attribute records do not fit a %d-byte node as type 8",
			ErrBTreeNodeFull, len(oldRecords), bt.nodeSize)
	}

	migrated := make([]*IndexRecord, len(oldRecords))
	for i, old := range oldRecords {
		name, _, err := bt.resolveRecordName(old)
		if err != nil {
			return err
		}
		rec := *old
		rec.HeapID[linkHeapIDLen] = 0
		rec.Flags = 0
		rec.CreationOrder = CreationOrderUntracked
		rec.NameHash = jenkinsHash(name)
		rec.name = name
		migrated[i] = &rec
	}
	sort.SliceStable(migrated, func(a, b int) bool {
		if migrated[a].NameHash != migrated[b].NameHash {
			return migrated[a].NameHash < migrated[b].NameHash
		}
		return migrated[a].name < migrated[b].name
	})
	for i := 1; i < len(migrated); i++ {
		if migrated[i].NameHash == migrated[i-1].NameHash && migrated[i].name == migrated[i-1].name {
			return fmt.Errorf("%w: attribute %q indexed twice", utils.ErrCorrupt, migrated[i].name)
		}
	}

	oldRoot := bt.root
	newRoot := &bt2Node{depth: 0, records: migrated}
	if oldRoot != nil {
		// The old leaf was allocated with the full node size, so the larger
		// type-8 records are written in place at its address.
		newRoot.addr = oldRoot.addr
		newRoot.addressed = oldRoot.addressed
	}
	bt.header.Type = BTreeV2TypeAttrNameIndex
	bt.header.RecordSize = attrNameRecordSize
	bt.root = newRoot
	bt.syncHeaderFromRoot()
	return nil
}

// DeleteRecord removes a record from the B-tree by name.
//
// Deprecated: Use DeleteRecordWithRebalancing for production-quality deletion.
// This method is kept for backward compatibility only.
//
// Reference: H5B2.c - H5B2_remove(), H5Adelete.c - attribute deletion.
func (bt *WritableBTreeV2) DeleteRecord(name string) error {
	// Delegate to rebalancing version (which handles MVP correctly)
	return bt.DeleteRecordWithRebalancing(name)
}

// readUint64 reads a uint64 value from buffer with specified size and endianness.
// This is the counterpart to writeUint64 for decoding.
func readUint64(buf []byte, size int, endianness binary.ByteOrder) uint64 {
	switch size {
	case 1:
		return uint64(buf[0])
	case 2:
		return uint64(endianness.Uint16(buf[:2]))
	case 4:
		return uint64(endianness.Uint32(buf[:4]))
	case 8:
		return endianness.Uint64(buf[:8])
	default:
		return 0
	}
}

// WriteToFile writes B-tree v2 to file and returns header address.
//
// Every node of the tree is allocated at its full node size and written with
// its children first, the root last, and then the header is allocated and
// written after the tree. Nodes that a loaded tree already had get fresh
// addresses: WriteToFile writes a new copy of the tree.
//
// Returns:
//   - uint64: header address (store this in Link Info Message)
//   - error if write fails
func (bt *WritableBTreeV2) WriteToFile(writer Writer, allocator Allocator, sb *core.Superblock) (uint64, error) {
	if writer == nil || allocator == nil || sb == nil {
		return 0, errors.New("writer, allocator, or superblock is nil")
	}
	if bt.root == nil {
		bt.root = &bt2Node{depth: 0}
	}
	lay, err := bt.layout(int(sb.OffsetSize))
	if err != nil {
		return 0, fmt.Errorf("failed to compute B-tree node layout: %w", err)
	}
	if err := lay.ensureDepth(int(bt.root.depth)); err != nil {
		return 0, fmt.Errorf("failed to compute B-tree node layout: %w", err)
	}
	bt.syncHeaderFromRoot()

	// Allocate, encode, then write the nodes children first (a single leaf
	// goes first, as before), the header last.
	nodes := bt2NodesPostOrder(bt.root)
	if err := bt.allocateBT2Nodes(nodes, allocator); err != nil {
		return 0, err
	}
	bt.header.RootNodeAddr = bt.root.addr
	images, err := bt.encodeBT2Nodes(lay, sb, nodes)
	if err != nil {
		return 0, err
	}
	if err := bt.writeBT2Nodes(writer, nodes, images); err != nil {
		return 0, err
	}

	headerSize := bt.calculateHeaderSize(sb)
	headerAddr, err := allocator.Allocate(headerSize)
	if err != nil {
		return 0, fmt.Errorf("failed to allocate header: %w", err)
	}
	headerData, err := bt.encodeHeader(sb)
	if err != nil {
		return 0, fmt.Errorf("failed to encode header: %w", err)
	}
	if err := writer.WriteAtAddress(headerData, headerAddr); err != nil {
		return 0, fmt.Errorf("failed to write header: %w", err)
	}
	return headerAddr, nil
}

// WriteAt writes B-tree v2 in place at the addresses where its nodes were
// loaded (WriteAt(writer, allocator, sb), the parameter order of
// WriteToFile). Nodes created by splits since the load have no address yet
// and are allocated from allocator at their full node size; existing nodes
// are rewritten at their addresses. All new nodes are allocated and every
// node image is encoded before the first byte is written; new nodes are
// written first, the existing nodes after them, and the header last, so a
// failure never publishes a header that points at unwritten nodes.
//
// Returns:
//   - error: if write fails or B-tree was not loaded from file
func (bt *WritableBTreeV2) WriteAt(writer Writer, allocator Allocator, sb *core.Superblock) error {
	if writer == nil || sb == nil || allocator == nil {
		return errors.New("writer, superblock, or allocator is nil")
	}
	if bt.loadedHeaderAddress == 0 {
		return errors.New("cannot use WriteAt: B-tree not loaded from file (use WriteToFile for new B-trees)")
	}
	lay, err := bt.layout(int(sb.OffsetSize))
	if err != nil {
		return fmt.Errorf("failed to compute B-tree node layout: %w", err)
	}
	bt.syncHeaderFromRoot()

	newNodes, existingNodes := bt2SplitUnaddressed(bt.root)
	if err := bt.allocateBT2Nodes(newNodes, allocator); err != nil {
		return err
	}
	if bt.root != nil {
		bt.header.RootNodeAddr = bt.root.addr
	}
	// Encode every node before the first write; new nodes go first, the
	// existing nodes after them, the header last.
	nodes := make([]*bt2Node, 0, len(newNodes)+len(existingNodes))
	nodes = append(nodes, newNodes...)
	nodes = append(nodes, existingNodes...)
	images, err := bt.encodeBT2Nodes(lay, sb, nodes)
	if err != nil {
		return err
	}
	if err := bt.writeBT2Nodes(writer, nodes, images); err != nil {
		return err
	}

	headerData, err := bt.encodeHeader(sb)
	if err != nil {
		return fmt.Errorf("failed to encode header: %w", err)
	}
	if err := writer.WriteAtAddress(headerData, bt.loadedHeaderAddress); err != nil {
		return fmt.Errorf("failed to write header at 0x%X: %w", bt.loadedHeaderAddress, err)
	}
	return nil
}

// bt2SplitUnaddressed splits the post-order node list of root into the nodes
// that have no file address yet (created by splits since the load) and those
// that already have one.
func bt2SplitUnaddressed(root *bt2Node) (newNodes, existingNodes []*bt2Node) {
	if root == nil {
		return nil, nil
	}
	for _, n := range bt2NodesPostOrder(root) {
		if n.addressed {
			existingNodes = append(existingNodes, n)
		} else {
			newNodes = append(newNodes, n)
		}
	}
	return newNodes, existingNodes
}

// allocateBT2Nodes allocates a file address for every node at the tree's
// full node size and marks it addressed.
func (bt *WritableBTreeV2) allocateBT2Nodes(nodes []*bt2Node, allocator Allocator) error {
	for _, n := range nodes {
		addr, err := allocator.Allocate(uint64(bt.nodeSize))
		if err != nil {
			return fmt.Errorf("failed to allocate B-tree node: %w", err)
		}
		n.addr = addr
		n.addressed = true
	}
	return nil
}

// encodeBT2Nodes encodes the image of every node, in order.
func (bt *WritableBTreeV2) encodeBT2Nodes(lay *bt2Layout, sb *core.Superblock, nodes []*bt2Node) ([][]byte, error) {
	images := make([][]byte, len(nodes))
	for i, n := range nodes {
		img, err := bt.encodeNode(n, lay, sb)
		if err != nil {
			return nil, fmt.Errorf("failed to encode B-tree node: %w", err)
		}
		images[i] = img
	}
	return images, nil
}

// writeBT2Nodes writes the image of every node at its address, in order.
func (bt *WritableBTreeV2) writeBT2Nodes(writer Writer, nodes []*bt2Node, images [][]byte) error {
	for i, n := range nodes {
		if err := writer.WriteAtAddress(images[i], n.addr); err != nil {
			return fmt.Errorf("failed to write B-tree node at 0x%X: %w", n.addr, err)
		}
	}
	return nil
}

// bt2NodesPostOrder returns the nodes below root children-first, the root
// last: an internal node image carries the addresses of its children.
func bt2NodesPostOrder(root *bt2Node) []*bt2Node {
	var out []*bt2Node
	var walk func(n *bt2Node)
	walk = func(n *bt2Node) {
		for _, child := range n.children {
			walk(child)
		}
		out = append(out, n)
	}
	walk(root)
	return out
}

// encodeHeader encodes B-tree v2 header for writing.
//
// Format (from H5B2cache.c - H5B2__hdr_serialize): see BTreeV2Header.
//
//nolint:unparam // error reserved for future validation/compression features
func (bt *WritableBTreeV2) encodeHeader(sb *core.Superblock) ([]byte, error) {
	size := bt.calculateHeaderSize(sb)
	buf := make([]byte, size)
	offset := 0

	// Signature (4 bytes)
	copy(buf[offset:], bt.header.Signature[:])
	offset += 4

	// Version (1 byte)
	buf[offset] = bt.header.Version
	offset++

	// Type (1 byte)
	buf[offset] = bt.header.Type
	offset++

	// Node Size (4 bytes)
	binary.LittleEndian.PutUint32(buf[offset:], bt.header.NodeSize)
	offset += 4

	// Record Size (2 bytes)
	binary.LittleEndian.PutUint16(buf[offset:], bt.header.RecordSize)
	offset += 2

	// Depth (2 bytes)
	binary.LittleEndian.PutUint16(buf[offset:], bt.header.Depth)
	offset += 2

	// Split Percent (1 byte)
	buf[offset] = bt.header.SplitPercent
	offset++

	// Merge Percent (1 byte)
	buf[offset] = bt.header.MergePercent
	offset++

	// Root Node Address (offsetSize bytes)
	writeUint64(buf[offset:], bt.header.RootNodeAddr, int(sb.OffsetSize), sb.Endianness)
	offset += int(sb.OffsetSize)

	// Number of Records in Root (2 bytes)
	binary.LittleEndian.PutUint16(buf[offset:], bt.header.NumRecordsRoot)
	offset += 2

	// Total Records (superblock length size, H5F_ENCODE_LENGTH)
	lengthSize := headerLengthSize(sb)
	writeUint64(buf[offset:], bt.header.TotalRecords, lengthSize, binary.LittleEndian)
	offset += lengthSize

	// Checksum (Jenkins lookup3, 4 bytes)
	checksum := core.JenkinsChecksum(buf[:offset])
	binary.LittleEndian.PutUint32(buf[offset:], checksum)

	return buf, nil
}

// headerLengthSize is the size of the total-records field of a B-tree v2
// header: the superblock's length size (H5B2cache.c:386 H5F_ENCODE_LENGTH);
// 8 when a test superblock leaves it unset.
func headerLengthSize(sb *core.Superblock) int {
	if sb.LengthSize == 0 {
		return 8
	}
	return int(sb.LengthSize)
}

// encodeRecord encodes rec in the layout of index type typ into buf.
func encodeRecord(buf []byte, typ uint8, rec *IndexRecord) {
	switch typ {
	case BTreeV2TypeLinkNameIndex:
		// H5Gbtree2.c H5G__dense_btree2_name_encode: hash, 7-byte id.
		binary.LittleEndian.PutUint32(buf, rec.NameHash)
		copy(buf[4:], rec.HeapID[:linkHeapIDLen])
	case BTreeV2TypeAttrNameIndex:
		// H5Abtree2.c:312-326: id, flags, corder, hash.
		copy(buf, rec.HeapID[:])
		buf[attrHeapIDLen] = rec.Flags
		binary.LittleEndian.PutUint32(buf[attrHeapIDLen+1:], rec.CreationOrder)
		binary.LittleEndian.PutUint32(buf[attrHeapIDLen+5:], rec.NameHash)
	case BTreeV2TypeAttrCorderIndex:
		// H5Abtree2.c:449-462: id, flags, corder.
		copy(buf, rec.HeapID[:])
		buf[attrHeapIDLen] = rec.Flags
		binary.LittleEndian.PutUint32(buf[attrHeapIDLen+1:], rec.CreationOrder)
	}
}

// decodeRecord decodes a record of index type typ from buf.
func decodeRecord(buf []byte, typ uint8) IndexRecord {
	var rec IndexRecord
	switch typ {
	case BTreeV2TypeLinkNameIndex:
		rec.NameHash = binary.LittleEndian.Uint32(buf)
		copy(rec.HeapID[:linkHeapIDLen], buf[4:4+linkHeapIDLen])
	case BTreeV2TypeAttrNameIndex:
		copy(rec.HeapID[:], buf[:attrHeapIDLen])
		rec.Flags = buf[attrHeapIDLen]
		rec.CreationOrder = binary.LittleEndian.Uint32(buf[attrHeapIDLen+1:])
		rec.NameHash = binary.LittleEndian.Uint32(buf[attrHeapIDLen+5:])
	case BTreeV2TypeAttrCorderIndex:
		copy(rec.HeapID[:], buf[:attrHeapIDLen])
		rec.Flags = buf[attrHeapIDLen]
		rec.CreationOrder = binary.LittleEndian.Uint32(buf[attrHeapIDLen+1:])
	}
	return rec
}

// encodeLeafNode encodes the root leaf of a single-leaf B-tree as its full
// node-size image.
//
// Format (from H5B2cache.c - H5B2__leaf_serialize):
//   - Signature: "BTLF" (4 bytes)
//   - Version: 0 (1 byte)
//   - Type: same as the header (1 byte)
//   - Records: numRecords records of the type's layout
//   - Checksum: lookup3 (4 bytes)
func (bt *WritableBTreeV2) encodeLeafNode(sb *core.Superblock) ([]byte, error) {
	if bt.root != nil && bt.root.depth != 0 {
		return nil, fmt.Errorf("v2 B-tree root is an internal node at depth %d, not a leaf", bt.root.depth)
	}
	node := bt.root
	if node == nil {
		node = &bt2Node{depth: 0}
	}
	lay, err := bt.layout(int(sb.OffsetSize))
	if err != nil {
		return nil, err
	}
	return bt.encodeNode(node, lay, sb)
}

// recordSize returns the record size of the tree's type.
func (bt *WritableBTreeV2) recordSize() int {
	size, _ := recordSizeOf(bt.header.Type)
	return size
}

// calculateHeaderSize calculates the size of the B-tree v2 header.
func (bt *WritableBTreeV2) calculateHeaderSize(sb *core.Superblock) uint64 {
	return 4 + 1 + 1 + 4 + 2 + 2 + 1 + 1 + uint64(sb.OffsetSize) + 2 + bt2Count64(headerLengthSize(sb)) + 4
	// Signature + Version + Type + NodeSize + RecordSize + Depth +
	// SplitPercent + MergePercent + RootNodeAddr + NumRecordsRoot + TotalRecords + Checksum
}

// calculateLeafSize calculates the used size of the root leaf (the image is
// the full node size, zero after the checksum).
func (bt *WritableBTreeV2) calculateLeafSize(_ *core.Superblock) uint64 {
	n := 0
	if bt.root != nil && bt.root.depth == 0 {
		n = len(bt.root.records)
	}
	return uint64(leafOverhead + n*bt.recordSize()) //nolint:gosec // G115: lengths are non-negative
}

// calculateMaxRecords calculates maximum records for a single leaf node.
func (bt *WritableBTreeV2) calculateMaxRecords() int {
	recSize := bt.recordSize()
	if recSize == 0 || bt.nodeSize <= leafOverhead {
		return 0
	}
	return int(bt.nodeSize-leafOverhead) / recSize
}

// insertRecordSorted inserts a record into a sorted slice by hash.
func insertRecordSorted(records []IndexRecord, newRecord IndexRecord) []IndexRecord {
	// Find insertion point
	insertPos := len(records) // Default: append at end

	for i := range records {
		if records[i].NameHash >= newRecord.NameHash {
			insertPos = i
			break
		}
	}

	// Insert at position
	records = append(records, IndexRecord{})
	copy(records[insertPos+1:], records[insertPos:])
	records[insertPos] = newRecord

	return records
}

// compareLinkNames compares two link names lexicographically.
//
// This matches HDF5's comparison in H5G__dense_btree2_name_compare().
// HDF5 uses strcmp(), which performs UTF-8 lexicographic comparison.
//
// Returns:
//   - -1 if a < b
//   - 0 if a == b
//   - 1 if a > b
//
// Reference: H5Gbtree2.c - H5G__dense_btree2_name_compare().
func compareLinkNames(a, b string) int {
	// Go's string comparison is UTF-8 lexicographic (same as strcmp)
	if a < b {
		return -1
	} else if a > b {
		return 1
	}
	return 0
}

const (
	// undefinedBTreeV2Addr is HADDR_UNDEF: the root of an empty tree.
	undefinedBTreeV2Addr = ^uint64(0)

	// maxBTreeV2NodeSize caps the node size a loaded header may state. The C
	// library creates 512-byte nodes for dense links and attributes
	// (H5G_NAME_BT2_NODE_SIZE, H5A_NAME_BT2_NODE_SIZE) and 2 KiB nodes for
	// chunk indexes (H5D_BT2_NODE_SIZE); 16 MiB leaves ample room for other
	// writers and bounds the in-memory image of a node rewritten in place.
	maxBTreeV2NodeSize = 16 << 20
)

// LoadFromFile loads an existing B-tree v2 of any depth from file for
// read-modify-write: the header and every node of the tree (leaves and
// internal nodes) are read and validated by core.ReadBT2Tree (the same
// checks the reader's walk applies), then checked against the writer's
// policies and kept with their file addresses, so that new records can be
// inserted (redistributing and splitting nodes as needed) and written back
// with WriteAt.
//
// Index types 5, 8 and 9 are supported.
func (bt *WritableBTreeV2) LoadFromFile(r io.ReaderAt, headerAddr uint64, sb *core.Superblock) error {
	if r == nil {
		return fmt.Errorf("reader is nil")
	}
	if sb == nil {
		return fmt.Errorf("superblock is nil")
	}
	tree, err := core.ReadBT2Tree(r, sb, headerAddr,
		BTreeV2TypeLinkNameIndex, BTreeV2TypeAttrNameIndex, BTreeV2TypeAttrCorderIndex)
	if err != nil {
		return err
	}
	if err := bt.loadFromCoreTree(tree, r, sb); err != nil {
		return err
	}
	bt.loadedHeaderAddress = headerAddr
	return nil
}

// GetRecords returns a copy of the current records of the B-tree in key
// order (the in-order flattening of the node tree). In-place changes go
// through UpdateRecord, RemapHeapIDs and the other tree methods.
func (bt *WritableBTreeV2) GetRecords() []IndexRecord {
	ptrs := bt.recordPointers()
	out := make([]IndexRecord, len(ptrs))
	for i, rec := range ptrs {
		out[i] = *rec
	}
	return out
}

// RemapHeapIDs replaces the heap ID of every record by its entry in remap,
// keyed by the old heap ID's bytes (as WritableFractalHeap.AdoptObjects
// returns it after moving the objects of a legacy heap). The records keep
// their order: name and creation order records are not keyed by heap ID.
// A record whose heap ID is missing from remap is an error, since it would
// point at an object that is no longer where the ID says.
func (bt *WritableBTreeV2) RemapHeapIDs(remap map[string][]byte) error {
	idLen := len(IndexRecord{}.HeapID)
	if bt.Type() == BTreeV2TypeLinkNameIndex {
		idLen = linkHeapIDLen
	}
	i := 0
	return bt.visitRecords(func(rec *IndexRecord) error {
		idx := i
		i++
		id, ok := remap[string(rec.HeapID[:idLen])]
		if !ok {
			return fmt.Errorf("record %d: heap ID %x not among the moved heap objects: %w",
				idx, rec.HeapID[:idLen], utils.ErrCorrupt)
		}
		if len(id) > len(rec.HeapID) {
			return fmt.Errorf("record %d: new heap ID is %d bytes, record holds %d",
				idx, len(id), len(rec.HeapID))
		}
		var newID [8]byte
		copy(newID[:], id)
		rec.HeapID = newID
		return nil
	})
}

// jenkinsHash returns the name hash of link and attribute name records:
// H5_checksum_lookup3(name, strlen(name), 0) (H5Gdense.c H5G__dense_insert;
// H5Adense.c:510), ported in core.JenkinsChecksum.
//
// It replaces a separate implementation that processed a final full
// 12-byte block in its main loop and mixed an empty name; H5checksum.c
// leaves the last block (1 to 12 bytes) to the tail switch and returns an
// empty name's seed unmixed, so names whose length is 0 or a multiple of 12
// were hashed differently from the C library.
func jenkinsHash(name string) uint32 {
	return core.JenkinsChecksum([]byte(name))
}
