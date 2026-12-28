// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// btTxHeapID returns an 8-byte heap ID holding i.
func btTxHeapID(i uint64) [8]byte {
	var id [8]byte
	binary.LittleEndian.PutUint64(id[:], i)
	return id
}

// btTxNodeShape describes one node and its subtree: depth, record count,
// subtree total, file address, every record and the children in order.
func btTxNodeShape(n *bt2Node) string {
	if n == nil {
		return "nil"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "(depth=%d nrec=%d all=%d addr=%d addressed=%t",
		n.depth, len(n.records), n.allNrec, n.addr, n.addressed)
	for _, r := range n.records {
		fmt.Fprintf(&b, " [%08x %x %02x %d %s]", r.NameHash, r.HeapID, r.Flags, r.CreationOrder, r.name)
	}
	for _, ch := range n.children {
		b.WriteString(" ")
		b.WriteString(btTxNodeShape(ch))
	}
	b.WriteString(")")
	return b.String()
}

// btTxShape is the complete in-memory state of a tree for equality checks.
type btTxShape struct {
	header BTreeV2Header
	tree   string
}

func btTxShapeOf(bt *WritableBTreeV2) btTxShape {
	s := btTxShape{tree: btTxNodeShape(bt.root)}
	if bt.header != nil {
		s.header = *bt.header
	}
	return s
}

// btTxWriteLoaded writes bt to a fresh image and loads it back into a new
// tree of the same type and node size, as a read-modify-write loads one.
func btTxWriteLoaded(t *testing.T, bt *WritableBTreeV2, nodeSize uint32) (*flatFile, *WritableBTreeV2, uint64) {
	t.Helper()
	sb := testSuperblock8()
	img := newFlatFile()
	addr, err := bt.WriteToFile(img, &mockAllocator{nextAddr: 1024}, sb)
	require.NoError(t, err)
	var loaded *WritableBTreeV2
	switch bt.Type() {
	case BTreeV2TypeAttrNameIndex:
		loaded = NewAttributeNameIndex(nodeSize)
	case BTreeV2TypeAttrCorderIndex:
		loaded = NewAttributeCreationOrderIndex(nodeSize)
	default:
		loaded = NewWritableBTreeV2(nodeSize)
	}
	require.NoError(t, loaded.LoadFromFile(img, addr, sb))
	return img, loaded, addr
}

// btTxNameIndex builds an attribute name index of recordCount records named
// attr_00, attr_01, ... with heap ID 0x100+i and creation index i.
func btTxNameIndex(t *testing.T, nodeSize uint32, recordCount int) *WritableBTreeV2 {
	t.Helper()
	bt := NewAttributeNameIndex(nodeSize)
	for i := 0; i < recordCount; i++ {
		require.NoError(t, bt.InsertNameRecord(fmt.Sprintf("attr_%02d", i), btTxHeapID(0x100+uint64(i)), 0, uint32(i)))
	}
	return bt
}

// btTxFindName returns the records of the tree that match name's hash.
func btTxFindName(bt *WritableBTreeV2, name string) []IndexRecord {
	want := jenkinsHash(name)
	var out []IndexRecord
	for _, rec := range bt.GetRecords() {
		if rec.NameHash == want {
			out = append(out, rec)
		}
	}
	return out
}

// TestBTreeV2_ChangeSnapshotRollback: a change that inserts into a multi-level
// attribute name index (splitting nodes), updates a record and deletes a
// creation-order record is undone exactly by RollbackChange. CommitChange
// keeps the staged state and a later rollback has nothing to undo.
func TestBTreeV2_ChangeSnapshotRollback(t *testing.T) {
	// Node size 128 holds 6 type-8 records per leaf: 10 records make the
	// loaded tree multi-level.
	_, bt, _ := btTxWriteLoaded(t, btTxNameIndex(t, 128, 10), 128)
	require.GreaterOrEqual(t, bt.Depth(), uint16(1), "test tree is multi-level")
	before := btTxShapeOf(bt)

	bt.BeginChange()
	require.NoError(t, bt.InsertNameRecord("attr_new", btTxHeapID(0x777), 0, 10))
	require.NoError(t, bt.UpdateRecord("attr_03", 0x999))
	staged := btTxShapeOf(bt)
	require.NotEqual(t, before, staged, "the staged change alters the tree")

	bt.RollbackChange()
	require.Equal(t, before, btTxShapeOf(bt), "rollback restores the tree")
	require.Len(t, bt.GetRecords(), 10)
	require.Empty(t, btTxFindName(bt, "attr_new"), "the inserted record is gone")
	found := btTxFindName(bt, "attr_03")
	require.Len(t, found, 1)
	require.Equal(t, btTxHeapID(0x103), found[0].HeapID, "updated record has its old heap ID")

	// Rollback with nothing staged is a no-op.
	bt.RollbackChange()
	require.Equal(t, before, btTxShapeOf(bt))

	// A committed change stays.
	bt.BeginChange()
	require.NoError(t, bt.InsertNameRecord("attr_kept", btTxHeapID(0x888), 0, 11))
	bt.CommitChange()
	committed := btTxShapeOf(bt)
	require.Len(t, btTxFindName(bt, "attr_kept"), 1)
	bt.RollbackChange()
	require.Equal(t, committed, btTxShapeOf(bt))

	// Single-leaf deletion and update of a creation-order index roll back too.
	corder := NewAttributeCreationOrderIndex(256)
	for i := 0; i < 3; i++ {
		require.NoError(t, corder.InsertCreationOrderRecord(btTxHeapID(0x200+uint64(i)), 0, uint32(i)))
	}
	_, loaded, _ := btTxWriteLoaded(t, corder, 256)
	leafBefore := btTxShapeOf(loaded)
	loaded.BeginChange()
	require.NoError(t, loaded.DeleteCreationOrderRecord(1))
	require.NoError(t, loaded.UpdateCreationOrderRecord(2, btTxHeapID(0x222)))
	require.Len(t, loaded.GetRecords(), 2)
	loaded.RollbackChange()
	require.Equal(t, leafBefore, btTxShapeOf(loaded), "rollback restores the creation-order leaf")
	require.Len(t, loaded.GetRecords(), 3)

	loaded.BeginChange()
	require.NoError(t, loaded.DeleteCreationOrderRecord(0))
	loaded.CommitChange()
	require.Len(t, loaded.GetRecords(), 2)
	require.Equal(t, btTxHeapID(0x201), loaded.GetRecords()[0].HeapID, "remaining record keeps its heap ID")
}

