// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/scigolib/hdf5/internal/utils"
	"github.com/stretchr/testify/require"
)

// TestPostCommitCleanupClassification: IsPostCommitCleanup is true only for a
// cleanup-only outcome (possibly wrapped with %w), never for a cleanup error
// joined with another failure or carried inside a PartialWriteError.
func TestPostCommitCleanupClassification(t *testing.T) {
	cleanup := &PostCommitCleanupError{Err: errors.New("free failed")}
	require.True(t, IsPostCommitCleanup(cleanup))
	require.True(t, IsPostCommitCleanup(fmt.Errorf("heap write: %w", cleanup)))
	require.False(t, IsPostCommitCleanup(nil))
	require.False(t, IsPostCommitCleanup(errors.New("name write failed")))

	joined := errors.Join(&PostCommitCleanupError{Err: errors.New("free failed")}, errors.New("name write failed"))
	require.False(t, IsPostCommitCleanup(joined), "a joined cleanup and later write failure is not cleanup-only")
	require.False(t, IsPostCommitCleanup(fmt.Errorf("wrapped: %w", joined)),
		"joining stays visible through a %%w wrapper")

	partial := &PartialWriteError{Err: errors.New("name write failed"), Cleanup: cleanup}
	require.False(t, IsPostCommitCleanup(partial))
	require.False(t, IsPostCommitCleanup(fmt.Errorf("group: %w", partial)))
	require.Contains(t, partial.Error(), "name write failed (additionally: ")
	var got *PartialWriteError
	require.ErrorAs(t, partial, &got)
	require.True(t, errors.Is(partial, partial.Err), "Unwrap exposes the later write failure")
	var pc *PostCommitCleanupError
	require.ErrorAs(t, partial.Cleanup, &pc)

	plainPartial := &PartialWriteError{Err: errors.New("name write failed")}
	require.False(t, IsPostCommitCleanup(plainPartial))
	require.Equal(t, "name write failed", plainPartial.Error())
}

// ircWideManHeap is a heap with the C link heap's doubling table parameters
// (512-byte starting blocks, 64 KiB maximum direct blocks, 32-bit address
// space, 7-byte heap IDs; H5Gdense.c:43-49) and a 64 KiB maximum managed
// object instead of 4 KiB. A managed object large enough then needs a direct
// block in row 7, which makes the block iterator skip indirect entries of
// row 9 whose child indirect blocks have direct rows up to row 6 only.
func ircWideManHeap(t *testing.T) *WritableFractalHeap {
	t.Helper()
	fh := ircSmallHeap()
	fh.Header.MaxDirectBlockSize = 65536
	fh.Header.MaxManagedObjectSize = 65536
	tbl, err := buildFractalHeapTable(fh.Header, fh.sizeofAddr)
	require.NoError(t, err)
	fh.table = tbl
	return fh
}

// TestFractalHeap_FirstRowDescriptorSpansIndirectRows: a first-row descriptor
// whose entry range starts in the direct rows and continues into an indirect
// row is valid. It expands to one section per direct row of its block and,
// for the indirect entry, to the whole child indirect block's direct rows;
// the rows after the first are ghost sections and every row adds its block
// capacity to the manager's total.
func TestFractalHeap_FirstRowDescriptorSpansIndirectRows(t *testing.T) {
	heap := ircCParamHeap(t)
	tbl, err := buildFractalHeapTable(heap.Header, heap.sizeofAddr)
	require.NoError(t, err)
	require.Equal(t, uint64(9), tbl.maxDirectRows)

	// Entries 0..36: rows 0-8 completely (36 entries) and row 9 column 0.
	desc := heapFreeSection{
		offset: 0, size: tbl.rowBlockSize[0] - tbl.overhead, typ: fsHeapSectionFirstRow,
		iblockOff: 0, row: 0, col: 0, nentries: 9*4 + 1,
	}
	var want []heapFreeSection
	var total uint64
	for r := uint64(0); r < 9; r++ {
		sec, err := tbl.rowSection(0, r, 0, 4)
		require.NoError(t, err)
		want = append(want, sec)
		total += sec.size
	}
	childOff, err := heapBlockOffset(0, tbl, 9, 0)
	require.NoError(t, err)
	for r := uint64(0); r < 7; r++ {
		sec, err := tbl.rowSection(childOff, r, 0, 4)
		require.NoError(t, err)
		want = append(want, sec)
		total += sec.size
	}
	require.Len(t, want, 16)
	ghosts := uint64(len(want) - 1)

	fs := &heapFreeSpace{
		serialCount: 1, ghostCount: ghosts, totalCount: 1 + ghosts, totalSpace: total,
		maxSectSize: tbl.maxDirect, maxSectAddr: heap.Header.MaxHeapSize,
		sections: []heapFreeSection{desc},
	}
	require.NoError(t, fs.expandSections(tbl))
	require.Equal(t, want, fs.sections)
	require.True(t, fs.hasRowSect)
	require.Equal(t, 16, fs.rowSectCount)
}

