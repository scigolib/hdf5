// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
	"github.com/stretchr/testify/require"
)

// ircSmallHeap is a link-parameter heap with 512-byte direct blocks: width 4,
// a 32-bit address space and 7-byte heap IDs. Its direct block prefix is 21
// bytes and rows 0 and 1 hold four 512-byte blocks each.
func ircSmallHeap() *WritableFractalHeap {
	return newFractalHeap(512, linkHeapMaxIndex, linkHeapIDLength)
}

// ircCParamHeap is a heap with the C link heap's doubling table parameters:
// 512-byte starting blocks, 64 KiB maximum direct blocks, 4 KiB maximum
// managed object, 32-bit address space and 7-byte heap IDs (H5Gdense.c:
// 43-49). Rows 0-8 are direct rows (512 to 65536 bytes), rows 9 onwards hold
// child indirect blocks.
func ircCParamHeap(t *testing.T) *WritableFractalHeap {
	t.Helper()
	fh := ircSmallHeap()
	fh.Header.MaxDirectBlockSize = 65536
	fh.Header.MaxManagedObjectSize = 4096
	tbl, err := buildFractalHeapTable(fh.Header, fh.sizeofAddr)
	require.NoError(t, err)
	fh.table = tbl
	return fh
}

// ircObject returns a 250-byte object whose bytes differ per index; one fills
// a 512-byte direct block with 241 bytes left.
func ircObject(i int) []byte {
	return bytes.Repeat([]byte{byte(i + 1)}, 250)
}

// ircWriteHeap writes heap to a new file image and returns the image and the
// heap header address.
func ircWriteHeap(t *testing.T, heap *WritableFractalHeap) (*flatFile, uint64) {
	t.Helper()
	img := newFlatFile()
	addr, err := heap.WriteToFile(img, &mockAllocator{nextAddr: 1024}, testSuperblock8())
	require.NoError(t, err)
	return img, addr
}

// ircLoad loads the heap at headerAddr for modification and adopts ids.
func ircLoad(t *testing.T, img *flatFile, headerAddr uint64, ids [][]byte) *WritableFractalHeap {
	t.Helper()
	heap := ircSmallHeap()
	require.NoError(t, heap.LoadFromFile(img, headerAddr, testSuperblock8()))
	_, err := heap.AdoptObjects(ids)
	require.NoError(t, err)
	return heap
}

// ircFourObjectHeap writes a heap holding four 250-byte objects: the root
// direct block and row 0 columns 1-3, with its root indirect block of one row.
func ircFourObjectHeap(t *testing.T) (*flatFile, uint64, [][]byte, [][]byte) {
	t.Helper()
	heap := ircSmallHeap()
	ids := make([][]byte, 0, 4)
	objs := make([][]byte, 0, 4)
	for i := 0; i < 4; i++ {
		objs = append(objs, ircObject(i))
		id, err := heap.InsertObject(objs[i])
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.Equal(t, uint16(1), heap.Header.CurrentNumRows)
	img, addr := ircWriteHeap(t, heap)
	return img, addr, ids, objs
}

// TestFractalHeap_IndirectRootGrowAndRoundTrip fills rows 0 and 1 of a fresh
// heap, then inserts past the end of the root rows: the root doubles, row 2
// cannot hold a child indirect block (our dense heaps' parameters) and is
// skipped, and the object goes to a child indirect block created in row 3.
// Writing and reading through the core reader, reloading, deleting and
// rewriting in place follow; free space is allocated best-fit as C does.
func TestFractalHeap_IndirectRootGrowAndRoundTrip(t *testing.T) {
	sb := testSuperblock8()
	heap := ircSmallHeap()
	const n = 9
	ids := make([][]byte, 0, n)
	objs := make([][]byte, 0, n)
	for i := 0; i < 8; i++ {
		objs = append(objs, ircObject(i))
		id, err := heap.InsertObject(objs[i])
		require.NoErrorf(t, err, "insert object %d", i)
		ids = append(ids, id)
		if i == 3 {
			require.NotNil(t, heap.RootIndirectBlock, "the fifth block turns the root indirect")
			require.Equal(t, uint16(1), heap.Header.CurrentNumRows)
		}
	}
	require.Equal(t, uint16(2), heap.Header.CurrentNumRows, "the root doubles to hold row 1")

	objs = append(objs, ircObject(8))
	id8, err := heap.InsertObject(objs[8])
	require.NoError(t, err)
	ids = append(ids, id8)
	require.Equal(t, uint16(4), heap.Header.CurrentNumRows, "the root doubles to hold row 3")
	require.Equal(t, uint64(8192+21), managedIDOffset(id8, heap.Header.HeapOffsetSize),
		"the object takes the first direct block of the child indirect block in row 3")
	child := heap.RootIndirectBlock.children[3*4].indirect
	require.NotNil(t, child)
	require.Equal(t, uint16(1), child.Header.NumRows)
	require.Equal(t, uint64(8192), child.Header.BlockOffset)
	require.Nil(t, heap.RootIndirectBlock.children[2*4].direct, "row 2 cannot hold a child indirect block")

	img, headerAddr := ircWriteHeap(t, heap)
	hdr, err := parseFractalHeapHeader(img, headerAddr, sb.LengthSize, sb.OffsetSize, sb.Endianness)
	require.NoError(t, err)
	require.Equal(t, uint16(4), hdr.CurrentRowCount)
	require.NotEqual(t, ^uint64(0), hdr.FreeSpaceSectionAddr, "an indirect heap tracks its free space")
	total, err := heap.table.totalFree(4)
	require.NoError(t, err)
	require.Equal(t, total-9*250, hdr.FreeSpaceAmount)

	rh, err := core.OpenFractalHeap(img, sb, headerAddr)
	require.NoError(t, err)
	for i, id := range ids {
		got, err := rh.Object(id)
		require.NoErrorf(t, err, "core reader object %d", i)
		require.Equal(t, objs[i], got)
	}

	loaded := ircLoad(t, img, headerAddr, ids)
	require.NotNil(t, loaded.fsMeta)
	require.Len(t, loaded.fsMeta.sections, 9, "one single section per block's free extent")
	require.Equal(t, uint64(9), loaded.Header.NumManagedObjects)

	// Deleting the first block's object leaves one 491-byte hole; the next
	// 240-byte object takes a 241-byte hole in the lowest block instead
	// (best fit, H5FS__sect_find_node), and a 300-byte object then takes the
	// 491-byte hole at the start of the first block.
	require.NoError(t, loaded.DeleteObject(ids[0]))
	idA, err := loaded.InsertObject(bytes.Repeat([]byte{0x77}, 240))
	require.NoError(t, err)
	require.Equal(t, uint64(512+21+250), managedIDOffset(idA, loaded.Header.HeapOffsetSize),
		"best fit takes the 241-byte hole in the lowest block that has one")
	idB, err := loaded.InsertObject(bytes.Repeat([]byte{0x66}, 300))
	require.NoError(t, err)
	require.Equal(t, uint64(21), managedIDOffset(idB, loaded.Header.HeapOffsetSize),
		"the 491-byte hole at the first block's start takes the 300-byte object")

	overwritten := bytes.Repeat([]byte{0x55}, len(objs[1]))
	require.Error(t, loaded.OverwriteObject(ids[1], overwritten[:len(overwritten)-1]), "size mismatch is refused")
	require.NoError(t, loaded.OverwriteObject(ids[1], overwritten))

	total, err = loaded.table.totalFree(4)
	require.NoError(t, err)
	var live uint64
	for i := 1; i < 8; i++ {
		live += uint64(len(objs[i]))
	}
	live += uint64(len(objs[8])) + 240 + 300
	require.Equal(t, total-live, loaded.Header.FreeSpace)

	require.NoError(t, loaded.WriteAt(img, &mockAllocator{nextAddr: 1 << 20}, sb))
	rh, err = core.OpenFractalHeap(img, sb, headerAddr)
	require.NoError(t, err)
	for i := 1; i < n; i++ {
		got, err := rh.Object(ids[i])
		require.NoErrorf(t, err, "object %d after rewrite", i)
		if i == 1 {
			require.Equal(t, overwritten, got)
		} else {
			require.Equal(t, objs[i], got)
		}
	}
	gotA, err := rh.Object(idA)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{0x77}, 240), gotA)
	gotB, err := rh.Object(idB)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{0x66}, 300), gotB)

	liveIDs := append(append([][]byte(nil), ids[1:]...), idA, idB)
	again := ircLoad(t, img, headerAddr, liveIDs)
	require.NotNil(t, again.fsMeta)
	require.Len(t, again.fsMeta.sections, 9)
	require.Equal(t, total-live, again.Header.FreeSpace)
	var freeBytes uint64
	for _, blk := range again.directByOff {
		for _, e := range blk.free {
			freeBytes += e.length
		}
	}
	require.Equal(t, freeBytes, again.fsMeta.totalSpace,
		"every free byte of the allocated direct blocks is tracked by a single section")
}

