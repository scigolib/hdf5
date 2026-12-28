// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"slices"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// Fractal heap write constants.
const (
	HeapSignature        = "FRHP" // Heap header signature
	DirectBlockSignature = "FHDB" // Direct block signature

	DefaultHeapIDLength         = 8      // 8-byte object IDs (H5O_FHEAP_ID_LEN, H5Oprivate.h:64)
	DefaultMaxManagedObjectSize = 65536  // 64KB
	DefaultStartingBlockSize    = 524288 // 512KB starting block
	// DefaultTableWidth is the doubling-table width of the C library's dense
	// attribute and link heaps (H5O_FHEAP_MAN_WIDTH, H5Oprivate.h:57;
	// H5G_FHEAP_MAN_WIDTH, H5Gdense.c:43).
	DefaultTableWidth = 4

	// DenseHeapBlockSize is the single direct block of the dense attribute
	// and link heaps this writer creates. It is the C library's maximum
	// direct block size for those heaps (H5O_FHEAP_MAN_MAX_DIRECT_SIZE,
	// H5Oprivate.h:59; H5G_FHEAP_MAN_MAX_DIRECT_SIZE, H5Gdense.c:45), so the
	// heap length field is 2 bytes and a link heap ID fits the 7 bytes of a
	// link name record.
	DenseHeapBlockSize = 64 * 1024

	// heapFlagChecksumDirectBlocks: direct blocks carry a checksum in their
	// prefix (H5HF_HDR_FLAGS_CHECKSUM_DBLOCKS, H5HFpkg.h:61). The C library
	// sets it for every dense attribute and link heap
	// (H5O_FHEAP_CHECKSUM_DBLOCKS, H5Oprivate.h:62; H5Gdense.c:48).
	heapFlagChecksumDirectBlocks = 0x02
	heapChecksumSize             = 4 // H5HF_SIZEOF_CHKSUM, H5HFpkg.h:39

	// heapStartRootRows: H5O_FHEAP_MAN_START_ROOT_ROWS (H5Oprivate.h:61),
	// H5G_FHEAP_MAN_START_ROOT_ROWS (H5Gdense.c:47).
	heapStartRootRows = 1

	// attrHeapMaxIndex and linkHeapMaxIndex are the heap address-space bits
	// (H5O_FHEAP_MAN_MAX_INDEX, H5Oprivate.h:60; H5G_FHEAP_MAN_MAX_INDEX,
	// H5Gdense.c:46). They set the heap offset size: 5 and 4 bytes.
	attrHeapMaxIndex = 40
	linkHeapMaxIndex = 32

	// linkHeapIDLength is the heap ID length of a link heap
	// (H5G_DENSE_FHEAP_ID_LEN, H5Gpkg.h:40): 1 + 4 + 2 as H5HFhdr.c:416-419
	// computes it for the cparams of H5Gdense.c.
	linkHeapIDLength = 7

	// heapUndefAddress is HADDR_UNDEF. The C library writes it for the
	// huge-object B-tree and the free-space manager until they exist
	// (H5HFhdr.c:357, 360).
	heapUndefAddress = ^uint64(0)
)

// Fractal heap error definitions.
var (
	ErrHeapFull        = errors.New("fractal heap is full")
	ErrObjectTooLarge  = errors.New("object size exceeds maximum managed size")
	ErrEmptyObject     = errors.New("cannot insert empty object")
	ErrInvalidObjectID = errors.New("invalid object ID")
	ErrObjectNotFound  = errors.New("object not found in heap")
)

// WritableFractalHeap represents a fractal heap that supports writing.
// This implementation supports both direct and indirect block structures.
//
// Structure:
// - Small heaps (single direct block): Use DirectBlock directly
// - Large heaps (multiple blocks): Use RootIndirectBlock with child blocks
//
// Transition: When direct block fills up, heap automatically transitions to
// indirect block structure, moving existing data to first child block.
//
// Limitations:
// - Single-level indirect blocks (no multiply-indirect yet)
// - No filters/compression (MVP)
// - No huge objects (MVP)
// - No tiny object optimization (MVP)
//
// Reference: H5HF.c, H5HFhdr.c, H5HFdblock.c, H5HFiblock.c.
type WritableFractalHeap struct {
	Header      *WritableHeapHeader
	DirectBlock *WritableDirectBlock // Used when root is direct block (small heaps)

	// Indirect block support (for large heaps)
	RootIndirectBlock  *WritableIndirectBlock          // Non-nil when root is indirect block
	MaxDirectBlockSize uint64                          // When to transition to indirect
	DirectBlocks       map[uint64]*WritableDirectBlock // Child blocks (key = block offset)

	// Addresses loaded from file (for RMW scenarios)
	loadedHeaderAddress      uint64
	loadedDirectBlockAddress uint64

	// sizeofAddr is the file address size the direct block prefix holds
	// (H5HF_MAN_ABS_DIRECT_OVERHEAD, H5HFpkg.h:102-109). Object offsets
	// include that prefix, so it must be known before the first insert:
	// SetAddressSize, or LoadFromFile from the superblock.
	sizeofAddr uint8

	// adopted is false between LoadFromFile and AdoptObjects: the heap
	// keeps no record of where its free space starts (this writer drops the
	// C free-space manager), so inserts wait for the live objects.
	adopted bool

	// legacy marks a heap written by hdf5-go v0.14.2 or earlier, whose
	// object offsets start after the direct block prefix; see
	// isLegacyHeapHeader. AdoptObjects rewrites it in the C layout.
	legacy bool

	// src is the heap LoadFromFile opened with the core reader, through
	// which AdoptObjects reads and checks the live objects; nil otherwise.
	src *core.FractalHeap

	// table is the doubling table derived from Header and sizeofAddr.
	table *fractalHeapTable
	// directByOff maps the heap offset of every allocated direct block to
	// the block, root direct block included.
	directByOff map[uint64]*WritableDirectBlock
	// fsMeta is the free-space manager loaded with the heap, nil when the
	// heap has none; free-space state for a loaded C heap is rewritten from
	// the live objects' free extents on WriteAt.
	fsMeta *heapFreeSpace
	// liveBytes is the sum of the lengths of the live managed objects, as
	// AdoptObjects (or the new heap's inserts) account them.
	liveBytes uint64
	// obsolete lists loaded blocks replaced by a larger root indirect block
	// or by a new free-space section image; they are freed after a successful
	// write when the allocator supports Free.
	obsolete []heapObsoleteBlock
	// rowSections are the first-row free-space sections of unallocated block
	// slots behind the block iterator, loaded from the file or recorded when
	// an insert skips block slots. They are written with the single sections
	// of the direct blocks' free extents (H5HF__hdr_skip_blocks).
	rowSections []heapFreeSection

	// change is the snapshot of an open in-memory change (BeginChange), nil
	// outside one; touchBlock and touchIndirect capture state into it.
	change *heapChange
}

// WritableHeapHeader represents a fractal heap header for writing.
// Simplified from FractalHeapHeader for MVP write support.
type WritableHeapHeader struct {
	// Core fields
	Version         uint8
	HeapIDLength    uint16 // Typically 8 bytes
	IOFiltersLength uint16 // 0 for MVP
	Flags           uint8  // Bit flags

	// Object limits
	MaxManagedObjectSize uint32 // Typically 64KB

	// Huge object support (MVP: all zeros)
	NextHugeObjectID    uint64
	HugeObjectBTreeAddr uint64

	// Free space management
	FreeSpace          uint64 // Free space in managed blocks
	FreeSectionAddress uint64 // 0 for MVP (no free space manager)

	// Heap statistics
	ManagedSpaceSize      uint64 // Total managed space
	AllocatedManagedSpace uint64 // Total allocated
	ManagedSpaceOffset    uint64 // Next insert position (iterator offset)
	NumManagedObjects     uint64 // Object count

	// Huge/Tiny object stats (MVP: all zeros)
	SizeHugeObjects uint64
	NumHugeObjects  uint64
	SizeTinyObjects uint64
	NumTinyObjects  uint64

	// Doubling table parameters
	TableWidth         uint16 // Width of doubling table (MVP: 2)
	StartingBlockSize  uint64 // Size of first direct block
	MaxDirectBlockSize uint64 // Same as starting for MVP
	MaxHeapSize        uint16 // Max rows (MVP: 16 to allow offset encoding)
	StartingNumRows    uint16 // For indirect blocks (MVP: 0)
	RootBlockAddress   uint64 // Address of direct block
	CurrentNumRows     uint16 // For indirect blocks (MVP: 0)

	// Computed values (not stored, but needed for encoding)
	HeapOffsetSize uint8 // Size of heap offsets (bytes)
	HeapLengthSize uint8 // Size of heap lengths (bytes)
}