// TestFractalHeap_FirstRowDescriptorStartingInIndirectRow: a descriptor whose
// range starts in an indirect row has the size of child row 0 (the first
// direct row it covers) and its offset is the child slot's heap offset.
func TestFractalHeap_FirstRowDescriptorStartingInIndirectRow(t *testing.T) {
	heap := ircCParamHeap(t)
	tbl, err := buildFractalHeapTable(heap.Header, heap.sizeofAddr)
	require.NoError(t, err)
	childOff, err := heapBlockOffset(0, tbl, 9, 0)
	require.NoError(t, err)

	desc := heapFreeSection{
		offset: childOff, size: tbl.rowBlockSize[0] - tbl.overhead, typ: fsHeapSectionFirstRow,
		iblockOff: 0, row: 9, col: 0, nentries: 1,
	}
	var want []heapFreeSection
	var total uint64
	for r := uint64(0); r < 7; r++ {
		sec, err := tbl.rowSection(childOff, r, 0, 4)
		require.NoError(t, err)
		want = append(want, sec)
		total += sec.size
	}
	ghosts := uint64(len(want) - 1)
	fs := &heapFreeSpace{
		serialCount: 1, ghostCount: ghosts, totalCount: 1 + ghosts, totalSpace: total,
		maxSectSize: tbl.maxDirect, maxSectAddr: heap.Header.MaxHeapSize,
		sections: []heapFreeSection{desc},
	}
	require.NoError(t, fs.expandSections(tbl))
	require.Equal(t, want, fs.sections)
}

// TestFractalHeap_FirstRowDescriptorRefused: malformed descriptors and
// expansions beyond the section budget are refused before any mutation.
func TestFractalHeap_FirstRowDescriptorRefused(t *testing.T) {
	heap := ircCParamHeap(t)
	tbl := heap.table
	base := heapFreeSection{
		offset: 0, size: tbl.rowBlockSize[0] - tbl.overhead, typ: fsHeapSectionFirstRow,
		iblockOff: 0, row: 0, col: 0, nentries: 9*4 + 1,
	}
	expand := func(desc heapFreeSection, ghosts, total uint64) error {
		fs := &heapFreeSpace{
			serialCount: 1, ghostCount: ghosts, totalCount: 1 + ghosts, totalSpace: total,
			maxSectSize: tbl.maxDirect, maxSectAddr: heap.Header.MaxHeapSize,
			sections: []heapFreeSection{desc},
		}
		return fs.expandSections(tbl)
	}
	// Compute the correct total of base.
	var total uint64
	for r := uint64(0); r < 9; r++ {
		sec, _ := tbl.rowSection(0, r, 0, 4)
		total += sec.size
	}
	childOff, _ := heapBlockOffset(0, tbl, 9, 0)
	for r := uint64(0); r < 7; r++ {
		sec, _ := tbl.rowSection(childOff, r, 0, 4)
		total += sec.size
	}
	const ghosts = 15
	require.NoError(t, expand(base, ghosts, total))

	t.Run("wrong ghost count", func(t *testing.T) {
		err := expand(base, ghosts-1, total)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "ghost sections")
	})
	t.Run("wrong total", func(t *testing.T) {
		err := expand(base, ghosts, total-1)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "tracks")
	})
	t.Run("indirect start with the indirect row size", func(t *testing.T) {
		bad := base
		bad.offset = childOff
		bad.row, bad.col, bad.nentries = 9, 0, 1
		bad.size = tbl.rowBlockSize[9] - tbl.overhead
		err := expand(bad, 6, total)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "its first direct row holds")
	})
	t.Run("beyond the table rows", func(t *testing.T) {
		bad := base
		bad.row, bad.col, bad.nentries = uint16(len(tbl.rowBlockSize)-1), 3, 2
		bad.offset, _ = heapBlockOffset(0, tbl, uint64(bad.row), 3)
		bad.size = tbl.rowBlockSize[bad.row] - tbl.overhead
		err := expand(bad, 0, 0)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "beyond the heap's")
	})
	t.Run("expansion budget", func(t *testing.T) {
		huge := base
		huge.nentries = uint16(len(tbl.rowBlockSize) * 4)
		err := expand(huge, 0, 0)
		require.ErrorIs(t, err, utils.ErrLimit)
	})
}