// ircNestedHeapImage builds a heap whose root indirect block has ten rows;
// row 9 holds a seven-row child indirect block whose first 512-byte direct
// block holds one 100-byte object, and the block iterator sits inside that
// child indirect block (start of the child's row 0, column 1).
func ircNestedHeapImage(t *testing.T) (*flatFile, uint64, []byte) {
	t.Helper()
	sb := testSuperblock8()
	fh := ircSmallHeap()
	fh.Header.MaxDirectBlockSize = 65536
	tbl, err := buildFractalHeapTable(fh.Header, fh.sizeofAddr)
	require.NoError(t, err)
	fh.table = tbl
	require.Equal(t, uint64(21), tbl.overhead)

	const headerAddr, rootAddr, childAddr, dblockAddr = uint64(64), uint64(256), uint64(1024), uint64(2048)
	const rootRows = uint64(10)
	require.Equal(t, uint64(131072), tbl.rowBlockSize[9], "row 9 holds 128 KiB child indirect blocks")
	require.Equal(t, uint64(9), tbl.maxDirectRows)
	childRows := uint64(log2Floor(tbl.rowBlockSize[9])-tbl.firstRowBits) + 1
	require.Equal(t, uint64(7), childRows)
	childOff := tbl.rowBlockOff[9]

	obj := bytes.Repeat([]byte{0xAB}, 100)
	dblk := &WritableDirectBlock{
		Version: 0, HeapHeaderAddress: headerAddr, BlockOffset: childOff, Size: 512,
		Objects: make([]byte, 512), ChecksumEnabled: true,
	}
	copy(dblk.Objects[tbl.overhead:], obj)
	dbImg, err := fh.encodeDirectBlock(dblk, sb)
	require.NoError(t, err)

	child, err := fh.newIndirectBlock(childOff, childRows, tbl)
	require.NoError(t, err)
	child.Header.HeapHeaderAddr = headerAddr
	child.children[0] = heapChild{direct: dblk}
	child.ChildAddresses[0] = dblockAddr
	childImg, err := child.encode(sb, tbl.offSize)
	require.NoError(t, err)

	root, err := fh.newIndirectBlock(0, rootRows, tbl)
	require.NoError(t, err)
	root.Header.HeapHeaderAddr = headerAddr
	root.children[9*tbl.width] = heapChild{indirect: child}
	root.ChildAddresses[9*tbl.width] = childAddr
	rootImg, err := root.encode(sb, tbl.offSize)
	require.NoError(t, err)

	span, err := tbl.rootSpan(rootRows)
	require.NoError(t, err)
	total, err := tbl.totalFree(rootRows)
	require.NoError(t, err)
	fh.Header.CurrentNumRows = uint16(rootRows)
	fh.Header.RootBlockAddress = rootAddr
	fh.Header.NumManagedObjects = 1
	fh.Header.AllocatedManagedSpace = 512
	fh.Header.ManagedSpaceSize = span
	fh.Header.FreeSpace = total - uint64(len(obj))
	fh.Header.ManagedSpaceOffset = childOff + 512

	img := newFlatFile()
	img.data = make([]byte, dblockAddr+512)
	copy(img.data[headerAddr:], fh.encodeHeader(sb))
	copy(img.data[rootAddr:], rootImg)
	copy(img.data[childAddr:], childImg)
	copy(img.data[dblockAddr:], dbImg)
	id := fh.encodeHeapID(childOff+tbl.overhead, uint64(len(obj)))
	return img, headerAddr, id
}