// WritableDirectBlock represents a direct block for writing.
type WritableDirectBlock struct {
	Version           uint8
	HeapHeaderAddress uint64
	BlockOffset       uint64 // Offset within heap (0 for first block)
	Size              uint64 // Total block size
	Objects           []byte // Full block image (prefix + objects + free tail)
	FreeOffset        uint64 // End of the last object appended by this writer
	ChecksumEnabled   bool   // Whether to add checksum

	// addr is the block's file address; 0 until a new block is allocated.
	addr uint64
	// loaded marks a block read from the file; its address is fixed.
	loaded bool
	// free holds the free extents of the block in block-local offsets,
	// sorted and non-overlapping; set for new heaps and by AdoptObjects.
	free []heapExtent
}

// NewWritableFractalHeap creates a fractal heap for writing with one direct
// block of blockSize bytes (a power of two), 8-byte heap IDs and the link
// heap's 32-bit address space, which keeps an 8-byte ID valid for any block
// size up to 16 MiB. The dense attribute and link writers use
// NewAttributeFractalHeap and NewLinkFractalHeap, which match the C library's
// heaps exactly.
//
// Parameters:
// - blockSize: size of the direct block (use DefaultStartingBlockSize)
//
// Returns:
// - *WritableFractalHeap: heap structure ready for object insertion.
func NewWritableFractalHeap(blockSize uint64) *WritableFractalHeap {
	return newFractalHeap(blockSize, linkHeapMaxIndex, DefaultHeapIDLength)
}

// NewAttributeFractalHeap creates the fractal heap of dense attribute storage
// as H5A__dense_create (H5Adense.c:182-205) does, with one direct block of
// DenseHeapBlockSize as root: 8-byte heap IDs, a 40-bit address space,
// checksummed direct blocks.
func NewAttributeFractalHeap() *WritableFractalHeap {
	return newFractalHeap(DenseHeapBlockSize, attrHeapMaxIndex, DefaultHeapIDLength)
}

// NewLinkFractalHeap creates the fractal heap of dense link storage as
// H5G__dense_create (H5Gdense.c:262-285) does, with one direct block of
// DenseHeapBlockSize as root: 7-byte heap IDs (H5G_DENSE_FHEAP_ID_LEN), a
// 32-bit address space, checksummed direct blocks.
func NewLinkFractalHeap() *WritableFractalHeap {
	return newFractalHeap(DenseHeapBlockSize, linkHeapMaxIndex, linkHeapIDLength)
}

// newFractalHeap creates a heap whose root is one direct block of blockSize,
// that block also being the maximum direct block size. The header fields are
// those H5HF__hdr_create (H5HFhdr.c:310-460) and H5HF__man_dblock_new
// (H5HFdblock.c:347-366) leave for an empty heap with a root direct block:
// no free-space manager and no huge-object B-tree yet (HADDR_UNDEF), the
// iterator offset 0 (the root block does not advance it), managed and
// allocated space the block size, and the block's free space after its
// prefix. validateHeapParams checks the result before the heap is written.
func newFractalHeap(blockSize uint64, maxIndex, idLen uint16) *WritableFractalHeap {
	maxMan := uint32(min(uint64(DefaultMaxManagedObjectSize), blockSize))
	header := &WritableHeapHeader{
		Version:         0,
		HeapIDLength:    idLen,
		IOFiltersLength: 0,
		Flags:           heapFlagChecksumDirectBlocks,

		MaxManagedObjectSize: maxMan,
		NextHugeObjectID:     0,
		HugeObjectBTreeAddr:  heapUndefAddress,

		FreeSectionAddress: heapUndefAddress,

		ManagedSpaceSize:      blockSize,
		AllocatedManagedSpace: blockSize,
		ManagedSpaceOffset:    0,
		NumManagedObjects:     0,

		TableWidth:         DefaultTableWidth,
		StartingBlockSize:  blockSize,
		MaxDirectBlockSize: blockSize,
		MaxHeapSize:        maxIndex,
		StartingNumRows:    heapStartRootRows,
		RootBlockAddress:   0, // Will be set when written
		CurrentNumRows:     0, // 0 = direct block at root

		// H5HF_SIZEOF_OFFSET_BITS, H5HFhdr.c:194. maxIndex is one of this
		// package's heap constants; validateHeapParams checks it.
		HeapOffsetSize: uint8((maxIndex + 7) / 8), //nolint:gosec // G115: at most 64 bits, so at most 8
		HeapLengthSize: heapLengthSize(blockSize, maxMan),
	}

	fh := &WritableFractalHeap{
		Header:             header,
		DirectBlock:        &WritableDirectBlock{Version: 0, BlockOffset: 0, Size: blockSize, ChecksumEnabled: true},
		RootIndirectBlock:  nil,
		MaxDirectBlockSize: blockSize,
		DirectBlocks:       make(map[uint64]*WritableDirectBlock),
		directByOff:        make(map[uint64]*WritableDirectBlock),
		sizeofAddr:         8,
		adopted:            true,
	}
	if t, err := buildFractalHeapTable(header, fh.sizeofAddr); err == nil {
		fh.table = t
	}
	fh.resetDirectBlock()
	return fh
}

// heapLengthSize is the size of the length field of a managed heap ID:
// MIN(max_dir_blk_off_size, H5VM_limit_enc_size(max_man_size))
// (H5HFhdr.c:199-200), the first being H5HF_SIZEOF_OFFSET_LEN of the maximum
// direct block size (H5HFdtable.c:96, H5HFpkg.h:134) and the second
// log2(max_man_size)/8 + 1 (H5VMprivate.h:448-451).
func heapLengthSize(maxDirect uint64, maxMan uint32) uint8 {
	// log2Floor of a uint64 is 0..63, so both widths are at most 8.
	dirOff := uint8((log2Floor(maxDirect) + 7) / 8) //nolint:gosec // G115: 0..63 bits
	enc := uint8(log2Floor(uint64(maxMan))/8 + 1)   //nolint:gosec // G115: 0..63 bits
	return min(dirOff, enc)
}

// log2Floor is H5VM_log2_gen: the index of the highest set bit, 0 for 0.
func log2Floor(v uint64) int {
	if v == 0 {
		return 0
	}
	return bits.Len64(v) - 1
}

// directBlockOverhead is H5HF_MAN_ABS_DIRECT_OVERHEAD (H5HFpkg.h:102-109):
// signature, version, heap header address, block offset and, when direct
// blocks are checksummed, the checksum. A managed object's heap offset is
// relative to the start of its block, so no object lies below it
// (H5HFman.c:388-391).
func (fh *WritableFractalHeap) directBlockOverhead() uint64 {
	n := uint64(4+1) + uint64(fh.sizeofAddr) + uint64(fh.Header.HeapOffsetSize)
	if fh.Header.Flags&heapFlagChecksumDirectBlocks != 0 {
		n += heapChecksumSize
	}
	return n
}

// resetDirectBlock empties the root direct block: its image holds the
// prefix (filled in when written) and the free space starts after it, as
// H5HF__man_dblock_create leaves a new block (H5HFdblock.c:136-173).
func (fh *WritableFractalHeap) resetDirectBlock() {
	t := fh.table
	if t == nil {
		var err error
		if t, err = fh.ensureTable(); err != nil {
			return
		}
	}
	blk := fh.DirectBlock
	blk.BlockOffset = 0
	blk.Version = 0
	blk.ChecksumEnabled = t.checksumBlocks
	blk.Objects = make([]byte, blk.Size)
	blk.FreeOffset = t.overhead
	blk.loaded = false
	blk.addr = 0
	if blk.Size > t.overhead {
		blk.free = []heapExtent{{start: t.overhead, length: blk.Size - t.overhead}}
	} else {
		blk.free = nil
	}
	fh.directByOff[0] = blk
	fh.DirectBlocks = make(map[uint64]*WritableDirectBlock)
	fh.liveBytes = 0
	fh.Header.FreeSpace = blk.Size - min(t.overhead, blk.Size)
	fh.Header.NumManagedObjects = 0
	fh.Header.ManagedSpaceSize = blk.Size
	fh.Header.AllocatedManagedSpace = blk.Size
	fh.Header.ManagedSpaceOffset = 0
	fh.Header.CurrentNumRows = 0
	fh.RootIndirectBlock = nil
}

// SetAddressSize sets the file address size (the superblock's OffsetSize)
// of an empty heap; the direct block prefix and so every object offset
// depend on it. A heap holding objects keeps its size and reports a
// mismatch.
func (fh *WritableFractalHeap) SetAddressSize(sizeofAddr uint8) error {
	if sizeofAddr == fh.sizeofAddr {
		return nil
	}
	if fh.Header.NumManagedObjects != 0 || !fh.adopted || fh.RootIndirectBlock != nil {
		return fmt.Errorf("fractal heap holds objects laid out for %d-byte addresses, not %d",
			fh.sizeofAddr, sizeofAddr)
	}
	fh.sizeofAddr = sizeofAddr
	t, err := buildFractalHeapTable(fh.Header, sizeofAddr)
	if err != nil {
		return err
	}
	fh.table = t
	fh.resetDirectBlock()
	return nil
}