// TestFractalHeap_NestedRowSectionsAllocateCreatesIndirectBlock: filling the
// direct rows with 4000-byte objects, then inserting a 20000-byte object whose
// block needs row 7, makes the block iterator skip the four entries of
// indirect row 9: each expands to the seven direct rows of its child indirect
// block, and the child created at row 10 gets its rows 0-6 recorded as row
// sections. The heap round-trips through WriteToFile and LoadFromFile with
// that validated free-space manager, and a 3000-byte object then allocates
// from a row section inside the child block at row 9 column 0, creating that
// missing child indirect block on the way.
func TestFractalHeap_NestedRowSectionsAllocateCreatesIndirectBlock(t *testing.T) {
	sb := testSuperblock8()
	heap := ircWideManHeap(t)
	tbl := heap.table
	var ids [][]byte
	for i := 0; i < 124; i++ {
		id, err := heap.InsertObject(bytes.Repeat([]byte{byte(i%251 + 1)}, 4000))
		require.NoErrorf(t, err, "object %d", i)
		ids = append(ids, id)
	}
	require.Equal(t, uint16(10), heap.Header.CurrentNumRows, "root rows after filling rows 4-8")
	require.Len(t, heap.rowSections, 4, "sections skipped when the root first became indirect")

	bigData := bytes.Repeat([]byte{0x7A}, 20000)
	bigID, err := heap.InsertObject(bigData)
	require.NoError(t, err)
	ids = append(ids, bigID)
	require.Equal(t, uint16(20), heap.Header.CurrentNumRows, "the root doubled to 20 rows")
	require.Len(t, heap.rowSections, 4+28+7, "skipped indirect entries expanded plus the new child's rows")

	childOff9, err := heapBlockOffset(0, tbl, 9, 0)
	require.NoError(t, err)
	wantChildRow0, err := tbl.rowSection(childOff9, 0, 0, 4)
	require.NoError(t, err)
	require.Contains(t, heap.rowSections, wantChildRow0)
	require.Equal(t, heapFreeSection{
		offset: childOff9 + tbl.rowBlockOff[4], size: tbl.rowBlockSize[4] - tbl.overhead,
		typ: fsHeapSectionFirstRow, iblockOff: childOff9, row: 4, col: 0, nentries: 4,
	}, findRowSection(heap.rowSections, childOff9, 4, 0))

	// The written file reloads with the nested row sections validated.
	img, headerAddr := ircWriteHeap(t, heap)
	reloaded := ircWideManHeap(t)
	require.NoError(t, reloaded.LoadFromFile(img, headerAddr, sb))
	_, err = reloaded.AdoptObjects(ids)
	require.NoError(t, err)
	require.Equal(t, uint64(125), reloaded.Header.NumManagedObjects)

	// A 3000-byte object fits no smaller section than the 4075-byte capacity
	// of child row 4, column 0 of the child at row 9, column 0; allocating it
	// creates that child indirect block first.
	smallData := bytes.Repeat([]byte{0x55}, 3000)
	smallID, err := reloaded.InsertObject(smallData)
	require.NoError(t, err)
	child := reloaded.RootIndirectBlock.children[9*tbl.width].indirect
	require.NotNil(t, child, "the child indirect block at row 9 column 0 was created")
	require.Equal(t, childOff9, child.Header.BlockOffset)
	require.Equal(t, uint16(7), child.Header.NumRows)
	sameSize := findRowSection(reloaded.rowSections, childOff9, 4, 1)
	require.Equal(t, heapFreeSection{
		offset: childOff9 + tbl.rowBlockOff[4] + tbl.rowBlockSize[4],
		size:   tbl.rowBlockSize[4] - tbl.overhead, typ: fsHeapSectionFirstRow,
		iblockOff: childOff9, row: 4, col: 1, nentries: 3,
	}, sameSize, "the allocated slot shrank the row section")
	direct := child.children[4*tbl.width].direct
	require.NotNil(t, direct, "the direct block fills child row 4, column 0")
	require.Equal(t, childOff9+tbl.rowBlockOff[4], direct.BlockOffset)
	require.Equal(t, tbl.rowBlockSize[4], direct.Size)
	got, err := reloaded.GetObject(smallID)
	require.NoError(t, err)
	require.Equal(t, smallData, got)

	// Writing the heap again and reloading validates the created indirect
	// block and the updated free-space manager.
	img2 := newFlatFile()
	img2.data = bytes.Clone(img.data)
	alloc := &mockAllocator{nextAddr: uint64(len(img2.data)) + 1<<16}
	require.NoError(t, reloaded.WriteAt(img2, alloc, sb))
	final := ircWideManHeap(t)
	require.NoError(t, final.LoadFromFile(img2, headerAddr, sb))
	_, err = final.AdoptObjects(append(append([][]byte(nil), ids...), smallID))
	require.NoError(t, err)
	got2, err := final.GetObject(smallID)
	require.NoError(t, err)
	require.Equal(t, smallData, got2)
}