// TestFractalHeap_NestedChildAllocation: a loaded heap whose block iterator
// is inside a child indirect block allocates the next direct block there:
// an object too large for the child's first block takes row 0, column 1 of
// the child.
func TestFractalHeap_NestedChildAllocation(t *testing.T) {
	sb := testSuperblock8()
	img, headerAddr, id := ircNestedHeapImage(t)
	heap := ircSmallHeap()
	require.NoError(t, heap.LoadFromFile(img, headerAddr, sb))
	_, err := heap.AdoptObjects([][]byte{id})
	require.NoError(t, err)
	got, err := heap.GetObject(id)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{0xAB}, 100), got)

	data := bytes.Repeat([]byte{0xCD}, 400)
	id2, err := heap.InsertObject(data)
	require.NoError(t, err)
	require.Equal(t, uint64(524288+512+21), managedIDOffset(id2, heap.Header.HeapOffsetSize),
		"the new direct block sits at row 0, column 1 of the child indirect block")
	require.Len(t, heap.directByOff, 2)
	require.Equal(t, uint64(524288+512+512), heap.Header.ManagedSpaceOffset,
		"the iterator advances past the new block")
	require.Equal(t, uint64(2), heap.Header.NumManagedObjects)

	require.NoError(t, heap.WriteAt(img, &mockAllocator{nextAddr: 1 << 20}, sb))
	rh, err := core.OpenFractalHeap(img, sb, headerAddr)
	require.NoError(t, err)
	for _, tc := range []struct {
		id   []byte
		want []byte
	}{{id, bytes.Repeat([]byte{0xAB}, 100)}, {id2, data}} {
		got, err := rh.Object(tc.id)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

// TestFractalHeap_NestedChildGrowth fills the direct rows of a C-parameter
// heap (rows 0-8, 512 to 65536 bytes) with objects sized so every block is
// filled in turn; the next insert walks down into an indefinite indirect
// entry of row 9, creates a seven-row child indirect block there and
// allocates in the child's row 5 (8 KiB blocks, the smallest that holds a
// 4096-byte managed object), recording first-row sections for the child's
// skipped rows. Further inserts fill that child and walk up to create a
// second child in row 9, column 1. Every object reads back through the core
// reader and the heap reloads.
func TestFractalHeap_NestedChildGrowth(t *testing.T) {
	sb := testSuperblock8()
	heap := ircCParamHeap(t)
	tbl := heap.table
	var ids, objs [][]byte
	insert := func(size int) []byte {
		data := bytes.Repeat([]byte{byte(len(objs)%251 + 1)}, size)
		id, err := heap.InsertObject(data)
		require.NoErrorf(t, err, "insert object %d of %d bytes", len(objs), size)
		ids = append(ids, id)
		objs = append(objs, data)
		return id
	}
	// Rows 0-8, four blocks each: rows whose blocks hold a managed object
	// exactly are filled with that object; larger rows take as many 4096-byte
	// objects as fit (the rest stays a free extent too small for one).
	for row := 0; row <= 8; row++ {
		blockSize := tbl.rowBlockSize[row]
		free := blockSize - tbl.overhead
		req := min(free, uint64(4096))
		count := free / req
		for col := 0; col < int(tbl.width); col++ {
			for k := uint64(0); k < count; k++ {
				insert(int(req))
			}
		}
	}
	require.Equal(t, uint16(16), heap.Header.CurrentNumRows, "the root doubled to hold row 8")
	require.Len(t, heap.directByOff, 36, "nine direct rows of four blocks")
	require.Nil(t, heap.RootIndirectBlock.children[9*tbl.width].indirect, "no child indirect block yet")

	firstChild := insert(4096)
	child := heap.RootIndirectBlock.children[9*tbl.width].indirect
	require.NotNil(t, child, "the object in row 9 creates its child indirect block")
	require.Equal(t, uint16(7), child.Header.NumRows)
	require.Equal(t, uint64(524288), child.Header.BlockOffset)
	require.Equal(t, uint64(524288+32768+21), managedIDOffset(firstChild, heap.Header.HeapOffsetSize),
		"the object takes the child's row 5 (8 KiB blocks), skipping its rows 0-4")
	require.Len(t, child.children, 7*4)
	require.NotNil(t, child.children[5*4].direct)
	require.Equal(t, 5, len(filterRowSections(heap.rowSections, 524288)),
		"the child's skipped rows 0-4 are first-row sections of the child")
	require.Equal(t, uint64(32768), tbl.rowBlockOff[5], "the child's row 5 offset is the global row 5 offset")

	// Fill the child: row 5 takes one 4096-byte object per 8 KiB block, row 6
	// three per 16 KiB block. The following object walks up to root row 9,
	// column 1 and creates the second child indirect block there.
	filled := 0
	for heap.RootIndirectBlock.children[9*tbl.width+1].indirect == nil {
		insert(4096)
		filled++
		require.Lessf(t, filled, 64, "second child indirect block was not created")
	}
	second := heap.RootIndirectBlock.children[9*tbl.width+1].indirect
	require.Equal(t, uint16(7), second.Header.NumRows)
	require.Equal(t, uint64(524288+131072), second.Header.BlockOffset)
	require.NotNil(t, second.children[5*4].direct)

	img, headerAddr := ircWriteHeap(t, heap)
	rh, err := core.OpenFractalHeap(img, sb, headerAddr)
	require.NoError(t, err)
	for i, id := range ids {
		got, err := rh.Object(id)
		require.NoErrorf(t, err, "core reader object %d", i)
		require.Equal(t, objs[i], got)
	}

	loaded := ircCParamHeap(t)
	require.NoError(t, loaded.LoadFromFile(img, headerAddr, sb))
	_, err = loaded.AdoptObjects(ids)
	require.NoError(t, err)
	require.Equal(t, len(ids), int(loaded.Header.NumManagedObjects))
	require.NotNil(t, loaded.findIndirectBlock(524288))
	require.NotNil(t, loaded.findIndirectBlock(524288+131072))
	require.Equal(t, 5, len(filterRowSections(loaded.rowSections, 524288)))
	require.Equal(t, 5, len(filterRowSections(loaded.rowSections, 524288+131072)))
}

// filterRowSections returns the first-row sections of the indirect block at
// blockOff.
func filterRowSections(sections []heapFreeSection, blockOff uint64) []heapFreeSection {
	var out []heapFreeSection
	for _, s := range sections {
		if s.typ == fsHeapSectionFirstRow && s.iblockOff == blockOff {
			out = append(out, s)
		}
	}
	return out
}

// TestFractalHeap_RowSectionsCreatedOnSkip inserts a 3000-byte object into a
// heap whose root direct block is full: the root grows to five rows and the
// object takes a 4 KiB block in row 4, leaving the skipped slots of rows 0-3
// as first-row sections sized as one block of their row. A later 100-byte
// object is allocated out of the best-fit row section (row 0, column 1),
// creating a direct block there.
func TestFractalHeap_RowSectionsCreatedOnSkip(t *testing.T) {
	sb := testSuperblock8()
	heap := ircCParamHeap(t)
	tbl := heap.table
	ids := make([][]byte, 0, 6)
	for i := 0; i < 4; i++ {
		id, err := heap.InsertObject(bytes.Repeat([]byte{byte(i + 1)}, 100))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	bigID, err := heap.InsertObject(bytes.Repeat([]byte{0xAA}, 3000))
	require.NoError(t, err)
	ids = append(ids, bigID)
	require.Equal(t, uint16(5), heap.Header.CurrentNumRows)
	require.Equal(t, uint64(16384+21), managedIDOffset(bigID, heap.Header.HeapOffsetSize))

	want := []heapFreeSection{
		{offset: 512, size: 491, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 0, col: 1, nentries: 3},
		{offset: 2048, size: 491, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 1, col: 0, nentries: 4},
		{offset: 4096, size: 1003, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 2, col: 0, nentries: 4},
		{offset: 8192, size: 2027, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 3, col: 0, nentries: 4},
	}
	require.Equal(t, want, heap.rowSections, "one first-row section per skipped row, sized as one block")
	require.Equal(t, tbl.rowBlockSize[4], uint64(4096))

	smallID, err := heap.InsertObject(bytes.Repeat([]byte{0xBB}, 100))
	require.NoError(t, err)
	ids = append(ids, smallID)
	require.Equal(t, uint64(512+21), managedIDOffset(smallID, heap.Header.HeapOffsetSize),
		"the small object is allocated out of the row 0, column 1 section")
	require.Equal(t, heapFreeSection{offset: 1024, size: 491, typ: fsHeapSectionFirstRow, iblockOff: 0,
		row: 0, col: 2, nentries: 2}, heap.rowSections[0], "the section shrinks past the allocated slot")

	img, headerAddr := ircWriteHeap(t, heap)
	rh, err := core.OpenFractalHeap(img, sb, headerAddr)
	require.NoError(t, err)
	for i, id := range ids {
		got, err := rh.Object(id)
		require.NoErrorf(t, err, "core reader object %d", i)
		require.NotEmpty(t, got)
	}

	loaded := ircCParamHeap(t)
	require.NoError(t, loaded.LoadFromFile(img, headerAddr, sb))
	_, err = loaded.AdoptObjects(ids)
	require.NoError(t, err)
	require.Len(t, loaded.rowSections, 4, "the shrunk row 0 section plus rows 1-3")
	require.Equal(t, uint16(2), loaded.rowSections[0].col)
	require.Equal(t, uint16(2), loaded.rowSections[0].nentries)
}

// TestFractalHeap_IndirectRootFreeSpaceCorruption loads the four-object
// indirect heap and corrupts its free-space manager and block tree in turn;
// every case is reported as corruption or as unsupported valid HDF5.
func TestFractalHeap_IndirectRootFreeSpaceCorruption(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	probe := ircLoad(t, base, headerAddr, ids)
	require.NotNil(t, probe.fsMeta)
	fs := probe.fsMeta
	require.Len(t, fs.sections, 4)
	require.Equal(t, 4*241, int(fs.totalSpace))
	fsHdrSize := int(fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize)))
	require.Equal(t, 82, fsHdrSize)

	mutate := func(edit func(img []byte)) *flatFile {
		img := newFlatFile()
		img.data = bytes.Clone(base.data)
		edit(img.data)
		return img
	}
	load := func(img *flatFile) error {
		h := ircSmallHeap()
		return h.LoadFromFile(img, headerAddr, sb)
	}
	reseal := func(img []byte, addr uint64, size int) {
		n := int(addr) + size - heapChecksumSize
		binary.LittleEndian.PutUint32(img[n:], core.JenkinsChecksum(img[addr:n]))
	}

	t.Run("free-space header checksum", func(t *testing.T) {
		img := mutate(func(b []byte) { b[fs.headerAddr+8] ^= 0xFF })
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "free-space manager header")
		require.Contains(t, err.Error(), "checksum")
	})

	t.Run("free-space header signature", func(t *testing.T) {
		img := mutate(func(b []byte) { copy(b[fs.headerAddr:], "XXXX") })
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "signature")
	})

	t.Run("ghost count disagrees with the sections", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[fs.headerAddr+30:], 1)
			reseal(b, fs.headerAddr, fsHdrSize)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "counts 4 sections, 4 serializable and 1 ghost")
	})

	t.Run("address space disagrees with the heap", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint16(b[fs.headerAddr+44:], 31)
			reseal(b, fs.headerAddr, fsHdrSize)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "address space")
	})

	t.Run("tracked total disagrees with the sections", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[fs.headerAddr+6:], fs.totalSpace+1)
			reseal(b, fs.headerAddr, fsHdrSize)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "sections total")
	})

	t.Run("section info checksum", func(t *testing.T) {
		img := mutate(func(b []byte) { b[fs.sectAddr+16] ^= 0xFF })
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "free-space sections")
	})

	t.Run("section outside the direct blocks", func(t *testing.T) {
		img := mutate(func(b []byte) {
			// The first section's offset field sits after the FSSE prefix and
			// the first group header (count 1 byte, size 2 bytes).
			binary.LittleEndian.PutUint32(b[fs.sectAddr+13+3:], 2048+21)
			reseal(b, fs.sectAddr, int(fs.sectSize))
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "outside the heap's direct blocks")
	})

	t.Run("section overlaps a live object", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint32(b[fs.sectAddr+13+3:], 21)
			reseal(b, fs.sectAddr, int(fs.sectSize))
		})
		h := ircSmallHeap()
		require.NoError(t, h.LoadFromFile(img, headerAddr, sb))
		_, err := h.AdoptObjects(ids)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "overlaps a live heap object")
	})

	t.Run("truncated free-space sections", func(t *testing.T) {
		img := mutate(func(_ []byte) {})
		img.data = img.data[:fs.sectAddr+10]
		err := load(img)
		require.Error(t, err)
	})

	t.Run("truncated indirect block", func(t *testing.T) {
		img := mutate(func(_ []byte) {})
		img.data = img.data[:probe.Header.RootBlockAddress+10]
		err := load(img)
		require.Error(t, err)
	})

	t.Run("indirect block heap offset", func(t *testing.T) {
		rootAddr := probe.Header.RootBlockAddress
		img := mutate(func(b []byte) {
			// Indirect block prefix: FHIB, version, heap header address (8),
			// then the block offset (offSize 4 bytes, little-endian).
			binary.LittleEndian.PutUint32(b[rootAddr+13:], 4096)
			size := probe.indirectBlockSize(uint64(probe.Header.CurrentNumRows), probe.table)
			n := int(rootAddr) + int(size) - heapChecksumSize
			binary.LittleEndian.PutUint32(b[n:], core.JenkinsChecksum(b[rootAddr:n]))
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "has heap offset 4096")
	})
}