// validateHeapParams checks what H5HF__hdr_create requires of the creation
// parameters (H5HFhdr.c:310-345, 416-446) and that the single root direct
// block this writer supports spans the doubling table's first row
// (H5HFdtable.c:91-94: max_index must cover start_bits + log2(width)).
func (fh *WritableFractalHeap) validateHeapParams(sb *core.Superblock) error {
	h := fh.Header
	switch {
	case h.TableWidth == 0 || h.TableWidth&(h.TableWidth-1) != 0:
		return fmt.Errorf("fractal heap width %d is not a power of two", h.TableWidth)
	case h.StartingBlockSize == 0 || h.StartingBlockSize&(h.StartingBlockSize-1) != 0:
		return fmt.Errorf("fractal heap block size %d is not a power of two", h.StartingBlockSize)
	case h.MaxDirectBlockSize < h.StartingBlockSize || h.MaxDirectBlockSize&(h.MaxDirectBlockSize-1) != 0:
		return fmt.Errorf("fractal heap max direct block size %d invalid for block size %d",
			h.MaxDirectBlockSize, h.StartingBlockSize)
	case h.MaxDirectBlockSize < uint64(h.MaxManagedObjectSize):
		return fmt.Errorf("fractal heap max direct block size %d below max managed size %d",
			h.MaxDirectBlockSize, h.MaxManagedObjectSize)
	case int(h.MaxHeapSize) < log2Floor(h.StartingBlockSize)+log2Floor(uint64(h.TableWidth)):
		return fmt.Errorf("fractal heap address space of %d bits cannot hold a first row of %d-byte blocks",
			h.MaxHeapSize, h.StartingBlockSize)
	case int(h.MaxHeapSize) > 8*int(sb.LengthSize):
		return fmt.Errorf("fractal heap address space of %d bits too large for %d-byte lengths",
			h.MaxHeapSize, sb.LengthSize)
	case int(h.HeapIDLength) < 1+int(h.HeapOffsetSize)+int(h.HeapLengthSize):
		return fmt.Errorf("fractal heap ID of %d bytes cannot hold a %d-byte offset and a %d-byte length",
			h.HeapIDLength, h.HeapOffsetSize, h.HeapLengthSize)
	case sb.OffsetSize != fh.sizeofAddr:
		return fmt.Errorf("fractal heap laid out for %d-byte addresses, file uses %d",
			fh.sizeofAddr, sb.OffsetSize)
	}
	return nil
}

// InsertObject inserts a variable-length object into the fractal heap.
//
// The object takes the lowest-offset free extent that can hold it across the
// allocated direct blocks; when none is large enough a new direct block is
// attached following the doubling table of the C library (root direct block
// to root indirect block transition, root growth, block size selection).
// The new heap ID counts the heap offset from the start of its direct block
// (H5HF_MAN_ID_ENCODE, H5HFpkg.h:150-160).
//
// Parameters:
// - data: object data (e.g., link name as []byte)
//
// Returns:
// - []byte: heap ID (8-byte ID for attributes, 7 for links)
// - error: if heap full or data too large
//
// Reference: H5HF.c - H5HF_insert().
func (fh *WritableFractalHeap) InsertObject(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, ErrEmptyObject
	}
	if !fh.adopted {
		return nil, errors.New("fractal heap loaded from file: AdoptObjects must name its live objects before an insert")
	}

	dataSize := uint64(len(data))
	if dataSize > uint64(fh.Header.MaxManagedObjectSize) {
		// The C library would store the object as a huge object; this heap
		// engine manages direct-block objects only (TASK-134).
		return nil, fmt.Errorf("%w: object size %d exceeds max %d: %w",
			ErrObjectTooLarge, dataSize, fh.Header.MaxManagedObjectSize, utils.ErrNotSupported)
	}
	t, err := fh.ensureTable()
	if err != nil {
		return nil, err
	}
	if err := fh.refreshHeaderStats(); err != nil {
		return nil, err
	}

	// H5HF__man_insert (H5HFman.c:113-178): the best-fit free-space section
	// first — a hole in an allocated direct block or a first-row section of
	// unallocated slots — then the forward block iterator.
	blk, start, err := fh.allocateManaged(t, dataSize)
	if err != nil {
		return nil, err
	}
	end, err := utils.SafeAdd(start, dataSize)
	if err != nil || end > uint64(len(blk.Objects)) {
		return nil, fmt.Errorf("%w: object [%d, %d) is outside the %d-byte direct block at heap offset %d",
			utils.ErrCorrupt, start, end, blk.Size, blk.BlockOffset)
	}
	copy(blk.Objects[start:end], data)
	if blk.FreeOffset < end {
		blk.FreeOffset = end
	}
	fh.liveBytes += dataSize
	fh.Header.NumManagedObjects++
	if err := fh.refreshHeaderStats(); err != nil {
		return nil, err
	}

	globalOffset, err := utils.SafeAdd(blk.BlockOffset, start)
	if err != nil {
		return nil, fmt.Errorf("fractal heap object offset: %w", err)
	}
	return fh.encodeHeapID(globalOffset, dataSize), nil
}

// allocateManaged reserves the space for a managed object of dataSize bytes
// and returns its direct block and block-local start offset: the best-fit
// free-space section (a single section in an allocated block or a first-row
// section of unallocated slots), else a new direct block from the block
// iterator. The caller records the object bytes.
func (fh *WritableFractalHeap) allocateManaged(t *fractalHeapTable, dataSize uint64) (*WritableDirectBlock, uint64, error) {
	singleBlk, singleExt, hasSingle := fh.bestSingleSection(dataSize)
	rowIdx, rowCap, rowOff, hasRow := fh.bestRowSection(t, dataSize)
	useRow := hasRow && (!hasSingle || rowCap < singleExt.length ||
		(rowCap == singleExt.length && rowOff < singleBlk.BlockOffset+singleExt.start))
	if useRow {
		return fh.allocateInRowBlock(t, rowIdx, dataSize)
	}
	if hasSingle {
		fh.touchBlock(singleBlk)
		if !takeExactExtent(singleBlk, singleExt.start, dataSize) {
			return nil, 0, fmt.Errorf("%w: direct block at heap offset %d lost its %d-byte free extent at %d",
				utils.ErrCorrupt, singleBlk.BlockOffset, dataSize, singleExt.start)
		}
		return singleBlk, singleExt.start, nil
	}
	blk, err := fh.allocateNewDirectBlock(dataSize)
	if err != nil {
		return nil, 0, err
	}
	fh.touchBlock(blk)
	start, taken := takeFreeExtent(blk, dataSize)
	if !taken {
		return nil, 0, fmt.Errorf("%w: new direct block at heap offset %d has no %d-byte free extent",
			ErrHeapFull, blk.BlockOffset, dataSize)
	}
	return blk, start, nil
}

// allocateInRowBlock allocates a new direct block from the first-row section
// rowIdx and takes the object's extent at the start of its free space.
func (fh *WritableFractalHeap) allocateInRowBlock(t *fractalHeapTable, rowIdx int,
	dataSize uint64) (*WritableDirectBlock, uint64, error) {
	blk, err := fh.allocateFromRowSection(t, rowIdx)
	if err != nil {
		return nil, 0, err
	}
	fh.touchBlock(blk)
	start, taken := takeFreeExtent(blk, dataSize)
	if !taken {
		return nil, 0, fmt.Errorf("%w: new direct block at heap offset %d has no %d-byte free extent",
			ErrHeapFull, blk.BlockOffset, dataSize)
	}
	return blk, start, nil
}

// Format:
// - Byte 0: Flags (version and type)
// - Bytes 1-N: Variable-length encoded offset
// - Bytes N+1-M: Variable-length encoded length
//
// Reference: H5HFpkg.h - H5HF_MAN_ID_ENCODE macro.
func (fh *WritableFractalHeap) encodeHeapID(offset, length uint64) []byte {
	// Always use the configured heap ID length (typically 8 bytes)
	// This matches what HDF5 expects - fixed size heap IDs
	heapID := make([]byte, fh.Header.HeapIDLength)

	// Flags byte: version (bits 6-7) = 0, type (bits 4-5) = 0 (managed)
	heapID[0] = 0x00 // Version 0, Type managed

	// Encode offset (little-endian for MVP)
	idx := 1
	writeUintVar(heapID[idx:], offset, int(fh.Header.HeapOffsetSize), binary.LittleEndian)
	idx += int(fh.Header.HeapOffsetSize)

	// Encode length (little-endian for MVP)
	writeUintVar(heapID[idx:], length, int(fh.Header.HeapLengthSize), binary.LittleEndian)
	// Remaining bytes stay zero-padded

	return heapID
}