// TestBTreeV2_WritePlanAllocationFailure: when a write plan cannot allocate
// one of its nodes, the error is returned, the tree's in-memory shape is
// restored and every node the plan had allocated is released. A later
// successful plan rolled back before writing restores the tree the same way.
func TestBTreeV2_WritePlanAllocationFailure(t *testing.T) {
	sb := testSuperblock8()
	// Node size 64 holds 3 type-8 records: the fourth record splits the leaf.
	_, bt, _ := btTxWriteLoaded(t, btTxNameIndex(t, 64, 3), 64)
	require.NoError(t, bt.InsertNameRecord("attr_03", btTxHeapID(0x103), 0, 3))
	before := btTxShapeOf(bt)

	alloc := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}}
	planned := false
	for failAt := 1; failAt <= 8; failAt++ {
		alloc.failAt, alloc.calls, alloc.freed = failAt, 0, nil
		plan, err := bt.PrepareWrite(alloc, sb)
		if err == nil {
			require.Equal(t, failAt-1, alloc.calls, "a successful plan performs the remaining allocations")
			plan.Rollback()
			require.Equal(t, before, btTxShapeOf(bt), "rollback restores the tree")
			require.Len(t, alloc.freed, alloc.calls, "every allocated node is released")
			planned = true
			break
		}
		require.Contains(t, err.Error(), "injected allocation failure")
		require.Equal(t, before, btTxShapeOf(bt), "tree after failed allocation %d", failAt)
		require.Len(t, alloc.freed, failAt-1, "nodes allocated before the failure are released")
		require.Equal(t, failAt, alloc.calls)
	}
	require.True(t, planned, "the split plan allocates nodes within 8 allocations")
}

// TestBTreeV2_WriteFailureKeepsHeader: a write plan emits its nodes before
// the header. A failure at any of those writes returns the error and leaves
// the tree header bytes unpublished; once every write succeeds the new tree
// loads back with the inserted record.
func TestBTreeV2_WriteFailureKeepsHeader(t *testing.T) {
	sb := testSuperblock8()
	img, bt, headerAddr := btTxWriteLoaded(t, btTxNameIndex(t, 64, 3), 64)
	require.NoError(t, bt.InsertNameRecord("attr_03", btTxHeapID(0x103), 0, 3))

	alloc := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}}
	plan, err := bt.PrepareWrite(alloc, sb)
	require.NoError(t, err)
	headerLen := uint64(len(plan.header))
	require.Greater(t, headerLen, uint64(0))
	headerBefore := bytes.Clone(img.data[headerAddr : headerAddr+headerLen])
	require.Greater(t, len(plan.images), 0, "the split writes node images")

	for failAt := 1; failAt <= len(plan.images)+1; failAt++ {
		trial := newFlatFile()
		trial.data = bytes.Clone(img.data)
		writer := &failAtWriter{flat: trial, failAt: failAt}
		err := plan.Write(writer)
		require.Errorf(t, err, "write %d", failAt)
		require.Contains(t, err.Error(), "failed to write")
		require.Equal(t, headerBefore, trial.data[headerAddr:headerAddr+headerLen],
			"header after write failure %d", failAt)
	}

	// A complete write publishes the header and the new record loads back.
	final := newFlatFile()
	final.data = bytes.Clone(img.data)
	writer := &failAtWriter{flat: final, failAt: -1}
	require.NoError(t, plan.Write(writer))
	require.NotEqual(t, headerBefore, final.data[headerAddr:headerAddr+headerLen], "header published")
	reloaded := NewAttributeNameIndex(64)
	require.NoError(t, reloaded.LoadFromFile(final, headerAddr, sb))
	require.Len(t, reloaded.GetRecords(), 4)
	require.Len(t, btTxFindName(reloaded, "attr_03"), 1)
}