// TestFractalHeap_FirstRowSectionParsed: a free-space manager whose section
// info holds a serialized first-row section (type 1, written by C when it
// skips block slots) loads; the section is validated against the block tree,
// preserved on a rewrite, and a best-fit insert can allocate a direct block
// out of it.
func TestFractalHeap_FirstRowSectionParsed(t *testing.T) {
	sb := testSuperblock8()
	// Five 250-byte objects fill row 0 and take row 1, column 0; the root
	// indirect block has two rows and row 1, columns 1-3 are undefined.
	heap := ircSmallHeap()
	ids := make([][]byte, 0, 5)
	for i := 0; i < 5; i++ {
		id, err := heap.InsertObject(ircObject(i))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.Equal(t, uint16(2), heap.Header.CurrentNumRows)
	require.Nil(t, heap.RootIndirectBlock.children[1*4+1].direct)
	base, headerAddr := ircWriteHeap(t, heap)
	probe := ircSmallHeap()
	require.NoError(t, probe.LoadFromFile(base, headerAddr, sb))
	fs := probe.fsMeta
	require.NotNil(t, fs)
	require.Len(t, fs.sections, 5)

	// New section info: one group of five 241-byte single sections (the five
	// blocks) and one 491-byte first-row section for row 1, column 1.
	const rowSec = uint64(2048 + 512)
	sectImg := make([]byte, 0, 13+3+5*5+3+15+4)
	sectImg = append(sectImg, fsHeapSectionSignature...)
	sectImg = append(sectImg, fsHeapVersion)
	sectImg = binary.LittleEndian.AppendUint64(sectImg, fs.headerAddr)
	sectImg = append(sectImg, 5, 241, 0) // five single sections of 241 bytes
	for _, off := range []uint32{271, 783, 1295, 1807, 2048 + 271} {
		sectImg = binary.LittleEndian.AppendUint32(sectImg, off)
		sectImg = append(sectImg, fsHeapSectionSingle)
	}
	sectImg = append(sectImg, 1) // one first-row section of 491 bytes
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 491)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, uint32(rowSec))
	sectImg = append(sectImg, fsHeapSectionFirstRow)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, 0) // indirect block offset
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 1) // row
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 1) // column
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 1) // entries
	sectImg = binary.LittleEndian.AppendUint32(sectImg, core.JenkinsChecksum(sectImg))

	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	newSectAddr := uint64(len(img.data) + 64)
	img.data = append(img.data, make([]byte, newSectAddr-uint64(len(img.data)))...)
	img.data = append(img.data, sectImg...)
	fsHdrSize := int(fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize)))
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+6:], 5*241+491)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+14:], 6)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+22:], 6)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+54:], newSectAddr)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+62:], uint64(len(sectImg)))
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+70:], uint64(len(sectImg)))
	n := int(fs.headerAddr) + fsHdrSize - heapChecksumSize
	binary.LittleEndian.PutUint32(img.data[n:], core.JenkinsChecksum(img.data[fs.headerAddr:n]))

	loaded := ircLoad(t, img, headerAddr, ids)
	require.NotNil(t, loaded.fsMeta)
	require.True(t, loaded.fsMeta.hasRowSect)
	require.Equal(t, 1, loaded.fsMeta.rowSectCount)
	require.Len(t, loaded.fsMeta.sections, 6)
	require.Len(t, loaded.rowSections, 1)
	require.Equal(t, rowSec, loaded.rowSections[0].offset)
	require.Equal(t, uint64(491), loaded.rowSections[0].size)

	// A 400-byte object fits no 241-byte single hole; the 491-byte row
	// section provides the direct block of row 1, column 1.
	rowObj := bytes.Repeat([]byte{0xEE}, 400)
	id, err := loaded.InsertObject(rowObj)
	require.NoError(t, err)
	require.Equal(t, rowSec+21, managedIDOffset(id, loaded.Header.HeapOffsetSize))
	require.Empty(t, loaded.rowSections, "the single-entry row section is consumed")
	got, err := loaded.GetObject(id)
	require.NoError(t, err)
	require.Equal(t, rowObj, got)

	require.NoError(t, loaded.WriteAt(img, &mockAllocator{nextAddr: 1 << 20}, sb))
	again := ircLoad(t, img, headerAddr, append(ids, id))
	require.NotNil(t, again.fsMeta)
	require.False(t, again.fsMeta.hasRowSect, "no unallocated slot remains")
	require.Len(t, again.fsMeta.sections, 6, "the new block's 91-byte hole joins the five 241-byte holes")
	require.Equal(t, 5*241+91, int(again.fsMeta.totalSpace))
}

