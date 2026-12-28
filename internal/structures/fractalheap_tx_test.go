// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFractalHeap_ChangeSnapshotRollback: a change that inserts (growing the
// root indirect block), overwrites and deletes objects is undone exactly by
// RollbackChange: header, blocks, free extents and the object bytes are the
// ones captured by BeginChange. CommitChange keeps the change and a later
// rollback has nothing to undo.
func TestFractalHeap_ChangeSnapshotRollback(t *testing.T) {
	base, headerAddr, ids, objs := ircFourObjectHeap(t)
	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	loaded := ircLoad(t, img, headerAddr, ids)
	before := takeHeapShape(loaded)

	// Stage a root-growing insert, an in-place overwrite and a delete.
	loaded.BeginChange()
	newID, err := loaded.InsertObject(ircObject(7))
	require.NoError(t, err)
	require.NoError(t, loaded.OverwriteObject(ids[1], bytes.Repeat([]byte{0x33}, 250)))
	require.NoError(t, loaded.DeleteObject(ids[2]))
	staged := takeHeapShape(loaded)
	require.NotEqual(t, before, staged, "the staged change alters the heap")

	loaded.RollbackChange()
	require.Equal(t, before, takeHeapShape(loaded), "rollback restores the heap shape")
	for i, id := range ids {
		got, err := loaded.GetObject(id)
		require.NoErrorf(t, err, "object %d readable after rollback", i)
		require.Equal(t, objs[i], got, "object %d bytes after rollback", i)
	}
	_, err = loaded.GetObject(newID)
	require.Error(t, err, "the object inserted by the rolled-back change is gone")

	// A second rollback has nothing left to restore.
	loaded.RollbackChange()
	require.Equal(t, before, takeHeapShape(loaded))

	// A committed change stays; a rollback after it does nothing.
	loaded.BeginChange()
	keptID, err := loaded.InsertObject(ircObject(8))
	require.NoError(t, err)
	loaded.CommitChange()
	got, err := loaded.GetObject(keptID)
	require.NoError(t, err)
	require.Equal(t, ircObject(8), got)
	committed := takeHeapShape(loaded)
	loaded.RollbackChange()
	require.Equal(t, committed, takeHeapShape(loaded))
}

// TestFractalHeap_PlanRollbackRestoresShape: discarding an unwritten write
// plan restores the heap shape to what it was before PrepareWrite and hands
// every block the plan allocated back to the allocator.
func TestFractalHeap_PlanRollbackRestoresShape(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	loaded := ircLoad(t, img, headerAddr, ids)

	newID, err := loaded.InsertObject(ircObject(9))
	require.NoError(t, err)
	before := takeHeapShape(loaded)

	alloc := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}}
	plan, err := loaded.PrepareWrite(alloc, sb)
	require.NoError(t, err)
	require.Equal(t, len(alloc.freed), 0, "preparing does not free anything")
	require.Positive(t, alloc.calls, "preparing allocated blocks")
	require.NotEqual(t, before, takeHeapShape(loaded), "preparing assigned block addresses")

	plan.Rollback()
	require.Equal(t, before, takeHeapShape(loaded), "rollback restores the heap shape")
	require.Len(t, alloc.freed, alloc.calls, "every block the plan allocated is released")
	got, err := loaded.GetObject(newID)
	require.NoError(t, err, "the inserted object is still readable after the rollback")
	require.Equal(t, ircObject(9), got)

	// Rolling back a second time or after a write is a no-op.
	plan.Rollback()
	require.Len(t, alloc.freed, alloc.calls)
}