// WriteToFile writes fractal heap (header + direct block) to file.
//
// Returns:
// - heapHeaderAddr: address of heap header
// - error: if write fails
//
// Reference: H5HFhdr.c - H5HF__hdr_serialize()
//
//	H5HFdblock.c - H5HF__dblock_serialize()
func (fh *WritableFractalHeap) WriteToFile(writer Writer, allocator Allocator, sb *core.Superblock) (uint64, error) {
	if writer == nil || allocator == nil || sb == nil {
		return 0, errors.New("writer, allocator, or superblock is nil")
	}
	if err := fh.checkWritable(sb); err != nil {
		return 0, err
	}
	if err := fh.refreshHeaderStats(); err != nil {
		return 0, err
	}

	if fh.RootIndirectBlock == nil && fh.DirectBlock != nil {
		return fh.writeRootDirect(writer, allocator, sb)
	}
	plan, headerAddr, err := fh.prepareWrite(allocator, sb, true)
	if err != nil {
		return 0, err
	}
	if err := plan.Write(writer); err != nil {
		return 0, err
	}
	return headerAddr, nil
}

// writeRootDirect writes a heap whose root is one direct block, preserving
// the allocation order and bytes of the single-block path.
func (fh *WritableFractalHeap) writeRootDirect(writer Writer, allocator Allocator, sb *core.Superblock) (uint64, error) {
	headerSize := 22 + 12*int(sb.LengthSize) + 3*int(sb.OffsetSize) + 4 // +4 for checksum
	directBlockSize := fh.DirectBlock.Size

	headerAddr, err := allocator.Allocate(uint64(headerSize))
	if err != nil {
		return 0, fmt.Errorf("failed to allocate heap header: %w", err)
	}
	directBlockAddr, err := allocator.Allocate(directBlockSize)
	if err != nil {
		return 0, fmt.Errorf("failed to allocate direct block: %w", err)
	}
	fh.Header.RootBlockAddress = directBlockAddr
	fh.DirectBlock.HeapHeaderAddress = headerAddr
	fh.DirectBlock.addr = directBlockAddr
	if err := fh.writeHeaderAt(writer, headerAddr, sb); err != nil {
		return 0, fmt.Errorf("failed to write heap header: %w", err)
	}
	if err := fh.writeDirectBlockAt(writer, directBlockAddr, sb); err != nil {
		return 0, fmt.Errorf("failed to write direct block: %w", err)
	}
	return headerAddr, nil
}

// PrepareWrite validates the heap, allocates every block and free-space
// metadata block it needs and encodes every image without writing a byte.
// The returned plan writes the images in dependency order (direct blocks,
// free-space sections, free-space header, indirect blocks children first,
// heap header last). A failure anywhere in preparing leaves the heap and,
// through the allocator's Free, the allocated space as they were.
func (fh *WritableFractalHeap) PrepareWrite(allocator Allocator, sb *core.Superblock) (*HeapWritePlan, error) {
	if allocator == nil || sb == nil {
		return nil, errors.New("allocator or superblock is nil")
	}
	if fh.loadedHeaderAddress == 0 {
		return nil, errors.New("cannot use PrepareWrite: heap not loaded from file (use WriteToFile for new heaps)")
	}
	if !fh.adopted {
		return nil, errors.New("fractal heap loaded from file: AdoptObjects must name its live objects before a write")
	}
	plan, _, err := fh.prepareWrite(allocator, sb, false)
	return plan, err
}

// prepareWrite builds a HeapWritePlan for a fresh heap (fresh, allocating
// the heap header too) or for the in-place rewrite of a loaded heap. Every
// mutation of the heap during preparation is rolled back when a later
// allocation or an encoding step fails, and every block planned is released.
func (fh *WritableFractalHeap) prepareWrite(allocator Allocator, sb *core.Superblock, fresh bool) (
	plan *HeapWritePlan, headerAddr uint64, err error) {
	commit, rollback := fh.planSnapshot()
	pa := &planAllocator{Allocator: allocator}
	defer func() {
		if err != nil {
			rollback()
			pa.release()
		}
	}()
	if err := fh.checkWritable(sb); err != nil {
		return nil, 0, err
	}
	if err := fh.refreshHeaderStats(); err != nil {
		return nil, 0, err
	}
	t, err := fh.ensureTable()
	if err != nil {
		return nil, 0, err
	}
	if fresh {
		headerSize := 22 + 12*int(sb.LengthSize) + 3*int(sb.OffsetSize) + 4 // +4 for checksum
		headerAddr, err = pa.alloc(uint64(headerSize))
		if err != nil {
			return nil, 0, fmt.Errorf("failed to allocate heap header: %w", err)
		}
	} else {
		headerAddr = fh.loadedHeaderAddress
	}
	directs, indirects, err := fh.assignBlockAddresses(pa, t, headerAddr, fresh)
	if err != nil {
		return nil, 0, err
	}
	op, err := fh.planFreeSpace(pa, sb, t, fresh)
	if err != nil {
		return nil, 0, err
	}
	directImgs, err := fh.encodeDirectImages(sb, directs)
	if err != nil {
		return nil, 0, err
	}
	var fsImgs []encodedHeapBlock
	if op.present {
		fsImgs = append(fsImgs,
			encodedHeapBlock{addr: op.sectAddr, data: op.sect, what: "free-space sections"},
			encodedHeapBlock{addr: op.headerAddr, data: op.header, what: "free-space manager header"})
	}
	indirectImgs, err := fh.encodeIndirectImages(sb, t, indirects)
	if err != nil {
		return nil, 0, err
	}
	images := make([]encodedHeapBlock, 0, len(directImgs)+len(fsImgs)+len(indirectImgs)+1)
	images = append(images, directImgs...)
	images = append(images, fsImgs...)
	images = append(images, indirectImgs...)
	images = append(images, encodedHeapBlock{addr: headerAddr, data: fh.encodeHeader(sb), what: "heap header"})
	obsolete := append(slices.Clone(fh.obsolete), op.obsolete...)
	fh.obsolete = nil
	return &HeapWritePlan{
		images: images, obsolete: obsolete, allocator: allocator,
		commit: commit, rollback: rollback, release: pa.release,
	}, headerAddr, nil
}

// planSnapshot snapshots the heap for a write plan unless an outer change
// already holds a snapshot; the plan commits it on success and rolls it
// back on failure.
func (fh *WritableFractalHeap) planSnapshot() (commit, rollback func()) {
	if fh.change != nil {
		return func() {}, func() {}
	}
	fh.BeginChange()
	ch := fh.change
	return func() {
			if fh.change == ch {
				fh.change = nil
			}
		}, func() {
			if fh.change == ch {
				fh.RollbackChange()
			}
		}
}

// WriteAt writes the fractal heap in place at the addresses it was loaded
// from: PrepareWrite allocates and encodes everything first, then the plan
// writes the direct blocks, the free-space manager and the indirect blocks
// and the heap header last, so an early failure never publishes a header
// pointing at unwritten blocks.
//
// Parameters:
//   - writer: File writer (must implement Writer interface)
//   - allocator: Allocator for blocks and free-space metadata created since
//     the load
//   - sb: Superblock for field sizes
//
// Returns:
//   - error: if write fails or heap was not loaded from file
//
// Reference: Same as WriteToFile, but uses stored addresses.
func (fh *WritableFractalHeap) WriteAt(writer Writer, allocator Allocator, sb *core.Superblock) error {
	if writer == nil || allocator == nil || sb == nil {
		return errors.New("writer, allocator, or superblock is nil")
	}
	plan, err := fh.PrepareWrite(allocator, sb)
	if err != nil {
		return err
	}
	return plan.Write(writer)
}

// checkWritable refuses parameters H5HF__hdr_create rejects.
func (fh *WritableFractalHeap) checkWritable(sb *core.Superblock) error {
	if sb == nil {
		return errors.New("superblock is nil")
	}
	return fh.validateHeapParams(sb)
}

// writeHeaderAt serializes and writes heap header at the given address.
//
// Reference: H5HFcache.c - H5HF__cache_hdr_serialize().
func (fh *WritableFractalHeap) writeHeaderAt(writer Writer, addr uint64, sb *core.Superblock) error {
	return writer.WriteAtAddress(fh.encodeHeader(sb), addr)
}