// TestFractalHeap_MultiRowRowSectionExpanded checks that a serialized
// first-row section spanning several rows (as C writes it) expands to one
// section per row with the ghost row count C reconstructs, and that a wrong
// ghost count is corruption.
func TestFractalHeap_MultiRowRowSectionExpanded(t *testing.T) {
	heap := ircCParamHeap(t)
	tbl := heap.table
	// Rows 0 (from column 1) to 3 of the root: capacities 491, 491, 1003, 2027.
	const total = 491 + 491 + 1003 + 2027
	mk := func(ghost uint64) *heapFreeSpace {
		return &heapFreeSpace{
			totalSpace: total, ghostCount: ghost, serialCount: 1, totalCount: 1 + ghost,
			maxSectSize: tbl.maxDirect, maxSectAddr: heap.Header.MaxHeapSize,
			sections: []heapFreeSection{{
				offset: 512, size: 491, typ: fsHeapSectionFirstRow,
				iblockOff: 0, row: 0, col: 1, nentries: 15,
			}},
		}
	}
	fs := mk(3)
	require.NoError(t, fs.expandSections(tbl))
	require.Len(t, fs.sections, 4)
	want := []heapFreeSection{
		{offset: 512, size: 491, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 0, col: 1, nentries: 3},
		{offset: 2048, size: 491, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 1, col: 0, nentries: 4},
		{offset: 4096, size: 1003, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 2, col: 0, nentries: 4},
		{offset: 8192, size: 2027, typ: fsHeapSectionFirstRow, iblockOff: 0, row: 3, col: 0, nentries: 4},
	}
	require.Equal(t, want, fs.sections)

	err := mk(0).expandSections(tbl)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "counts 0 ghost sections, its row sections imply 3")

	bad := mk(3)
	bad.sections[0].size = 241
	err = bad.expandSections(tbl)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "its first direct row holds 491 bytes")

	badOff := mk(3)
	badOff.sections[0].offset = 1024
	err = badOff.expandSections(tbl)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "places its first entry at 512")
}

