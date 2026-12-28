package core

import (
	"encoding/binary"
	"fmt"

	"github.com/scigolib/hdf5/internal/utils"
)

// FractalHeapBlock is one block of a fractal heap's managed-object block
// tree, read and validated by FractalHeap.Layout. A direct block carries its
// full image (its checksum verified when the heap checksums direct blocks);
// an indirect block carries its row count and one child slot per entry of its
// doubling-table rows, nil where the entry is undefined.
type FractalHeapBlock struct {
	Addr     uint64 // file address of the block
	HeapOff  uint64 // offset of the block in the heap's address space
	Size     uint64 // full serialized size of the block
	Direct   bool   // true for a direct block, false for an indirect block
	Data     []byte // direct blocks: full block image, prefix included
	Nrows    uint64 // indirect blocks: number of rows in the block
	Children []*FractalHeapBlock
}

// layoutState is the traversal state of one Layout call: the bytes charged
// against the file limit and the block addresses already seen, so duplicate
// references and cycles are refused.
type layoutState struct {
	budget   blockBudget
	direct   map[uint64]uint64 // direct block address -> heap offset
	indirect map[uint64]layoutIndirectKey
}

type layoutIndirectKey struct {
	nrows    uint64
	blockOff uint64
}

// Layout reads and validates every block in the heap's managed-object block
// tree: the root direct block, or the root indirect block and every indirect
// and direct block below it. It checks the same invariants as the object
// reader: block signatures and owning heap, block offsets that agree with the
// doubling table, checksums, bounds within the file, duplicate references and
// cycles.
//
// The writer uses Layout to load all blocks of a heap with an indirect root
// (H5HF__man_dblock_locate, H5HFdblock.c:495-583); object reads through
// FractalHeap.Object go through the shared reader caches instead.
func (h *FractalHeap) Layout() (*FractalHeapBlock, error) {
	st := &layoutState{
		budget:   blockBudget{limit: h.limit},
		direct:   make(map[uint64]uint64),
		indirect: make(map[uint64]layoutIndirectKey),
	}

	if h.currRootRows == 0 {
		if h.rootAddr == undefinedAddress {
			return nil, fmt.Errorf("%w: fractal heap has no root block", utils.ErrCorrupt)
		}
		data, err := h.layoutDirectBlock(st, h.rootAddr, h.startBlock, 0)
		if err != nil {
			return nil, err
		}
		return &FractalHeapBlock{
			Addr: h.rootAddr, HeapOff: 0, Size: h.startBlock, Direct: true, Data: data,
		}, nil
	}

	return h.layoutIndirectBlock(st, h.rootAddr, h.currRootRows, 0)
}

// layoutIndirectBlock reads and validates the indirect block at addr with
// nrows rows at heap offset blockOff and recursively lays out its children.
func (h *FractalHeap) layoutIndirectBlock(st *layoutState, addr, nrows, blockOff uint64) (*FractalHeapBlock, error) {
	node, f, err := h.readIndirectBlock(st, addr, nrows, blockOff)
	if err != nil {
		return nil, err
	}
	entries := nrows * h.width
	for i := uint64(0); i < entries; i++ {
		childAddr := f.addr(int(h.sb.OffsetSize))
		if childAddr == undefinedAddress {
			continue
		}
		child, err := h.layoutIndirectEntry(st, blockOff, i/h.width, i%h.width, childAddr)
		if err != nil {
			return nil, err
		}
		node.Children[i] = child
	}
	return node, nil
}

// readIndirectBlock reads and checks the header of the indirect block at
// addr with nrows rows at heap offset blockOff. It returns the block node
// to fill with children and the field reader positioned at its first
// doubling-table entry.
func (h *FractalHeap) readIndirectBlock(st *layoutState, addr, nrows, blockOff uint64) (
	*FractalHeapBlock, *fheapFields, error) {
	if nrows == 0 || nrows > uint64(len(h.rowBlockSize)) {
		return nil, nil, fmt.Errorf("%w: fractal heap indirect block at 0x%X has %d rows, the heap allows at most %d",
			utils.ErrCorrupt, addr, nrows, len(h.rowBlockSize))
	}
	key := layoutIndirectKey{nrows: nrows, blockOff: blockOff}
	if seen, ok := st.indirect[addr]; ok {
		return nil, nil, fmt.Errorf("%w: fractal heap indirect block at 0x%X is reached as two blocks (rows %d at offset %d, rows %d at offset %d)",
			utils.ErrCorrupt, addr, seen.nrows, seen.blockOff, key.nrows, key.blockOff)
	}
	st.indirect[addr] = key

	size := h.indirectBlockSize(nrows)
	if err := st.budget.charge(size, addr, "fractal heap"); err != nil {
		return nil, nil, err
	}
	buf, err := ReadBlock(h.r, h.sb, addr, size, size, "fractal heap indirect block")
	if err != nil {
		return nil, nil, err
	}
	if err := h.checkBlockPrefix(buf, addr, fheapIBlockSig, "indirect"); err != nil {
		return nil, nil, err
	}
	if err := verifyFheapChecksum(h.sb, buf, addr, "indirect block"); err != nil {
		return nil, nil, err
	}
	f := &fheapFields{b: buf, p: fheapPrefixSize + int(h.sb.OffsetSize)}
	if got := f.uint(h.offSize); got != blockOff {
		return nil, nil, fmt.Errorf("%w: fractal heap indirect block at 0x%X has heap offset %d, its parent places it at %d",
			utils.ErrCorrupt, addr, got, blockOff)
	}
	node := &FractalHeapBlock{
		Addr: addr, HeapOff: blockOff, Size: size, Direct: false, Nrows: nrows,
		Children: make([]*FractalHeapBlock, nrows*h.width),
	}
	return node, f, nil
}