// findRowSection returns the first-row section of blockOff, row and column,
// or a zero section.
func findRowSection(sections []heapFreeSection, blockOff, row, col uint64) heapFreeSection {
	for _, sec := range sections {
		if sec.typ == fsHeapSectionFirstRow && sec.iblockOff == blockOff &&
			uint64(sec.row) == row && uint64(sec.col) == col {
			return sec
		}
	}
	return heapFreeSection{}
}

// failingFreeAllocator fails on the nth Free call and forwards the others.
type failingFreeAllocator struct {
	freeingAllocator
	freeFailAt int
	frees      int
}

func (a *failingFreeAllocator) Free(offset, size uint64) error {
	a.frees++
	if a.frees == a.freeFailAt {
		return errors.New("injected free failure")
	}
	return a.freeingAllocator.Free(offset, size)
}

// TestFractalHeap_ObsoleteReleaseFailureReported: when an obsolete block
// cannot be returned to the allocator after the heap was published, WriteAt
// returns a PostCommitCleanupError; every obsolete block is still attempted,
// the new heap header is on disk and the heap stays committed in memory.
func TestFractalHeap_ObsoleteReleaseFailureReported(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	loaded := ircLoad(t, img, headerAddr, ids)
	newID, err := loaded.InsertObject(ircObject(4))
	require.NoError(t, err)

	// Growing the root makes the loaded root, the free-space header and the
	// free-space sections obsolete: three blocks.
	alloc := &failingFreeAllocator{
		freeingAllocator: freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}},
		freeFailAt:       1,
	}
	err = loaded.WriteAt(img, alloc, sb)
	require.Error(t, err)
	require.True(t, IsPostCommitCleanup(err), "cleanup failure is reported as post-commit: %v", err)
	var pc *PostCommitCleanupError
	require.ErrorAs(t, err, &pc)
	require.Contains(t, err.Error(), "free superseded block")
	require.Equal(t, 3, alloc.frees, "every obsolete block is attempted")
	require.Len(t, alloc.freed, 2, "the other obsolete blocks are freed")

	reloaded := ircSmallHeap()
	require.NoError(t, reloaded.LoadFromFile(img, headerAddr, sb), "the new header is published")
	_, err = reloaded.AdoptObjects(append(append([][]byte(nil), ids...), newID))
	require.NoError(t, err)
	require.Equal(t, uint64(5), reloaded.Header.NumManagedObjects)
	require.Equal(t, loaded.Header.RootBlockAddress, reloaded.Header.RootBlockAddress)
	got, err := loaded.GetObject(newID)
	require.NoError(t, err, "the heap stays committed in memory")
	require.Equal(t, ircObject(4), got)
}