// TestFractalHeap_RowSectionOverAllocatedSlot: a row section that names a
// slot holding a direct block is corruption, refused when the heap loads.
func TestFractalHeap_RowSectionOverAllocatedSlot(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	probe := ircLoad(t, base, headerAddr, ids)
	fs := probe.fsMeta

	// Replace the manager with one single section and one row section that
	// names row 0, column 0, which holds the root direct block.
	sectImg := make([]byte, 0, 13+3+5+15+4)
	sectImg = append(sectImg, fsHeapSectionSignature...)
	sectImg = append(sectImg, fsHeapVersion)
	sectImg = binary.LittleEndian.AppendUint64(sectImg, fs.headerAddr)
	sectImg = append(sectImg, 1, 241, 0)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, 271)
	sectImg = append(sectImg, fsHeapSectionSingle, 1)
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 491)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, 0)
	sectImg = append(sectImg, fsHeapSectionFirstRow)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, 0)
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 0)
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 0)
	sectImg = binary.LittleEndian.AppendUint16(sectImg, 1)
	sectImg = binary.LittleEndian.AppendUint32(sectImg, core.JenkinsChecksum(sectImg))

	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	newSectAddr := uint64(len(img.data) + 64)
	img.data = append(img.data, make([]byte, newSectAddr-uint64(len(img.data)))...)
	img.data = append(img.data, sectImg...)
	fsHdrSize := int(fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize)))
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+6:], 241+491)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+14:], 2)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+22:], 2)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+54:], newSectAddr)
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+62:], uint64(len(sectImg)))
	binary.LittleEndian.PutUint64(img.data[fs.headerAddr+70:], uint64(len(sectImg)))
	n := int(fs.headerAddr) + fsHdrSize - heapChecksumSize
	binary.LittleEndian.PutUint32(img.data[n:], core.JenkinsChecksum(img.data[fs.headerAddr:n]))

	h := ircSmallHeap()
	err := h.LoadFromFile(img, headerAddr, sb)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "covers allocated block slot 0")
}

// TestFractalHeap_IndirectRootFreeSpaceHeaderCorruption covers the remaining
// free-space manager inconsistencies the loader refuses.
func TestFractalHeap_IndirectRootFreeSpaceHeaderCorruption(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, _, _ := ircFourObjectHeap(t)
	probe := ircSmallHeap()
	require.NoError(t, probe.LoadFromFile(base, headerAddr, sb))
	fs := probe.fsMeta
	require.NotNil(t, fs)
	fsHdrSize := int(fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize)))

	mutate := func(edit func(img []byte)) *flatFile {
		img := newFlatFile()
		img.data = bytes.Clone(base.data)
		edit(img.data)
		return img
	}
	load := func(img *flatFile) error {
		h := ircSmallHeap()
		return h.LoadFromFile(img, headerAddr, sb)
	}
	resealFS := func(b []byte) {
		n := int(fs.headerAddr) + fsHdrSize - heapChecksumSize
		binary.LittleEndian.PutUint32(b[n:], core.JenkinsChecksum(b[fs.headerAddr:n]))
	}
	resealSects := func(b []byte) {
		n := int(fs.sectAddr+fs.sectSize) - heapChecksumSize
		binary.LittleEndian.PutUint32(b[n:], core.JenkinsChecksum(b[fs.sectAddr:n]))
	}

	t.Run("section count disagrees with serializable count", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[fs.headerAddr+14:], 3)
			resealFS(b)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "counts 3 sections")
	})

	t.Run("max section size disagrees with the heap", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[fs.headerAddr+46:], 256)
			resealFS(b)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "max section size 256")
	})

	t.Run("undefined section address with sections", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[fs.headerAddr+54:], ^uint64(0))
			resealFS(b)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "has 4 sections at")
	})

	t.Run("invalid section type", func(t *testing.T) {
		img := mutate(func(b []byte) {
			// Prefix 13 bytes, first group header 3 bytes, first entry's
			// offset 4 bytes, then the section type.
			b[fs.sectAddr+13+3+4] = 2
			resealSects(b)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "unsupported type 2")
	})

	t.Run("overlapping sections", func(t *testing.T) {
		img := mutate(func(b []byte) {
			// The second entry's offset (the first is the group header).
			binary.LittleEndian.PutUint32(b[fs.sectAddr+13+3+5:], 271)
			resealSects(b)
		})
		err := load(img)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "free-space sections overlap at heap offset 271")
	})
}