// layoutIndirectEntry lays out the child block at (row, col) below the
// indirect block at blockOff: a direct block for a direct row, a child
// indirect block otherwise.
func (h *FractalHeap) layoutIndirectEntry(st *layoutState, blockOff, row, col, childAddr uint64) (*FractalHeapBlock, error) {
	childOff, err := h.childHeapOffset(blockOff, row, col)
	if err != nil {
		return nil, err
	}
	if row < h.maxDirectRows {
		size := h.rowBlockSize[row]
		data, err := h.layoutDirectBlock(st, childAddr, size, childOff)
		if err != nil {
			return nil, err
		}
		return &FractalHeapBlock{Addr: childAddr, HeapOff: childOff, Size: size, Direct: true, Data: data}, nil
	}
	return h.layoutChildIndirect(st, childAddr, row, childOff)
}

// layoutChildIndirect lays out the indirect block named by an entry of row
// row of its parent; the child's row count comes from its block size
// (H5HFdblock.c:534, H5HF__dtable_size_to_rows).
func (h *FractalHeap) layoutChildIndirect(st *layoutState, addr, row, childOff uint64) (*FractalHeapBlock, error) {
	if row >= uint64(len(h.rowBlockSize)) {
		return nil, fmt.Errorf("%w: fractal heap row %d is beyond the heap's %d rows",
			utils.ErrCorrupt, row, len(h.rowBlockSize))
	}
	blockBits := log2Gen(h.rowBlockSize[row])
	if blockBits < h.firstRowBits {
		return nil, fmt.Errorf("%w: row %d's blocks of %d bytes are too small for an indirect block, "+
			"the first row spans 2^%d bytes", utils.ErrCorrupt, row, h.rowBlockSize[row], h.firstRowBits)
	}
	nrows := uint64(blockBits-h.firstRowBits) + 1 //nolint:gosec // G115: blockBits >= firstRowBits checked above

	return h.layoutIndirectBlock(st, addr, nrows, childOff)
}

// childHeapOffset returns the heap offset of the block at (row, col) below
// an indirect block at blockOff, checking the arithmetic.
func (h *FractalHeap) childHeapOffset(blockOff, row, col uint64) (uint64, error) {
	if row >= uint64(len(h.rowBlockOff)) {
		return 0, fmt.Errorf("%w: fractal heap row %d is beyond the heap's %d rows",
			utils.ErrCorrupt, row, len(h.rowBlockOff))
	}
	rel, err := utils.SafeMultiply(col, h.rowBlockSize[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	off, err := utils.SafeAdd(blockOff, h.rowBlockOff[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	off, err = utils.SafeAdd(off, rel)
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	return off, nil
}

// layoutDirectBlock reads and validates the direct block at addr of size
// bytes at heap offset blockOff, returning its full image.
func (h *FractalHeap) layoutDirectBlock(st *layoutState, addr, size, blockOff uint64) ([]byte, error) {
	if h.dblockOverhead > size {
		return nil, fmt.Errorf("%w: fractal heap direct block of %d bytes is smaller than its %d-byte header",
			utils.ErrCorrupt, size, h.dblockOverhead)
	}
	if prevOff, ok := st.direct[addr]; ok {
		return nil, fmt.Errorf("%w: fractal heap direct block at 0x%X is reached as two blocks (offsets %d and %d)",
			utils.ErrCorrupt, addr, prevOff, blockOff)
	}
	if end, err := utils.SafeAdd(addr, size); err != nil || (h.limit > 0 && end > h.limit) {
		return nil, fmt.Errorf("%w: fractal heap direct block at 0x%X of %d bytes is beyond the file's %d bytes",
			utils.ErrCorrupt, addr, size, h.limit)
	}
	if err := st.budget.charge(size, addr, "fractal heap"); err != nil {
		return nil, err
	}
	buf, err := ReadBlock(h.r, h.sb, addr, size, size, "fractal heap direct block")
	if err != nil {
		return nil, err
	}
	if err := h.checkBlockPrefix(buf, addr, fheapDBlockSig, "direct"); err != nil {
		return nil, err
	}
	o := int(h.sb.OffsetSize)
	if got := fheapUint(buf[fheapPrefixSize+o : fheapPrefixSize+o+h.offSize]); got != blockOff {
		return nil, fmt.Errorf("%w: fractal heap direct block at 0x%X has heap offset %d, its parent places it at %d",
			utils.ErrCorrupt, addr, got, blockOff)
	}
	if h.checksumDBlocks {
		at := h.dblockOverhead - fheapChecksumSize
		stored := binary.LittleEndian.Uint32(buf[at:])
		clear(buf[at : at+fheapChecksumSize])
		if computed := JenkinsChecksum(buf); computed != stored {
			return nil, fmt.Errorf("%w: fractal heap direct block at 0x%X has checksum 0x%08X, computed 0x%08X",
				utils.ErrCorrupt, addr, stored, computed)
		}
		binary.LittleEndian.PutUint32(buf[at:], stored)
	}
	st.direct[addr] = blockOff

	return buf, nil
}