// encodeHeader builds the heap header image (H5HF__cache_hdr_serialize).
func (fh *WritableFractalHeap) encodeHeader(sb *core.Superblock) []byte {
	// Calculate header size
	// Fixed: 4 (sig) + 1 (ver) + 2 (heap ID len) + 2 (filter len) + 1 (flags) + 4 (max obj size) = 14
	// Variable huge: lengthSize + offsetSize (next ID + btree addr)
	// Variable free: lengthSize + offsetSize (amount + section addr)
	// Variable stats: 4*lengthSize (managed) + 2*lengthSize (huge) + 2*lengthSize (tiny) = 8*lengthSize
	// Doubling table: 2 (width) + 2*lengthSize (start/max size) + 2 (max heap) + 2 (start rows) + offsetSize (root) + 2 (curr rows)
	// Total: 14 + lengthSize + offsetSize + lengthSize + offsetSize + 8*lengthSize + 8 + 2*lengthSize + offsetSize
	//      = 22 + 12*lengthSize + 3*offsetSize
	size := 22 + 12*int(sb.LengthSize) + 3*int(sb.OffsetSize) + 4 // +4 for checksum

	buf := make([]byte, size)
	offset := 0

	// Signature
	copy(buf[offset:], HeapSignature)
	offset += 4

	// Version
	buf[offset] = fh.Header.Version
	offset++

	// Heap ID Length
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.HeapIDLength)
	offset += 2

	// I/O Filters Length
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.IOFiltersLength)
	offset += 2

	// Flags
	buf[offset] = fh.Header.Flags
	offset++

	// Max Managed Object Size
	binary.LittleEndian.PutUint32(buf[offset:], fh.Header.MaxManagedObjectSize)
	offset += 4

	// Next Huge Object ID
	writeUintVar(buf[offset:], fh.Header.NextHugeObjectID, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Huge Object B-tree Address
	writeUintVar(buf[offset:], fh.Header.HugeObjectBTreeAddr, int(sb.OffsetSize), sb.Endianness)
	offset += int(sb.OffsetSize)

	// Free Space Amount
	writeUintVar(buf[offset:], fh.Header.FreeSpace, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Free Section Address
	writeUintVar(buf[offset:], fh.Header.FreeSectionAddress, int(sb.OffsetSize), sb.Endianness)
	offset += int(sb.OffsetSize)

	// Managed Space Statistics (4 fields)
	writeUintVar(buf[offset:], fh.Header.ManagedSpaceSize, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	writeUintVar(buf[offset:], fh.Header.AllocatedManagedSpace, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	writeUintVar(buf[offset:], fh.Header.ManagedSpaceOffset, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	writeUintVar(buf[offset:], fh.Header.NumManagedObjects, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Huge Object Statistics (2 fields)
	writeUintVar(buf[offset:], fh.Header.SizeHugeObjects, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	writeUintVar(buf[offset:], fh.Header.NumHugeObjects, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Tiny Object Statistics (2 fields)
	writeUintVar(buf[offset:], fh.Header.SizeTinyObjects, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	writeUintVar(buf[offset:], fh.Header.NumTinyObjects, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Doubling Table Parameters
	// Table Width
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.TableWidth)
	offset += 2

	// Starting Block Size
	writeUintVar(buf[offset:], fh.Header.StartingBlockSize, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Max Direct Block Size
	writeUintVar(buf[offset:], fh.Header.MaxDirectBlockSize, int(sb.LengthSize), sb.Endianness)
	offset += int(sb.LengthSize)

	// Max Heap Size (log2 bits)
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.MaxHeapSize)
	offset += 2

	// Starting Number of Rows
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.StartingNumRows)
	offset += 2

	// Root Block Address
	writeUintVar(buf[offset:], fh.Header.RootBlockAddress, int(sb.OffsetSize), sb.Endianness)
	offset += int(sb.OffsetSize)

	// Current Number of Rows
	binary.LittleEndian.PutUint16(buf[offset:], fh.Header.CurrentNumRows)
	offset += 2

	// Checksum (lookup3 of header without checksum field)
	checksum := core.JenkinsChecksum(buf[:offset])
	binary.LittleEndian.PutUint32(buf[offset:], checksum)

	return buf
}

// writeDirectBlockAt serializes and writes direct block at the given address.
//
// NOTE: HDF5 direct blocks are written at FULL block size, not just used portion.
// This allows readers to know the block size without additional metadata.
//
// Reference: H5HFcache.c - H5HF__cache_dblock_pre_serialize().
func (fh *WritableFractalHeap) writeDirectBlockAt(writer Writer, addr uint64, sb *core.Superblock) error {
	buf, err := fh.encodeDirectBlock(fh.DirectBlock, sb)
	if err != nil {
		return err
	}
	return writer.WriteAtAddress(buf, addr)
}

// encodeDirectBlock builds the full-size direct block image (H5HF__cache_dblock_serialize).
func (fh *WritableFractalHeap) encodeDirectBlock(block *WritableDirectBlock, sb *core.Superblock) ([]byte, error) {
	// Total size is FULL block size (not just used portion!)
	// This matches HDF5 C library behavior - blocks are fixed size.
	//
	// In the read-modify-write path Size is the header's StartingBlockSize and
	// LoadFromFile has already bounded it through the block funnel; a fresh heap
	// takes it from the caller of NewWritableFractalHeap. SafeInt keeps the
	// conversion sound for both: a size that does not fit in int could never
	// size a Go slice anyway.
	totalSize, err := utils.SafeInt(block.Size, "fractal heap direct block")
	if err != nil {
		return nil, err
	}
	if uint64(len(block.Objects)) == 0 {
		block.Objects = make([]byte, totalSize)
	}
	if uint64(len(block.Objects)) > block.Size {
		return nil, fmt.Errorf("fractal heap direct block image of %d bytes exceeds its size %d",
			len(block.Objects), block.Size)
	}

	// Objects is the block image: its prefix bytes are rewritten below, the
	// objects sit at their heap offsets and the unused tail stays zero, as
	// H5HF__man_dblock_create clears a new block (H5HFdblock.c:139-143).
	buf := make([]byte, totalSize)
	copy(buf, block.Objects)

	// Prefix as H5HF__cache_dblock_serialize writes it (H5HFcache.c:
	// 2030-2058): signature, version, heap header address, block offset
	// (always little-endian, UINT64ENCODE_VAR) and, when the heap
	// checksums direct blocks, the checksum of the whole block computed
	// with that field zero. Nothing trails the objects.
	offset := 0
	copy(buf[offset:], DirectBlockSignature)
	offset += 4
	buf[offset] = block.Version
	offset++
	writeUintVar(buf[offset:], block.HeapHeaderAddress, int(sb.OffsetSize), sb.Endianness)
	offset += int(sb.OffsetSize)
	writeUintVar(buf[offset:], block.BlockOffset, int(fh.Header.HeapOffsetSize), binary.LittleEndian)
	offset += int(fh.Header.HeapOffsetSize)
	if fh.Header.Flags&heapFlagChecksumDirectBlocks != 0 {
		clear(buf[offset : offset+heapChecksumSize])
		binary.LittleEndian.PutUint32(buf[offset:], core.JenkinsChecksum(buf))
	}
	return buf, nil
}

// readRootDirectBlockImage reads the bytes of the root direct block of a
// loaded heap, the image the rewrite appends to. It only checks that the
// block is one of this heap with block offset 0; the core reader checks the
// block, its checksum included, when AdoptObjects reads the live objects
// through it.
//
// Reference: H5HFcache.c - H5HF__cache_dblock_deserialize() (1760-1801).
func readRootDirectBlockImage(reader io.ReaderAt, hdr *FractalHeapHeader, headerAddr uint64,
	sizeofAddr uint8) ([]byte, error) {
	// ADR-003: the size is file metadata; core.OpenFractalHeap has checked
	// that the starting block size is a power of two no larger than the
	// maximum direct block size, and ReadBlock bounds it by the file.
	buf, err := core.ReadBlock(reader, nil, hdr.RootBlockAddr, hdr.StartingBlockSize,
		hdr.MaxDirectBlockSize, "fractal heap direct block")
	if err != nil {
		return nil, fmt.Errorf("failed to read direct block: %w", err)
	}

	prefix := 4 + 1 + int(sizeofAddr) + int(hdr.HeapOffsetSize)
	if len(buf) < prefix {
		return nil, fmt.Errorf("direct block of %d bytes shorter than its %d-byte prefix: %w",
			len(buf), prefix, utils.ErrCorrupt)
	}
	if string(buf[:4]) != "FHDB" || buf[4] != 0 {
		return nil, fmt.Errorf("root direct block at 0x%X: signature %q, version %d: %w",
			hdr.RootBlockAddr, buf[:4], buf[4], utils.ErrCorrupt)
	}
	if owner := readUint(buf[5:5+int(sizeofAddr)], int(sizeofAddr), binary.LittleEndian); owner != headerAddr {
		return nil, fmt.Errorf("root direct block at 0x%X belongs to the heap at 0x%X, not 0x%X: %w",
			hdr.RootBlockAddr, owner, headerAddr, utils.ErrCorrupt)
	}
	// Block offset (UINT64DECODE_VAR: little-endian).
	off := 5 + int(sizeofAddr)
	if blockOff := readUint(buf[off:prefix], int(hdr.HeapOffsetSize), binary.LittleEndian); blockOff != 0 {
		return nil, fmt.Errorf("root direct block at 0x%X has block offset %d, not 0: %w",
			hdr.RootBlockAddr, blockOff, utils.ErrCorrupt)
	}
	return buf, nil
}

// isLegacyHeapHeader reports whether a fractal heap was written by hdf5-go
// v0.14.2 or earlier. That writer put 0 in both the huge-object B-tree
// address and the free-space manager address; the C library writes
// HADDR_UNDEF until either exists (H5HFhdr.c:357, 360), and address 0 is the
// superblock, so no C heap has both. Its object offsets start after the
// direct block prefix (signature, version, header address, block offset; no
// checksum: its heap flags were 0), not at the start of the block. The core
// reader applies the same rule (agreed with it, so no heap is read in a
// mixed way), and AdoptObjects rewrites such a heap in the C layout,
// setting both addresses to HADDR_UNDEF in the same write.
func isLegacyHeapHeader(hugeBTreeAddr, freeSectionAddr uint64) bool {
	return hugeBTreeAddr == 0 && freeSectionAddr == 0
}

// LoadFromFile loads an existing fractal heap from file for modification.
//
// This enables read-modify-write: load existing heap, add more objects, write back.
//
// Process:
// 1. Read heap header from file address
// 2. Read direct block (MVP: single block only)
// 3. Initialize writable structures with existing data
// 4. New insertions append to existing objects
//
// Parameters:
// - reader: File reader (must implement io.ReaderAt)
// - address: Heap header address in file
// - sb: Superblock for field sizes
//
// Returns:
// - error: If heap cannot be loaded or format unsupported
//
// Reference: H5HF.c - H5HF_open().
func (fh *WritableFractalHeap) LoadFromFile(reader io.ReaderAt, address uint64, sb *core.Superblock) error {
	if reader == nil {
		return errors.New("reader is nil")
	}
	if sb == nil {
		return errors.New("superblock is nil")
	}
	if address == 0 || address == ^uint64(0) {
		return fmt.Errorf("invalid heap address: 0x%X", address)
	}

	// The core reader checks the header (checksum, doubling table) and
	// reads the live objects for AdoptObjects; the fields the rewrite keeps
	// are decoded here.
	src, err := core.OpenFractalHeap(reader, sb, address)
	if err != nil {
		return fmt.Errorf("failed to open fractal heap: %w", err)
	}
	hdr, err := parseFractalHeapHeader(reader, address, sb.LengthSize, sb.OffsetSize, sb.Endianness)
	if err != nil {
		return fmt.Errorf("failed to open fractal heap: %w", err)
	}

	if hdr.IOFiltersLen != 0 {
		return fmt.Errorf("%w: modifying a filtered fractal heap", utils.ErrNotSupported)
	}
	if !addrDefined(hdr.RootBlockAddr, sb.OffsetSize) {
		return fmt.Errorf("%w: modifying a fractal heap without a root block", utils.ErrNotSupported)
	}

	nf := newLoadedHeap(hdr, src, address, sb)
	// A legacy heap (v0.14.2) was written with header fields inconsistent
	// with its block (the address space and table width); migrateLegacy
	// replaces them with the C values, so its table is not derived here.
	var t *fractalHeapTable
	if !nf.legacy {
		if t, err = buildFractalHeapTable(nf.Header, sb.OffsetSize); err != nil {
			return fmt.Errorf("failed to load fractal heap: %w", err)
		}
		nf.table = t
	}
	if err := nf.loadRootBlock(hdr, reader, sb, t); err != nil {
		return err
	}
	if err := nf.loadFreeSpaceManager(hdr, reader, sb, t); err != nil {
		return err
	}
	if !nf.legacy {
		if err := nf.validateLoadedStats(t); err != nil {
			return fmt.Errorf("failed to load fractal heap: %w", err)
		}
	}

	// The free position is not in the file: the C library keeps free space
	// in its free-space manager, and the iterator offset counts blocks, not
	// objects. AdoptObjects derives it from the live objects.
	nf.adopted = false
	*fh = *nf
	return nil
}

// newLoadedHeap builds the writable heap state LoadFromFile starts from: the
// heap header copied from the file header and the core reader that opened
// it.
func newLoadedHeap(hdr *FractalHeapHeader, src *core.FractalHeap, address uint64,
	sb *core.Superblock) *WritableFractalHeap {
	return &WritableFractalHeap{
		Header: &WritableHeapHeader{
			Version:         hdr.Version,
			HeapIDLength:    hdr.HeapIDLen,
			IOFiltersLength: hdr.IOFiltersLen,
			Flags:           hdr.Flags,

			MaxManagedObjectSize: hdr.MaxManagedObjSize,

			NextHugeObjectID:    hdr.NextHugeObjID,
			HugeObjectBTreeAddr: hdr.HugeObjBTreeAddr,

			FreeSpace:          hdr.FreeSpaceAmount,
			FreeSectionAddress: hdr.FreeSpaceSectionAddr,

			ManagedSpaceSize:      hdr.ManagedObjSpaceSize,
			AllocatedManagedSpace: hdr.ManagedObjAllocSize,
			ManagedSpaceOffset:    hdr.ManagedObjIterOffset,
			NumManagedObjects:     hdr.ManagedObjCount,

			SizeHugeObjects: hdr.HugeObjSize,
			NumHugeObjects:  hdr.HugeObjCount,
			SizeTinyObjects: hdr.TinyObjSize,
			NumTinyObjects:  hdr.TinyObjCount,

			TableWidth:         hdr.TableWidth,
			StartingBlockSize:  hdr.StartingBlockSize,
			MaxDirectBlockSize: hdr.MaxDirectBlockSize,
			MaxHeapSize:        hdr.MaxHeapSize,
			StartingNumRows:    hdr.StartRootIndirectRows,
			RootBlockAddress:   hdr.RootBlockAddr,
			CurrentNumRows:     hdr.CurrentRowCount,

			HeapOffsetSize: hdr.HeapOffsetSize,
			HeapLengthSize: hdr.HeapLengthSize,
		},
		sizeofAddr: sb.OffsetSize, loadedHeaderAddress: address,
		loadedDirectBlockAddress: hdr.RootBlockAddr,
		legacy:                   isLegacyHeapHeader(hdr.HugeObjBTreeAddr, hdr.FreeSpaceSectionAddr),
		src:                      src,
	}
}

// loadRootBlock loads the heap's root: a direct block when the header has no
// root rows, the validated indirect block tree otherwise.
func (fh *WritableFractalHeap) loadRootBlock(hdr *FractalHeapHeader, reader io.ReaderAt,
	sb *core.Superblock, t *fractalHeapTable) error {
	if hdr.CurrentRowCount == 0 {
		return fh.loadRootDirectBlock(hdr, reader, sb, t)
	}
	if fh.legacy {
		return fmt.Errorf("%w: modifying a legacy fractal heap with indirect blocks", utils.ErrNotSupported)
	}
	root, err := fh.src.Layout()
	if err != nil {
		return fmt.Errorf("failed to load fractal heap blocks: %w", err)
	}
	rootIB, err := fh.loadIndirectLayout(root, t)
	if err != nil {
		return fmt.Errorf("failed to load fractal heap blocks: %w", err)
	}
	if uint64(rootIB.Header.NumRows) != uint64(hdr.CurrentRowCount) {
		return fmt.Errorf("%w: fractal heap root indirect block has %d rows, header says %d",
			utils.ErrCorrupt, rootIB.Header.NumRows, hdr.CurrentRowCount)
	}
	fh.RootIndirectBlock = rootIB
	return nil
}

// loadRootDirectBlock loads a heap whose root is a single direct block.
func (fh *WritableFractalHeap) loadRootDirectBlock(hdr *FractalHeapHeader, reader io.ReaderAt,
	sb *core.Superblock, t *fractalHeapTable) error {
	img, err := readRootDirectBlockImage(reader, hdr, fh.loadedHeaderAddress, sb.OffsetSize)
	if err != nil {
		return err
	}
	overhead := uint64(0)
	if t != nil {
		overhead = t.overhead
	}
	// The whole block image, prefix included: the heap offsets of its
	// objects count from the start of the block (H5HFman.c:386-399).
	blk := &WritableDirectBlock{
		HeapHeaderAddress: fh.loadedHeaderAddress, BlockOffset: 0, Size: hdr.StartingBlockSize,
		Objects: img, FreeOffset: overhead, ChecksumEnabled: hdr.ChecksumDirectBlocks,
		addr: hdr.RootBlockAddr, loaded: true,
	}
	fh.DirectBlock = blk
	fh.directByOff = map[uint64]*WritableDirectBlock{0: blk}
	fh.DirectBlocks = make(map[uint64]*WritableDirectBlock)
	return nil
}

// loadFreeSpaceManager loads and validates the free-space manager the heap
// header names, when it has one, and collects its first-row sections.
func (fh *WritableFractalHeap) loadFreeSpaceManager(hdr *FractalHeapHeader, reader io.ReaderAt,
	sb *core.Superblock, t *fractalHeapTable) error {
	if fh.legacy || hdr.FreeSpaceSectionAddr == 0 {
		return nil
	}
	if !addrDefined(hdr.FreeSpaceSectionAddr, sb.OffsetSize) {
		// The undefined address (all ones) means the heap has no manager; any
		// other undefined value is corrupt.
		if hdr.FreeSpaceSectionAddr == heapUndefAddress>>(64-8*uint(sb.OffsetSize)) {
			return nil
		}
		return fmt.Errorf("%w: fractal heap has free-space manager address 0", utils.ErrCorrupt)
	}
	fs, err := parseHeapFreeSpace(reader, sb, fh.Header, t, hdr.FreeSpaceSectionAddr)
	if err != nil {
		return fmt.Errorf("failed to load fractal heap free-space manager: %w", err)
	}
	fh.fsMeta = fs
	for _, sec := range fs.sections {
		if sec.typ == fsHeapSectionFirstRow {
			fh.rowSections = append(fh.rowSections, sec)
		}
	}
	if err := fh.validateFreeSpaceBlocks(); err != nil {
		return err
	}
	return fh.validateRowSections(t)
}

// validateLoadedStats checks the header statistics a loaded heap declares
// against what its block tree and doubling table give: the managed space
// covered by the root rows, the allocated direct block bytes, and a block
// iterator that resolves to a slot boundary (or the end of the covered
// rows). The live-object totals (object count and free space) are checked
// once AdoptObjects knows the live heap IDs.
func (fh *WritableFractalHeap) validateLoadedStats(t *fractalHeapTable) error {
	h := fh.Header
	span, err := t.rootSpan(uint64(h.CurrentNumRows))
	if err != nil {
		return err
	}
	if h.ManagedSpaceSize != span {
		return fmt.Errorf("%w: fractal heap header records %d bytes of managed space, its %d root rows cover %d",
			utils.ErrCorrupt, h.ManagedSpaceSize, h.CurrentNumRows, span)
	}
	var alloc uint64
	for _, blk := range fh.directByOff {
		if alloc, err = utils.SafeAdd(alloc, blk.Size); err != nil {
			return fmt.Errorf("%w: fractal heap allocated size: %w", utils.ErrCorrupt, err)
		}
	}
	if h.AllocatedManagedSpace != alloc {
		return fmt.Errorf("%w: fractal heap header records %d bytes of allocated managed space, its direct blocks total %d",
			utils.ErrCorrupt, h.AllocatedManagedSpace, alloc)
	}
	if h.CurrentNumRows == 0 {
		if h.ManagedSpaceOffset != 0 {
			return fmt.Errorf("%w: fractal heap with a root direct block records block iterator offset %d",
				utils.ErrCorrupt, h.ManagedSpaceOffset)
		}
		return nil
	}
	if _, err := fh.resolveIterLoc(h.ManagedSpaceOffset, t); err != nil {
		return err
	}
	return nil
}

// addrDefined reports whether a heap header address field of sizeofAddr
// bytes is defined: not HADDR_UNDEF (all bits set at that width) and not 0,
// the superblock, which a heap block never is.
func addrDefined(addr uint64, sizeofAddr uint8) bool {
	return addr != 0 && addr != heapUndefAddress>>(64-8*uint(sizeofAddr))
}

// legacyDataStart is where the objects of a legacy heap's block begin: after
// its prefix of signature, version, header address and block offset.
func (fh *WritableFractalHeap) legacyDataStart() uint64 {
	return uint64(4+1) + uint64(fh.sizeofAddr) + uint64(fh.Header.HeapOffsetSize)
}

// AdoptObjects completes LoadFromFile with the heap IDs of every live object
// of the heap, as the indexes that point into it hold them (the name index
// of dense attributes, for example). It must be called before an insert or
// a write.
//
// Every direct block gets the free extents left by the live objects:
// new objects reuse the lowest-offset free extent large enough, and the
// free-space manager is rewritten from these extents on WriteAt so the C
// library can reuse the remaining space too. Duplicate IDs (a name index and
// a creation-order index naming one object) count once.
//
// A legacy heap (isLegacyHeapHeader): every live object is copied into a
// fresh block in the C layout, with the C parameters of a dense attribute
// heap, at the same addresses; the returned map takes each old heap ID
// (as a string of its bytes) to its new one, and the caller must rewrite
// every index record that holds it. For a C heap the map is nil.
func (fh *WritableFractalHeap) AdoptObjects(ids [][]byte) (map[string][]byte, error) {
	if fh.adopted {
		return nil, errors.New("fractal heap objects already adopted")
	}
	if fh.src == nil {
		return nil, errors.New("fractal heap not loaded from a file")
	}
	src := fh.src
	fh.src = nil
	if fh.legacy {
		return fh.migrateLegacy(src, ids)
	}
	t, err := fh.ensureTable()
	if err != nil {
		return nil, err
	}
	occupied, liveBytes, count, err := fh.adoptOccupancy(src, ids, t)
	if err != nil {
		return nil, err
	}
	if fh.Header.NumManagedObjects != count {
		return nil, fmt.Errorf("%w: fractal heap header counts %d managed objects, the live heap IDs name %d",
			utils.ErrCorrupt, fh.Header.NumManagedObjects, count)
	}
	free, err := fh.computeBlockFreeExtents(t, occupied)
	if err != nil {
		return nil, err
	}
	if err := fh.validateFreeSpaceObjectsWith(free); err != nil {
		return nil, err
	}
	total, err := t.totalFree(uint64(fh.Header.CurrentNumRows))
	if err != nil {
		return nil, fmt.Errorf("fractal heap free space: %w", err)
	}
	if liveBytes > total {
		return nil, fmt.Errorf("%w: live heap objects of %d bytes exceed the heap's %d bytes of managed space",
			utils.ErrCorrupt, liveBytes, total)
	}
	if fh.Header.FreeSpace != total-liveBytes {
		return nil, fmt.Errorf("%w: fractal heap header records %d bytes of free space, its %d root rows and %d live object bytes leave %d",
			utils.ErrCorrupt, fh.Header.FreeSpace, fh.Header.CurrentNumRows, liveBytes, total-liveBytes)
	}
	fh.applyAdoptedFree(t, occupied, free)
	fh.liveBytes = liveBytes
	if err := fh.refreshHeaderStats(); err != nil {
		return nil, err
	}
	fh.adopted = true
	return nil, nil //nolint:nilnil // a C heap keeps its heap IDs: no remap
}

// migrateLegacy rewrites a legacy heap in the C layout of a dense attribute
// heap (NewAttributeFractalHeap) at its addresses and returns the heap ID
// remap. Header fields the old writer left inconsistent with its block
// (the address space and table width) take the C values, and both the
// huge-object B-tree and free-space addresses become HADDR_UNDEF in this
// same rewrite, so the heap is never read with mixed offsets.
func (fh *WritableFractalHeap) migrateLegacy(src *core.FractalHeap, ids [][]byte) (map[string][]byte, error) {
	type liveObject struct {
		id    []byte
		start uint64
		data  []byte
	}
	live := make([]liveObject, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[string(id)] {
			continue
		}
		seen[string(id)] = true
		start, _, err := fh.locate(id)
		if err != nil {
			return nil, err
		}
		data, err := src.Object(id)
		if err != nil {
			return nil, fmt.Errorf("live heap object %x: %w", id, err)
		}
		live = append(live, liveObject{id: id, start: start, data: data})
	}
	// Keep the old order in the block.
	slices.SortFunc(live, func(a, b liveObject) int { return cmp.Compare(a.start, b.start) })

	fresh := newFractalHeap(fh.DirectBlock.Size, attrHeapMaxIndex, fh.Header.HeapIDLength)
	fresh.sizeofAddr = fh.sizeofAddr
	t, err := buildFractalHeapTable(fresh.Header, fresh.sizeofAddr)
	if err != nil {
		return nil, err
	}
	fresh.table = t
	fresh.resetDirectBlock()
	remap := make(map[string][]byte, len(live))
	for _, o := range live {
		newID, err := fresh.InsertObject(o.data)
		if err != nil {
			return nil, fmt.Errorf("migrate legacy fractal heap: %w", err)
		}
		remap[string(o.id)] = newID
	}

	fresh.loadedHeaderAddress = fh.loadedHeaderAddress
	fresh.loadedDirectBlockAddress = fh.loadedDirectBlockAddress
	fresh.DirectBlock.HeapHeaderAddress = fh.DirectBlock.HeapHeaderAddress
	fresh.DirectBlock.addr = fh.DirectBlock.addr
	fresh.DirectBlock.loaded = true
	fresh.Header.RootBlockAddress = fh.Header.RootBlockAddress
	fresh.directByOff[0] = fresh.DirectBlock
	*fh = *fresh
	return remap, nil
}

// locate decodes a managed heap ID of a legacy root direct block and returns
// where its object lies in DirectBlock.Objects. Legacy heap offsets count from
// the end of the prefix.
func (fh *WritableFractalHeap) locate(heapID []byte) (start, length uint64, err error) {
	offset, length, err := fh.decodeManagedID(heapID)
	if err != nil {
		return 0, 0, err
	}
	start = offset
	if fh.legacy {
		start = fh.legacyDataStart() + offset
	} else if offset < fh.directBlockOverhead() {
		return 0, 0, fmt.Errorf("%w: heap offset %d in the direct block prefix (%d bytes)",
			ErrObjectNotFound, offset, fh.directBlockOverhead())
	}
	size := uint64(len(fh.DirectBlock.Objects))
	if start > size || length > size-start {
		return 0, 0, fmt.Errorf("%w: object at %d, %d bytes, beyond the %d-byte block",
			ErrObjectNotFound, start, length, size)
	}
	return start, length, nil
}

// resolveObject locates a managed object in the canonical direct blocks and
// returns its block and block-local range. A legacy heap resolves against its
// single root direct block.
func (fh *WritableFractalHeap) resolveObject(heapID []byte) (*WritableDirectBlock, uint64, uint64, error) {
	if fh.legacy {
		start, length, err := fh.locate(heapID)
		if err != nil {
			return nil, 0, 0, err
		}
		return fh.DirectBlock, start, length, nil
	}
	offset, length, err := fh.decodeManagedID(heapID)
	if err != nil {
		return nil, 0, 0, err
	}
	t, err := fh.ensureTable()
	if err != nil {
		return nil, 0, 0, err
	}
	blk, ok := fh.findDirectBlock(offset)
	if !ok {
		return nil, 0, 0, fmt.Errorf("%w: heap object at offset %d is outside the heap's direct blocks",
			ErrObjectNotFound, offset)
	}
	start := offset - blk.BlockOffset
	if start < t.overhead {
		return nil, 0, 0, fmt.Errorf("%w: heap offset %d in the direct block prefix (%d bytes)",
			ErrObjectNotFound, offset, t.overhead)
	}
	end, addErr := utils.SafeAdd(start, length)
	if addErr != nil || end > blk.Size || end > uint64(len(blk.Objects)) {
		return nil, 0, 0, fmt.Errorf("%w: object at %d, %d bytes, beyond its %d-byte direct block",
			ErrObjectNotFound, offset, length, blk.Size)
	}
	return blk, start, length, nil
}

// decodeManagedID decodes the offset and length of a managed heap ID
// (H5HF_MAN_ID_DECODE, H5HFpkg.h:156: flags, then little-endian offset and
// length fields of the heap's sizes).
func (fh *WritableFractalHeap) decodeManagedID(heapID []byte) (offset, length uint64, err error) {
	if len(heapID) < 1 {
		return 0, 0, ErrInvalidObjectID
	}
	flags := heapID[0]
	if version := (flags & 0xC0) >> 6; version != 0 {
		return 0, 0, fmt.Errorf("%w: unsupported version %d", ErrInvalidObjectID, version)
	}
	if idType := HeapIDType(flags & 0x30); idType != HeapIDTypeManaged {
		return 0, 0, fmt.Errorf("%w: only managed objects supported (type %d)", ErrInvalidObjectID, idType)
	}
	offSize, lenSize := int(fh.Header.HeapOffsetSize), int(fh.Header.HeapLengthSize)
	if len(heapID) < 1+offSize+lenSize {
		return 0, 0, fmt.Errorf("%w: %d-byte ID cannot hold a %d-byte offset and a %d-byte length",
			ErrInvalidObjectID, len(heapID), offSize, lenSize)
	}
	offset = readUint(heapID[1:1+offSize], offSize, binary.LittleEndian)
	length = readUint(heapID[1+offSize:1+offSize+lenSize], lenSize, binary.LittleEndian)
	return offset, length, nil
}

// GetObject retrieves object by ID from the fractal heap whose canonical
// blocks are loaded or newly allocated.
//
// Parameters:
// - heapID: object ID (returned from InsertObject)
//
// Returns:
// - []byte: object data
// - error: if ID invalid.
func (fh *WritableFractalHeap) GetObject(heapID []byte) ([]byte, error) {
	blk, start, length, err := fh.resolveObject(heapID)
	if err != nil {
		return nil, err
	}
	return slices.Clone(blk.Objects[start : start+length]), nil
}

// OverwriteObject overwrites an existing object in the heap (same size, in-place).
//
// This function is used for attribute modification when the new attribute data
// is exactly the same size as the old one. The object is modified in-place,
// which is more efficient than delete + insert.
//
// Parameters:
//   - heapID: object ID (from SearchRecord)
//   - newData: new object data (MUST be same size as old data)
//
// Returns:
//   - error: if size doesn't match, ID invalid, or overwrite fails
//
// Reference: H5HF.c - H5HF_write() (in-place modification).
func (fh *WritableFractalHeap) OverwriteObject(heapID, newData []byte) error {
	if !fh.adopted {
		return errors.New("fractal heap loaded from file: AdoptObjects must name its live objects before a change")
	}
	blk, start, length, err := fh.resolveObject(heapID)
	if err != nil {
		return err
	}
	if uint64(len(newData)) != length {
		return fmt.Errorf("size mismatch: old=%d, new=%d (use delete+insert for different sizes)", length, len(newData))
	}
	fh.touchBlock(blk)
	copy(blk.Objects[start:start+length], newData)
	return nil
}

// DeleteObject marks an object as deleted in the fractal heap: its bytes
// become free space in its direct block, merged with adjacent free extents and
// offered to new inserts (and to the C library through the rewritten
// free-space manager).
//
// Parameters:
//   - heapID: object ID to delete
//
// Returns:
//   - error: if ID invalid or deletion fails
//
// Reference: H5HF.c - H5HF_remove() (mark object as free).
func (fh *WritableFractalHeap) DeleteObject(heapID []byte) error {
	if !fh.adopted {
		return errors.New("fractal heap loaded from file: AdoptObjects must name its live objects before a change")
	}
	blk, start, length, err := fh.resolveObject(heapID)
	if err != nil {
		return err
	}
	if length == 0 {
		return fmt.Errorf("%w: cannot delete a zero-length heap object", ErrInvalidObjectID)
	}
	if !fh.legacy {
		if err := ensureNotFree(blk, start, start+length); err != nil {
			return err
		}
	}
	fh.touchBlock(blk)
	clear(blk.Objects[start : start+length])
	if err := addFreeExtent(blk, start, length); err != nil {
		return err
	}
	fh.liveBytes -= length
	fh.Header.NumManagedObjects--
	return fh.refreshHeaderStats()
}

// ensureNotFree refuses deleting an object whose bytes are already free; an
// object range that overlaps a free extent is not a live object (corrupt or
// double-deleted heap ID).
func ensureNotFree(blk *WritableDirectBlock, start, end uint64) error {
	for _, e := range blk.free {
		eEnd := e.start + e.length
		if start < eEnd && e.start < end {
			return fmt.Errorf("%w: heap object [%d, %d) in direct block at heap offset %d overlaps free space",
				ErrObjectNotFound, start, end, blk.BlockOffset)
		}
	}
	return nil
}

// writeUintVar writes a variable-length unsigned integer.
func writeUintVar(buf []byte, value uint64, size int, endianness binary.ByteOrder) {
	switch size {
	case 1:
		buf[0] = uint8(value) //nolint:gosec // G115: Explicit truncation to byte
	case 2:
		endianness.PutUint16(buf[:2], uint16(value)) //nolint:gosec // G115: Size validated by caller
	case 4:
		endianness.PutUint32(buf[:4], uint32(value)) //nolint:gosec // G115: Size validated by caller
	case 8:
		endianness.PutUint64(buf[:8], value)
	default:
		// Variable size - write as bytes
		for i := 0; i < size && i < 8; i++ {
			if endianness == binary.LittleEndian {
				buf[i] = uint8(value >> (8 * i)) //nolint:gosec // G115: Byte extraction from uint64
			} else {
				buf[size-1-i] = uint8(value >> (8 * i)) //nolint:gosec // G115: Byte extraction from uint64
			}
		}
	}
}