// TestFractalHeap_AccountingCorruption: the header statistics a loaded heap
// declares must agree with its block tree, doubling table and live objects.
func TestFractalHeap_AccountingCorruption(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	mutate := func(edit func(img []byte)) *flatFile {
		img := newFlatFile()
		img.data = bytes.Clone(base.data)
		edit(img.data)
		return img
	}
	// Header field offsets for 8-byte lengths and addresses: free space at
	// 38, managed space size at 46, allocated size at 54, iterator offset at
	// 62, object count at 70.
	resealHeader := func(b []byte) {
		n := int(headerAddr) + 22 + 12*int(sb.LengthSize) + 3*int(sb.OffsetSize)
		binary.LittleEndian.PutUint32(b[n:], core.JenkinsChecksum(b[headerAddr:n]))
	}

	t.Run("managed space size", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[headerAddr+46:], 4096)
			resealHeader(b)
		})
		h := ircSmallHeap()
		err := h.LoadFromFile(img, headerAddr, sb)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "managed space")
	})

	t.Run("allocated managed space", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[headerAddr+54:], 1024)
			resealHeader(b)
		})
		h := ircSmallHeap()
		err := h.LoadFromFile(img, headerAddr, sb)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "allocated managed space")
	})

	t.Run("block iterator offset", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[headerAddr+62:], 100)
			resealHeader(b)
		})
		h := ircSmallHeap()
		err := h.LoadFromFile(img, headerAddr, sb)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "not on a direct block slot boundary")
	})

	t.Run("free space disagrees with live objects", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[headerAddr+30:], 1)
			resealHeader(b)
		})
		h := ircSmallHeap()
		require.NoError(t, h.LoadFromFile(img, headerAddr, sb))
		_, err := h.AdoptObjects(ids)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "header records 1 bytes of free space")
	})

	t.Run("object count disagrees with the live IDs", func(t *testing.T) {
		img := mutate(func(b []byte) {
			binary.LittleEndian.PutUint64(b[headerAddr+70:], 3)
			resealHeader(b)
		})
		h := ircSmallHeap()
		require.NoError(t, h.LoadFromFile(img, headerAddr, sb))
		_, err := h.AdoptObjects(ids)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "counts 3 managed objects")
	})

	t.Run("huge object ID is unsupported", func(t *testing.T) {
		hugeID := slicesClone(ids[0])
		hugeID[0] = 0x10 // heap ID type huge
		heap := ircSmallHeap()
		require.NoError(t, heap.LoadFromFile(base, headerAddr, sb))
		_, err := heap.AdoptObjects([][]byte{hugeID})
		require.ErrorIs(t, err, utils.ErrNotSupported)
		require.Contains(t, err.Error(), "huge or tiny object")
	})
}

func slicesClone(b []byte) []byte { return append([]byte(nil), b...) }

// errInjectedWrite is the error failAtWriter returns on its chosen write.
var errInjectedWrite = errors.New("injected write failure")

// failAtWriter fails the nth WriteAtAddress call and forwards the others.
type failAtWriter struct {
	flat   *flatFile
	failAt int
	calls  int
}

func (w *failAtWriter) WriteAtAddress(data []byte, address uint64) error {
	w.calls++
	if w.calls == w.failAt {
		return errInjectedWrite
	}
	return w.flat.WriteAtAddress(data, address)
}

// TestFractalHeap_WriteAtFailureKeepsHeader: a WriteAt that fails at any
// write returns the error and never publishes a new heap header: the header
// is written last, after the direct blocks, the free-space manager and the
// indirect blocks.
func TestFractalHeap_WriteAtFailureKeepsHeader(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	hdrLen := 22 + 12*int(sb.LengthSize) + 3*int(sb.OffsetSize) + 4

	// The fifth object grows the root indirect block from one row to two: one
	// new direct block, four rewritten direct blocks, the fresh free-space
	// sections and header, the new root indirect block and the heap header on
	// disk last.
	writes := 1 + 4 + 2 + 1 + 1
	for failAt := 1; failAt <= writes; failAt++ {
		img := newFlatFile()
		img.data = bytes.Clone(base.data)
		loaded := ircLoad(t, img, headerAddr, ids)
		_, err := loaded.InsertObject(ircObject(4))
		require.NoError(t, err)

		w := &failAtWriter{flat: img, failAt: failAt}
		err = loaded.WriteAt(w, &mockAllocator{nextAddr: 1 << 20}, sb)
		require.ErrorIsf(t, err, errInjectedWrite, "failure at write %d", failAt)
		require.Equalf(t, failAt, w.calls, "writes before failing at %d", failAt)
		require.Equalf(t, base.data[headerAddr:headerAddr+uint64(hdrLen)],
			img.data[headerAddr:headerAddr+uint64(hdrLen)], "heap header after failure at write %d", failAt)

		// The old heap still loads, adopts its live objects and takes a
		// read-modify-write: the new root, direct block, free-space header
		// and sections were written to fresh addresses and the old header,
		// root and manager blocks are untouched.
		reopened := ircSmallHeap()
		require.NoErrorf(t, reopened.LoadFromFile(img, headerAddr, sb),
			"old heap loads after failure at write %d", failAt)
		_, err = reopened.AdoptObjects(ids)
		require.NoErrorf(t, err, "old heap adopts after failure at write %d", failAt)
		nextID, err := reopened.InsertObject(ircObject(9))
		require.NoError(t, err)
		require.NoErrorf(t, reopened.WriteAt(img, &mockAllocator{nextAddr: 2 << 20}, sb),
			"RMW after failure at write %d", failAt)
		gotObj, err := reopened.GetObject(nextID)
		require.NoError(t, err)
		require.Equal(t, ircObject(9), gotObj)
	}

	// The same rewrite without a failure publishes the new header and reads
	// back through the core reader.
	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	loaded := ircLoad(t, img, headerAddr, ids)
	_, err := loaded.InsertObject(ircObject(4))
	require.NoError(t, err)
	require.NoError(t, loaded.WriteAt(img, &mockAllocator{nextAddr: 1 << 20}, sb))
	require.NotEqual(t, base.data[headerAddr:headerAddr+uint64(hdrLen)],
		img.data[headerAddr:headerAddr+uint64(hdrLen)], "a successful write publishes the new header")
}

// freeingAllocator records every block freed after a heap write and can be
// told to fail the nth allocation.
type freeingAllocator struct {
	mockAllocator
	freed  []heapObsoleteBlock
	failAt int
	calls  int
}

func (a *freeingAllocator) Allocate(size uint64) (uint64, error) {
	a.calls++
	if a.failAt > 0 && a.calls == a.failAt {
		return 0, errors.New("injected allocation failure")
	}
	return a.mockAllocator.Allocate(size)
}

func (a *freeingAllocator) Free(offset, size uint64) error {
	a.freed = append(a.freed, heapObsoleteBlock{addr: offset, size: size})
	return nil
}

// TestFractalHeap_ObsoleteBlocksFreedAfterWrite: growing the loaded root
// indirect block and replacing the free-space manager (a fresh FSHD header
// and a fresh FSSE section image on every rewrite, so the loaded manager
// stays untouched until the new heap header is published) return the
// superseded file blocks to the allocator once the new heap header is
// written; nothing the new header points at is freed.
func TestFractalHeap_ObsoleteBlocksFreedAfterWrite(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)
	img := newFlatFile()
	img.data = bytes.Clone(base.data)
	loaded := ircLoad(t, img, headerAddr, ids)
	oldRoot := loaded.Header.RootBlockAddress
	oldFS := loaded.fsMeta.headerAddr
	oldFSAddr, oldFSAlloc := loaded.fsMeta.headerAddr, fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize))
	oldSect, oldSectSize := loaded.fsMeta.sectAddr, loaded.fsMeta.allocSectSz
	_, err := loaded.InsertObject(ircObject(4))
	require.NoError(t, err)

	alloc := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}}
	require.NoError(t, loaded.WriteAt(img, alloc, sb))
	require.NotEqual(t, oldRoot, loaded.Header.RootBlockAddress, "the root indirect block was rewritten")
	require.NotNil(t, loaded.fsMeta)
	require.NotEqual(t, oldFS, loaded.fsMeta.headerAddr, "the free-space header gets a fresh allocation")
	require.NotEqual(t, oldSect, loaded.fsMeta.sectAddr, "the free-space section image gets a fresh allocation")

	freed := append([]heapObsoleteBlock(nil), alloc.freed...)
	require.Contains(t, freed, heapObsoleteBlock{addr: oldRoot, size: loaded.indirectBlockSize(1, loaded.table)})
	require.Contains(t, freed, heapObsoleteBlock{addr: oldFSAddr, size: oldFSAlloc})
	require.Contains(t, freed, heapObsoleteBlock{addr: oldSect, size: oldSectSize})
	for _, b := range freed {
		require.NotEqualf(t, loaded.Header.RootBlockAddress, b.addr, "the new root block is not freed")
		require.NotEqualf(t, loaded.fsMeta.headerAddr, b.addr, "the new free-space header is not freed")
		require.NotEqualf(t, loaded.fsMeta.sectAddr, b.addr, "the new free-space sections are not freed")
	}

	// A second rewrite allocates another manager and frees the previous one's
	// header and section image; the loaded root is not superseded again.
	firstFS, firstFSAlloc := loaded.fsMeta.headerAddr, fsHeaderSize(int(sb.LengthSize), int(sb.OffsetSize))
	firstSect, firstSectSize := loaded.fsMeta.sectAddr, loaded.fsMeta.allocSectSz
	root := loaded.Header.RootBlockAddress
	_, err = loaded.InsertObject(ircObject(5))
	require.NoError(t, err)
	second := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 2 << 20}}
	require.NoError(t, loaded.WriteAt(img, second, sb))
	require.NotEqual(t, firstFS, loaded.fsMeta.headerAddr)
	require.NotEqual(t, firstSect, loaded.fsMeta.sectAddr)
	require.Contains(t, second.freed, heapObsoleteBlock{addr: firstFS, size: firstFSAlloc})
	require.Contains(t, second.freed, heapObsoleteBlock{addr: firstSect, size: firstSectSize})
	for _, b := range second.freed {
		require.NotEqualf(t, loaded.fsMeta.headerAddr, b.addr, "the new free-space header is not freed")
		require.NotEqualf(t, loaded.fsMeta.sectAddr, b.addr, "the new free-space sections are not freed")
		require.NotEqualf(t, root, b.addr, "the unchanged root is not freed")
		require.NotEqualf(t, oldRoot, b.addr, "the loaded root is freed once")
		require.NotEqualf(t, oldFSAddr, b.addr, "the loaded free-space header is freed once")
		require.NotEqualf(t, oldSect, b.addr, "the loaded sections are freed once")
	}
}

// heapShape is a comparable snapshot of the heap's in-memory state.
type heapShape struct {
	header       WritableHeapHeader
	rootAddr     uint64
	rootRows     uint16
	rootEntries  []uint64
	blocks       map[uint64]uint64 // heap offset -> address
	blockBytes   map[uint64]string // heap offset -> full object image
	blockFree    map[uint64][]heapExtent
	rowSections  []heapFreeSection
	fsHeaderAddr uint64
	fsSectAddr   uint64
	fsTotal      uint64
}

func takeHeapShape(fh *WritableFractalHeap) heapShape {
	s := heapShape{
		header:      *fh.Header,
		rootAddr:    fh.Header.RootBlockAddress,
		rootRows:    fh.Header.CurrentNumRows,
		blocks:      map[uint64]uint64{},
		blockBytes:  map[uint64]string{},
		blockFree:   map[uint64][]heapExtent{},
		rowSections: append([]heapFreeSection(nil), fh.rowSections...),
	}
	if fh.RootIndirectBlock != nil {
		s.rootEntries = append([]uint64(nil), fh.RootIndirectBlock.ChildAddresses...)
	}
	for off, blk := range fh.directByOff {
		s.blocks[off] = blk.addr
		s.blockBytes[off] = string(blk.Objects)
		s.blockFree[off] = append([]heapExtent(nil), blk.free...)
	}
	if fh.fsMeta != nil {
		s.fsHeaderAddr = fh.fsMeta.headerAddr
		s.fsSectAddr = fh.fsMeta.sectAddr
		s.fsTotal = fh.fsMeta.totalSpace
	}
	return s
}

// TestFractalHeap_AllocationFailureLeavesHeapAndAllocator: when a write plan
// cannot allocate one of its blocks, the error is returned before any byte
// is written, the heap's in-memory shape is exactly what it was, and every
// block the plan had allocated is handed back to the allocator.
func TestFractalHeap_AllocationFailureLeavesHeapAndAllocator(t *testing.T) {
	sb := testSuperblock8()
	base, headerAddr, ids, _ := ircFourObjectHeap(t)

	// Growing the root from one row to two allocates the new direct block,
	// the new root indirect block, the free-space header and the free-space
	// section image: four allocations in all.
	for failAt := 1; failAt <= 4; failAt++ {
		img := newFlatFile()
		img.data = bytes.Clone(base.data)
		loaded := ircLoad(t, img, headerAddr, ids)
		_, err := loaded.InsertObject(ircObject(4))
		require.NoError(t, err)
		// A read-modify-write reloads the heap state that existed in the
		// file; capture it through a fresh load so the inserted object is not
		// part of the comparison base.
		before := takeHeapShape(loaded)

		alloc := &freeingAllocator{mockAllocator: mockAllocator{nextAddr: 1 << 20}, failAt: failAt}
		writer := &failAtWriter{flat: img, failAt: -1}
		err = loaded.WriteAt(writer, alloc, sb)
		require.Errorf(t, err, "allocation %d", failAt)
		require.Contains(t, err.Error(), "injected allocation failure")
		require.Zero(t, writer.calls, "no byte is written when planning fails")
		require.Equal(t, before, takeHeapShape(loaded), "heap shape after failed allocation %d", failAt)
		require.Len(t, alloc.freed, failAt-1, "blocks allocated before the failure are released")
		require.Equal(t, alloc.calls, failAt)
	}
}
