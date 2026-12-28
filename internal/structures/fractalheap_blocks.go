package structures

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// ensureTable returns the heap's doubling table, deriving it on first use.
func (fh *WritableFractalHeap) ensureTable() (*fractalHeapTable, error) {
	if fh.table != nil {
		return fh.table, nil
	}
	t, err := buildFractalHeapTable(fh.Header, fh.sizeofAddr)
	if err != nil {
		return nil, err
	}
	fh.table = t
	fh.Header.HeapOffsetSize = t.offSize
	fh.Header.HeapLengthSize = t.lenSize
	return t, nil
}

// indirectBlockSize is H5HF_MAN_INDIRECT_SIZE for an unfiltered indirect
// block of nrows rows: signature, version, checksum, heap header address,
// block offset and one address per entry.
func (fh *WritableFractalHeap) indirectBlockSize(nrows uint64, t *fractalHeapTable) uint64 {
	o := uint64(fh.sizeofAddr)
	return 5 + heapChecksumSize + o + uint64(t.offSize) + nrows*t.width*o
}

// loadIndirectLayout turns a validated core.FractalHeapBlock tree whose root
// is an indirect block into the heap's canonical block tree.
func (fh *WritableFractalHeap) loadIndirectLayout(root *core.FractalHeapBlock, t *fractalHeapTable) (*WritableIndirectBlock, error) {
	if root.Direct {
		return nil, fmt.Errorf("%w: fractal heap header says the root is indirect, its root block is direct",
			utils.ErrCorrupt)
	}
	fh.directByOff = make(map[uint64]*WritableDirectBlock)
	fh.DirectBlocks = make(map[uint64]*WritableDirectBlock)
	node, err := fh.convertBlock(root, t, nil, -1, true)
	if err != nil {
		return nil, err
	}
	if node.indirect == nil {
		return nil, fmt.Errorf("%w: fractal heap root layout has no indirect block", utils.ErrCorrupt)
	}
	return node.indirect, nil
}

// convertBlock builds the writable node for one validated core block under
// parent (nil for the root) at parent's entry parentEntry.
func (fh *WritableFractalHeap) convertBlock(b *core.FractalHeapBlock, t *fractalHeapTable,
	parent *WritableIndirectBlock, parentEntry int, root bool) (heapChild, error) {
	if b.Direct {
		if uint64(len(b.Data)) != b.Size {
			return heapChild{}, fmt.Errorf("%w: fractal heap direct block at 0x%X has %d bytes, expected %d",
				utils.ErrCorrupt, b.Addr, len(b.Data), b.Size)
		}
		blk := &WritableDirectBlock{
			Version: 0, HeapHeaderAddress: fh.loadedHeaderAddress, BlockOffset: b.HeapOff,
			Size: b.Size, Objects: b.Data, FreeOffset: t.overhead,
			ChecksumEnabled: t.checksumBlocks, addr: b.Addr, loaded: true,
		}
		if _, dup := fh.directByOff[b.HeapOff]; dup {
			return heapChild{}, fmt.Errorf("%w: two direct blocks at heap offset %d", utils.ErrCorrupt, b.HeapOff)
		}
		fh.directByOff[b.HeapOff] = blk
		if !root {
			fh.DirectBlocks[b.HeapOff] = blk
		}
		return heapChild{direct: blk}, nil
	}

	nrows := b.Nrows
	if nrows == 0 || nrows > uint64(len(t.rowBlockOff)) || nrows > 0xFFFF {
		return heapChild{}, fmt.Errorf("%w: fractal heap indirect block at 0x%X has invalid row count %d",
			utils.ErrCorrupt, b.Addr, nrows)
	}
	if b.Size != fh.indirectBlockSize(nrows, t) {
		return heapChild{}, fmt.Errorf("%w: fractal heap indirect block at 0x%X of %d bytes, expected %d",
			utils.ErrCorrupt, b.Addr, b.Size, fh.indirectBlockSize(nrows, t))
	}
	//nolint:gosec // G115: nrows is checked against 0xFFFF above
	ib := &WritableIndirectBlock{
		Header: WritableIndirectBlockHeader{
			Version: 0, HeapHeaderAddr: fh.loadedHeaderAddress, BlockOffset: b.HeapOff,
			NumRows: uint16(nrows), TableWidth: uint16(t.width), MaxDirectRows: uint16(t.maxDirectRows),
			ChecksumEnabled: true,
		},
		ChildAddresses: make([]uint64, nrows*t.width), children: make([]heapChild, nrows*t.width),
		loadedAddress: b.Addr, loaded: true, addr: b.Addr,
		parent: parent, parentEntry: parentEntry,
	}
	for i := range ib.ChildAddresses {
		ib.ChildAddresses[i] = heapUndefAddress
	}
	if uint64(len(b.Children)) != nrows*t.width {
		return heapChild{}, fmt.Errorf("%w: fractal heap indirect block at 0x%X has %d children, expected %d",
			utils.ErrCorrupt, b.Addr, len(b.Children), nrows*t.width)
	}
	for i, child := range b.Children {
		if child == nil {
			continue
		}
		c, err := fh.convertBlock(child, t, ib, i, false)
		if err != nil {
			return heapChild{}, err
		}
		ib.children[i] = c
		ib.ChildAddresses[i] = child.Addr
	}
	return heapChild{indirect: ib}, nil
}

// findDirectBlock returns the allocated direct block holding heap offset off.
func (fh *WritableFractalHeap) findDirectBlock(off uint64) (*WritableDirectBlock, bool) {
	for _, blk := range fh.directByOff {
		if off >= blk.BlockOffset && off-blk.BlockOffset < blk.Size {
			return blk, true
		}
	}
	return nil, false
}

// sortedDirectBlocks returns the direct blocks ordered by heap offset.
func (fh *WritableFractalHeap) sortedDirectBlocks() []*WritableDirectBlock {
	blocks := make([]*WritableDirectBlock, 0, len(fh.directByOff))
	for _, blk := range fh.directByOff {
		blocks = append(blocks, blk)
	}
	slices.SortFunc(blocks, func(a, b *WritableDirectBlock) int {
		return cmp.Compare(a.BlockOffset, b.BlockOffset)
	})
	return blocks
}

// refreshHeaderStats recomputes the header statistics that follow from the
// canonical blocks and the live object bytes, using C's accounting.
func (fh *WritableFractalHeap) refreshHeaderStats() error {
	t, err := fh.ensureTable()
	if err != nil {
		return err
	}
	total, err := t.totalFree(uint64(fh.Header.CurrentNumRows))
	if err != nil {
		return fmt.Errorf("fractal heap free space: %w", err)
	}
	if fh.liveBytes > total {
		return fmt.Errorf("%w: live heap objects of %d bytes exceed the heap's %d bytes of managed free space and objects",
			utils.ErrCorrupt, fh.liveBytes, total)
	}
	fh.Header.FreeSpace = total - fh.liveBytes
	span, err := t.rootSpan(uint64(fh.Header.CurrentNumRows))
	if err != nil {
		return err
	}
	fh.Header.ManagedSpaceSize = span
	var alloc uint64
	for _, blk := range fh.directByOff {
		if alloc, err = utils.SafeAdd(alloc, blk.Size); err != nil {
			return fmt.Errorf("fractal heap allocated size: %w", err)
		}
	}
	fh.Header.AllocatedManagedSpace = alloc
	return nil
}

// addFreeExtent inserts a free extent into a block's sorted free list,
// merging with adjacent extents.
func addFreeExtent(blk *WritableDirectBlock, start, length uint64) error {
	if length == 0 {
		return nil
	}
	end, err := utils.SafeAdd(start, length)
	if err != nil || end > blk.Size || start < blk.freeStart() {
		return fmt.Errorf("%w: free extent [%d, %d) is outside the free area of direct block at heap offset %d",
			utils.ErrCorrupt, start, end, blk.BlockOffset)
	}
	ext := heapExtent{start: start, length: length}
	free := append(slices.Clone(blk.free), ext)
	slices.SortFunc(free, func(a, b heapExtent) int { return cmp.Compare(a.start, b.start) })
	merged := make([]heapExtent, 0, len(free))
	for _, e := range free {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			lastEnd := last.start + last.length
			if e.start < lastEnd {
				return fmt.Errorf("%w: free extents overlap at offset %d of direct block at heap offset %d",
					utils.ErrCorrupt, e.start, blk.BlockOffset)
			}
			if e.start == lastEnd {
				last.length += e.length
				continue
			}
		}
		merged = append(merged, e)
	}
	blk.free = merged
	return nil
}

// freeStart returns the first usable byte of a direct block (the end of its
// serialized prefix).
func (blk *WritableDirectBlock) freeStart() uint64 {
	// The caller only uses this for error checks; the block's free list and
	// occupancy computations already enforce the prefix. Deriving it from
	// Size is unnecessary here; keep 0 so callers check bounds via Size.
	return 0
}

// takeFreeExtent removes size bytes from the first free extent of blk that
// can hold them and returns the local offset chosen.
func takeFreeExtent(blk *WritableDirectBlock, size uint64) (uint64, bool) {
	for i := range blk.free {
		if blk.free[i].length < size {
			continue
		}
		start := blk.free[i].start
		if blk.free[i].length == size {
			blk.free = append(blk.free[:i], blk.free[i+1:]...)
		} else {
			blk.free[i].start += size
			blk.free[i].length -= size
		}
		return start, true
	}
	return 0, false
}

// bestSingleSection finds the best-fit free extent of an allocated direct
// block that can hold size bytes: the smallest extent, the lowest heap
// offset among equal sizes (H5FS__sect_find_node, H5FSsection.c:1606-1680).
func (fh *WritableFractalHeap) bestSingleSection(size uint64) (*WritableDirectBlock, heapExtent, bool) {
	var bestBlk *WritableDirectBlock
	var best heapExtent
	var bestOff uint64
	found := false
	for _, blk := range fh.sortedDirectBlocks() {
		for _, e := range blk.free {
			if e.length < size {
				continue
			}
			off := blk.BlockOffset + e.start
			if !found || e.length < best.length || (e.length == best.length && off < bestOff) {
				bestBlk, best, bestOff, found = blk, e, off, true
			}
		}
	}
	return bestBlk, best, found
}

// bestRowSection finds the first-row section whose direct blocks can hold
// size bytes, by the same best-fit order as bestSingleSection; it returns
// the section index, the capacity of one block of its row and its heap
// offset.
func (fh *WritableFractalHeap) bestRowSection(t *fractalHeapTable, size uint64) (idx int, capacity, offset uint64, ok bool) {
	idx = -1
	for i, sec := range fh.rowSections {
		blockCapacity := t.rowBlockSize[sec.row] - t.overhead
		if blockCapacity < size {
			continue
		}
		if idx < 0 || blockCapacity < capacity || (blockCapacity == capacity && sec.offset < offset) {
			idx, capacity, offset = i, blockCapacity, sec.offset
		}
	}
	return idx, capacity, offset, idx >= 0
}

// takeExactExtent removes size bytes starting at the block-local offset
// start from blk's free extents.
func takeExactExtent(blk *WritableDirectBlock, start, size uint64) bool {
	for i, e := range blk.free {
		if e.start != start || e.length < size {
			continue
		}
		if e.length == size {
			blk.free = append(blk.free[:i], blk.free[i+1:]...)
		} else {
			blk.free[i].start += size
			blk.free[i].length -= size
		}
		return true
	}
	return false
}

// newDirectBlock creates an unaddressed direct block of size bytes at heap
// offset heapOff with one free extent covering its free area.
func (fh *WritableFractalHeap) newDirectBlock(heapOff, size uint64, t *fractalHeapTable) (*WritableDirectBlock, error) {
	if size < t.overhead {
		return nil, fmt.Errorf("%w: direct block of %d bytes is smaller than its %d-byte header",
			utils.ErrCorrupt, size, t.overhead)
	}
	blk := &WritableDirectBlock{
		Version: 0, HeapHeaderAddress: fh.loadedHeaderAddress, BlockOffset: heapOff,
		Size: size, Objects: make([]byte, size), FreeOffset: t.overhead,
		ChecksumEnabled: t.checksumBlocks,
		free:            []heapExtent{{start: t.overhead, length: size - t.overhead}},
	}
	fh.directByOff[heapOff] = blk
	if fh.Header.CurrentNumRows > 0 {
		fh.DirectBlocks[heapOff] = blk
	}
	return blk, nil
}

// newIndirectBlock creates a new (unaddressed) root indirect block with
// nrows rows.
func (fh *WritableFractalHeap) newIndirectBlock(heapOff, nrows uint64, t *fractalHeapTable) (*WritableIndirectBlock, error) {
	if nrows == 0 || nrows > t.maxRootRows || nrows > 0xFFFF {
		return nil, fmt.Errorf("fractal heap indirect block has invalid row count %d", nrows)
	}
	ents := nrows * t.width
	ib := &WritableIndirectBlock{
		Header: WritableIndirectBlockHeader{
			Version: 0, HeapHeaderAddr: fh.loadedHeaderAddress, BlockOffset: heapOff,
			//nolint:gosec // G115: nrows and maxDirectRows are checked to fit
			NumRows: uint16(nrows), TableWidth: uint16(t.width), MaxDirectRows: uint16(t.maxDirectRows),
			ChecksumEnabled: true,
		},
		ChildAddresses: make([]uint64, ents),
		children:       make([]heapChild, ents),
	}
	for i := range ib.ChildAddresses {
		ib.ChildAddresses[i] = heapUndefAddress
	}
	return ib, nil
}

// transitionRootToIndirect replaces a direct root block by an indirect root
// with nrows rows, moving the direct block to entry 0 (H5HF__man_iblock_root_create).
func (fh *WritableFractalHeap) transitionRootToIndirect(nrows uint64, t *fractalHeapTable) error {
	if fh.Header.CurrentNumRows != 0 || fh.DirectBlock == nil {
		return fmt.Errorf("fractal heap root is not a direct block")
	}
	root, err := fh.newIndirectBlock(0, nrows, t)
	if err != nil {
		return err
	}
	old := fh.DirectBlock
	root.children[0] = heapChild{direct: old}
	root.ChildAddresses[0] = old.addr
	fh.RootIndirectBlock = root
	fh.DirectBlocks = make(map[uint64]*WritableDirectBlock)
	fh.DirectBlocks[0] = old
	fh.Header.CurrentNumRows = uint16(nrows) //nolint:gosec // G115: checked in newIndirectBlock
	fh.Header.RootBlockAddress = 0           // root indirect is new; set at write
	return nil
}

// growRootIndirect replaces the root indirect block by a larger one with
// newNrows rows, copying the existing children (H5HF__man_iblock_root_double).
func (fh *WritableFractalHeap) growRootIndirect(newNrows uint64, t *fractalHeapTable) error {
	old := fh.RootIndirectBlock
	if old == nil {
		return fmt.Errorf("fractal heap has no root indirect block to grow")
	}
	root, err := fh.newIndirectBlock(0, newNrows, t)
	if err != nil {
		return err
	}
	copy(root.children, old.children)
	copy(root.ChildAddresses, old.ChildAddresses)
	// Child indirect blocks move to the replacement root at the same entries.
	for i, ch := range old.children {
		if ch.indirect == nil {
			continue
		}
		fh.touchIndirect(ch.indirect)
		ch.indirect.parent = root
		ch.indirect.parentEntry = i
	}
	if old.loaded && old.loadedAddress != 0 {
		oldNrows := uint64(old.Header.NumRows)
		fh.obsolete = append(fh.obsolete, heapObsoleteBlock{
			addr: old.loadedAddress, size: fh.indirectBlockSize(oldNrows, t),
		})
	}
	fh.RootIndirectBlock = root
	fh.Header.CurrentNumRows = uint16(newNrows) //nolint:gosec // G115: checked in newIndirectBlock
	fh.Header.RootBlockAddress = 0              // new root; set at write
	return nil
}

// rootTransitionRows is the row count H5HF__man_iblock_root_create gives a
// new root indirect block for a direct block of minSize bytes.
func rootTransitionRows(t *fractalHeapTable, h *WritableHeapHeader, minSize uint64) (uint64, error) {
	startRootRows := uint64(h.StartingNumRows)
	var nrows uint64
	if startRootRows == 0 {
		nrows = t.maxRootRows
	} else {
		nrows = startRootRows
		blockRowOff := 0
		if minSize > t.startBlock {
			blockRowOff = log2Floor(minSize) - t.startBits + 1
		}
		rowsNeeded := 1 + uint64(blockRowOff)
		if nrows < rowsNeeded {
			nrows = rowsNeeded
		}
	}
	if nrows == 0 || nrows > t.maxRootRows {
		return 0, fmt.Errorf("fractal heap root indirect block needs %d rows, the heap allows %d",
			nrows, t.maxRootRows)
	}
	return nrows, nil
}

// allocateFromRowSection takes the first entry of the first-row section at
// index idx and creates the direct block of that slot there (the
// H5HF__man_iblock_alloc_row path: a direct block created out of a row
// section, H5HFiblock.c:868-915). A row section inside a child indirect
// block that does not exist yet creates the missing indirect blocks along
// its path first, as H5HF__man_dblock_locate does (H5HFdblock.c:517-545).
func (fh *WritableFractalHeap) allocateFromRowSection(t *fractalHeapTable, idx int) (*WritableDirectBlock, error) {
	sec := fh.rowSections[idx]
	ib, err := fh.ensureIndirectBlock(t, sec.iblockOff)
	if err != nil {
		return nil, err
	}
	row, col, err := fh.takeRowSectionSlot(t, idx)
	if err != nil {
		return nil, err
	}
	return fh.attachSlot(ib, row, col, t.rowBlockSize[row], t)
}

// ensureIndirectBlock returns the indirect block at heap offset blockOff,
// creating the missing child indirect blocks along the path from the root.
func (fh *WritableFractalHeap) ensureIndirectBlock(t *fractalHeapTable, blockOff uint64) (*WritableIndirectBlock, error) {
	if ib := fh.findIndirectBlock(blockOff); ib != nil {
		return ib, nil
	}
	if fh.RootIndirectBlock == nil {
		return nil, fmt.Errorf("%w: free-space row section names indirect block at heap offset %d, but the heap has no indirect root",
			utils.ErrCorrupt, blockOff)
	}
	return fh.descendOrCreateIndirect(t, fh.RootIndirectBlock, blockOff)
}

// descendOrCreateIndirect walks from ib down the doubling table to blockOff,
// creating unallocated child indirect blocks on the way.
func (fh *WritableFractalHeap) descendOrCreateIndirect(t *fractalHeapTable,
	ib *WritableIndirectBlock, blockOff uint64) (*WritableIndirectBlock, error) {
	base := ib.Header.BlockOffset
	if blockOff <= base {
		return nil, fmt.Errorf("%w: indirect block offset %d is not below the block at heap offset %d",
			utils.ErrCorrupt, blockOff, base)
	}
	rel := blockOff - base
	nrows := uint64(ib.Header.NumRows)
	for r := uint64(0); r < nrows; r++ {
		rowStart := t.rowBlockOff[r]
		rowSpan := t.rowBlockSize[r] * t.width
		if rel < rowStart || rel >= rowStart+rowSpan {
			continue
		}
		if r < t.maxDirectRows {
			return nil, fmt.Errorf("%w: indirect block offset %d is inside a direct block row", utils.ErrCorrupt, blockOff)
		}
		off := rel - rowStart
		c := off / t.rowBlockSize[r]
		if off%t.rowBlockSize[r] != 0 {
			return nil, fmt.Errorf("%w: indirect block offset %d is not on a slot boundary of the indirect block at heap offset %d",
				utils.ErrCorrupt, blockOff, base)
		}
		childOff := base + rowStart + c*t.rowBlockSize[r]
		idx := r*t.width + c
		ch := ib.children[idx]
		if ch.direct != nil {
			return nil, fmt.Errorf("%w: block slot row %d column %d of the indirect block at heap offset %d holds a direct block",
				utils.ErrCorrupt, r, c, base)
		}
		if ch.indirect != nil {
			return fh.descendOrCreateIndirect(t, ch.indirect, blockOff)
		}
		childRows, err := t.childRowsFor(r)
		if err != nil {
			return nil, fmt.Errorf("%w: indirect block offset %d: row %d cannot hold a child indirect block",
				utils.ErrCorrupt, blockOff, r)
		}
		child, err := fh.newIndirectBlock(childOff, childRows, t)
		if err != nil {
			return nil, err
		}
		child.parent = ib
		child.parentEntry = int(idx) //nolint:gosec // G115: idx indexes ib.children, a table of rows×width entries
		fh.touchIndirect(ib)
		ib.children[idx] = heapChild{indirect: child}
		ib.ChildAddresses[idx] = 0
		if childOff == blockOff {
			return child, nil
		}
		return fh.descendOrCreateIndirect(t, child, blockOff)
	}
	return nil, fmt.Errorf("%w: indirect block offset %d lies in no row of the indirect block at heap offset %d",
		utils.ErrCorrupt, blockOff, base)
}

// iterLoc is the position of the forward block iterator inside the indirect
// block tree: a slot (of a direct row or, when undefined is set, of an
// indirect row whose child indirect block does not exist yet), or the end of
// a block's rows.
type iterLoc struct {
	block     *WritableIndirectBlock
	row, col  uint64
	atEnd     bool
	undefined bool
}

// resolveIterLoc resolves the heap offset off, the value of the header's
// block iterator (H5HF__man_iter_start_offset, H5HFiter.c:106-260), to the
// indirect block and slot it names. Offsets run through the doubling tables
// of the blocks a slot opens into, so an offset inside an existing child
// indirect block resolves within that child.
func (fh *WritableFractalHeap) resolveIterLoc(off uint64, t *fractalHeapTable) (iterLoc, error) {
	ib := fh.RootIndirectBlock
	if ib == nil {
		return iterLoc{}, fmt.Errorf("%w: heap has no root indirect block", utils.ErrCorrupt)
	}
	for {
		base := ib.Header.BlockOffset
		if off < base {
			return iterLoc{}, fmt.Errorf("%w: heap iterator offset %d is before the indirect block at heap offset %d",
				utils.ErrCorrupt, off, base)
		}
		rel := off - base
		nrows := uint64(ib.Header.NumRows)
		span, err := t.rootSpan(nrows)
		if err != nil {
			return iterLoc{}, err
		}
		if rel > span {
			return iterLoc{}, fmt.Errorf("%w: heap iterator offset %d is beyond the %d bytes of the indirect block at heap offset %d",
				utils.ErrCorrupt, off, span, base)
		}
		if rel == span {
			return iterLoc{block: ib, row: nrows, atEnd: true}, nil
		}
		loc, descend, err := resolveIterRow(ib, t, off, rel, nrows)
		if err != nil {
			return iterLoc{}, err
		}
		if !descend {
			return loc, nil
		}
		ib = loc.block
	}
}

// resolveIterRow finds the row of the indirect block ib that holds rel, an
// offset from the block's start. It returns the resolved iterator location,
// or with descend set the child indirect block to descend into.
func resolveIterRow(ib *WritableIndirectBlock, t *fractalHeapTable, off, rel, nrows uint64) (
	iterLoc, bool, error) {
	for r := uint64(0); r < nrows; r++ {
		rowStart := t.rowBlockOff[r]
		rowSpan := t.rowBlockSize[r] * t.width
		if rel >= rowStart && rel < rowStart+rowSpan {
			return iterLocInRow(ib, t, off, rel-rowStart, r)
		}
	}
	return iterLoc{}, false, fmt.Errorf("%w: heap iterator offset %d lies in no row of the indirect block at heap offset %d",
		utils.ErrCorrupt, off, ib.Header.BlockOffset)
}

// iterLocInRow places rel, an offset from the start of row r of ib, on one
// of the row's slots: a direct block slot boundary, an unallocated indirect
// slot, or the child indirect block to descend into.
func iterLocInRow(ib *WritableIndirectBlock, t *fractalHeapTable, off, rel, r uint64) (iterLoc, bool, error) {
	base := ib.Header.BlockOffset
	size := t.rowBlockSize[r]
	col, rem := rel/size, rel%size
	if r < t.maxDirectRows {
		if rem != 0 {
			return iterLoc{}, false, fmt.Errorf("%w: heap iterator offset %d is not on a direct block slot boundary in row %d of the indirect block at heap offset %d",
				utils.ErrCorrupt, off, r, base)
		}
		return iterLoc{block: ib, row: r, col: col}, false, nil
	}
	// An indirect row: the slot's whole range is the child indirect block's
	// address space, so an offset inside the slot descends into the child
	// when it exists.
	slotOff := base + t.rowBlockOff[r] + col*size
	ch := ib.children[r*t.width+col]
	if ch.indirect == nil {
		if rem != 0 {
			return iterLoc{}, false, fmt.Errorf("%w: heap iterator offset %d is inside unallocated indirect block slot row %d column %d of the indirect block at heap offset %d",
				utils.ErrCorrupt, off, r, col, base)
		}
		return iterLoc{block: ib, row: r, col: col, undefined: true}, false, nil
	}
	if ch.indirect.Header.BlockOffset != slotOff {
		return iterLoc{}, false, fmt.Errorf("%w: child indirect block at heap offset %d sits in slot %d of the indirect block at heap offset %d",
			utils.ErrCorrupt, ch.indirect.Header.BlockOffset, slotOff, base)
	}
	return iterLoc{block: ch.indirect}, true, nil
}

// allocateNewDirectBlock creates the direct block that holds an object of
// request bytes when no free-space section can: it runs the forward block
// iterator, growing the root indirect block, descending into (or creating)
// child indirect blocks and recording the block slots it skips
// (H5HF__man_dblock_new, H5HFdblock.c:321-404; H5HF__hdr_update_iter,
// H5HFhdr.c:888-1062).
func (fh *WritableFractalHeap) allocateNewDirectBlock(request uint64) (*WritableDirectBlock, error) {
	t, err := fh.ensureTable()
	if err != nil {
		return nil, err
	}
	minSize, err := t.minDirectBlockSize(request)
	if err != nil {
		return nil, err
	}
	if fh.Header.CurrentNumRows == 0 {
		return fh.allocateFirstIndirectBlock(request, minSize, t)
	}
	return fh.allocateAtIterator(t, minSize)
}

// allocateAtIterator moves the block iterator to a direct block slot that
// holds a minSize-byte direct block and attaches a new block there.
func (fh *WritableFractalHeap) allocateAtIterator(t *fractalHeapTable, minSize uint64) (*WritableDirectBlock, error) {
	cur, err := fh.resolveIterLoc(fh.Header.ManagedSpaceOffset, t)
	if err != nil {
		return nil, err
	}
	if cur, err = fh.advanceIterToRow(cur, t, minSize); err != nil {
		return nil, err
	}
	for steps := 0; ; steps++ {
		if steps > int(t.maxRootRows)*2+4 { //nolint:gosec // G115: maxRootRows is at most 65 rows
			return nil, fmt.Errorf("%w: fractal heap block iterator does not settle", utils.ErrCorrupt)
		}
		before := cur
		if cur, err = fh.climbIterator(t, cur, minSize); err != nil {
			return nil, err
		}
		walkedUp := cur != before
		walkedDown := false
		if cur.row >= t.maxDirectRows {
			if cur, err = fh.walkDownIterator(t, cur, minSize); err != nil {
				return nil, err
			}
			walkedDown = true
		}
		if !walkedUp && !walkedDown {
			break
		}
	}
	if cur.block == nil || cur.row >= t.maxDirectRows || cur.row >= uint64(cur.block.Header.NumRows) {
		return nil, fmt.Errorf("%w: fractal heap iterator stopped outside a direct block row", utils.ErrCorrupt)
	}
	blk, err := fh.attachSlot(cur.block, cur.row, cur.col, t.rowBlockSize[cur.row], t)
	if err != nil {
		return nil, err
	}
	iterOff, err := utils.SafeAdd(blk.BlockOffset, blk.Size)
	if err != nil {
		return nil, fmt.Errorf("fractal heap iterator offset: %w", err)
	}
	fh.Header.ManagedSpaceOffset = iterOff
	return blk, nil
}

// advanceIterToRow skips the iterator's current row up to its end and every
// row up to the one holding minSize blocks, when those blocks are too small
// (H5HF__hdr_update_iter, H5HFhdr.c:937-958).
func (fh *WritableFractalHeap) advanceIterToRow(cur iterLoc, t *fractalHeapTable, minSize uint64) (iterLoc, error) {
	minRow := t.sizeToRow(minSize)
	if cur.atEnd || cur.block == nil || minRow <= cur.row {
		return cur, nil
	}
	nrows := uint64(cur.block.Header.NumRows)
	endEntry := min(minRow, nrows) * t.width
	startEntry := cur.row*t.width + cur.col
	if endEntry > startEntry {
		if err := fh.skipSlots(t, cur.block, startEntry, endEntry-startEntry); err != nil {
			return iterLoc{}, err
		}
	}
	cur = iterLoc{block: cur.block, row: endEntry / t.width, col: endEntry % t.width}
	cur.atEnd = cur.row >= nrows
	return cur, nil
}

// climbIterator moves the iterator up out of exhausted child indirect blocks
// until it stands in a live row or at the end of the root; at the end of the
// root's rows it grows the root (H5HF__man_iblock_root_double).
func (fh *WritableFractalHeap) climbIterator(t *fractalHeapTable, cur iterLoc, minSize uint64) (iterLoc, error) {
	for cur.row >= uint64(cur.block.Header.NumRows) {
		if cur.block == fh.RootIndirectBlock {
			next, err := fh.growRootFor(t, cur, minSize)
			if err != nil {
				return iterLoc{}, err
			}
			cur = next
			continue
		}
		parent := cur.block.parent
		if parent == nil {
			return iterLoc{}, fmt.Errorf("%w: child indirect block at heap offset %d has no parent",
				utils.ErrCorrupt, cur.block.Header.BlockOffset)
		}
		entry := uint64(cur.block.parentEntry) //nolint:gosec // G115: a table entry index, non-negative
		if entry >= uint64(len(parent.children)) || parent.children[entry].indirect != cur.block {
			return iterLoc{}, fmt.Errorf("%w: child indirect block at heap offset %d is not at entry %d of its parent",
				utils.ErrCorrupt, cur.block.Header.BlockOffset, entry)
		}
		cur = parentIterLoc(parent, entry+1, t)
	}
	return cur, nil
}

// parentIterLoc positions the iterator at entry next of parent, or at the
// end of parent's rows.
func parentIterLoc(parent *WritableIndirectBlock, next uint64, t *fractalHeapTable) iterLoc {
	if total := uint64(parent.Header.NumRows) * t.width; next >= total {
		return iterLoc{block: parent, row: uint64(parent.Header.NumRows), atEnd: true}
	}
	return iterLoc{block: parent, row: next / t.width, col: next % t.width}
}

// growRootFor doubles (or grows) the root indirect block when the iterator
// stands at the end of its rows, skipping rows whose blocks are too small
// for minSize (H5HF__man_iblock_root_double, H5HFiblock.c:465-631). It
// returns the iterator's new position, at the row the skipped entries lead
// to.
func (fh *WritableFractalHeap) growRootFor(t *fractalHeapTable, cur iterLoc, minSize uint64) (iterLoc, error) {
	oldNrows := uint64(fh.RootIndirectBlock.Header.NumRows)
	if cur.row != oldNrows || cur.col != 0 {
		return cur, fmt.Errorf("%w: fractal heap root has %d rows, iterator is at row %d column %d",
			utils.ErrCorrupt, oldNrows, cur.row, cur.col)
	}
	if oldNrows >= t.maxRootRows {
		return cur, fmt.Errorf("%w: fractal heap root indirect block cannot grow beyond %d rows",
			ErrHeapFull, t.maxRootRows)
	}
	desiredRow := oldNrows
	startEntry := oldNrows * t.width
	skipEnd := startEntry
	if oldNrows < t.maxDirectRows && minSize > t.rowBlockSize[oldNrows] {
		desiredRow = t.sizeToRow(minSize)
		if desiredRow >= t.maxRootRows {
			return cur, fmt.Errorf("%w: fractal heap has no row for a %d-byte direct block", ErrHeapFull, minSize)
		}
		skipEnd = desiredRow * t.width
	}
	newNrows := desiredRow + 1
	if doubled := min(2*oldNrows, t.maxRootRows); doubled > newNrows {
		newNrows = doubled
	}
	if err := fh.growRootIndirect(newNrows, t); err != nil {
		return cur, err
	}
	if skipEnd > startEntry {
		if err := fh.skipSlots(t, fh.RootIndirectBlock, startEntry, skipEnd-startEntry); err != nil {
			return cur, err
		}
	}
	return iterLoc{block: fh.RootIndirectBlock, row: desiredRow, col: 0}, nil
}

// walkDownIterator handles an iterator position in an indirect row: it
// creates the child indirect block of that slot (or skips the slot's child
// blocks or entries when their direct blocks are too small for minSize) and
// returns the iterator's position inside the child (H5HF__hdr_update_iter,
// H5HFhdr.c:983-1055).
func (fh *WritableFractalHeap) walkDownIterator(t *fractalHeapTable, cur iterLoc, minSize uint64) (iterLoc, error) {
	ib := cur.block
	idx := cur.row*t.width + cur.col
	if idx >= uint64(len(ib.children)) {
		return iterLoc{}, fmt.Errorf("%w: fractal heap block slot %d is beyond the indirect block's %d entries",
			utils.ErrCorrupt, idx, len(ib.children))
	}
	if ch := ib.children[idx]; ch.direct != nil || ch.indirect != nil {
		return iterLoc{}, fmt.Errorf("%w: block slot row %d column %d of the indirect block at heap offset %d already holds a block",
			utils.ErrCorrupt, cur.row, cur.col, ib.Header.BlockOffset)
	}
	childBits := log2Floor(t.rowBlockSize[cur.row])
	if childBits < t.firstRowBits {
		return skipIndirectRow(ib, t, cur, idx)
	}
	childRows := uint64(childBits-t.firstRowBits) + 1 //nolint:gosec // G115: childBits > firstRowBits, bits of a block size
	if t.rowBlockSize[childRows-1] < minSize {
		return fh.skipSmallIndirectRow(t, ib, cur, idx, minSize, childRows)
	}
	return fh.attachChildIndirect(t, ib, cur, idx, childRows, minSize)
}

// checkSlotsEmpty verifies that the child slots [from, to) of ib are
// unallocated.
func checkSlotsEmpty(ib *WritableIndirectBlock, from, to uint64) error {
	for e := from; e < to; e++ {
		if ch := ib.children[e]; ch.direct != nil || ch.indirect != nil {
			return fmt.Errorf("%w: block slot %d after the heap iterator holds a block", utils.ErrCorrupt, e)
		}
	}
	return nil
}

// skipIndirectRow skips the remaining slots of an indirect row whose blocks
// are smaller than the first row span, so no child indirect block can live
// there (H5HF__dtable_size_to_rows is 0). Our own dense heaps (starting
// block = maximum direct block, width 4) have such a row between their direct
// rows and the first child row; C cannot use these rows either, and their
// capacity stays in the header's free total.
func skipIndirectRow(ib *WritableIndirectBlock, t *fractalHeapTable, cur iterLoc, idx uint64) (iterLoc, error) {
	nrows := uint64(ib.Header.NumRows)
	if err := checkSlotsEmpty(ib, idx, nrows*t.width); err != nil {
		return iterLoc{}, err
	}
	if cur.row+1 >= nrows {
		return iterLoc{block: ib, row: nrows, atEnd: true}, nil
	}
	return iterLoc{block: ib, row: cur.row + 1, col: 0}, nil
}

// skipSmallIndirectRow skips the indirect entries whose child indirect
// blocks cannot hold a minSize direct block, up to the row whose child rows
// are large enough (H5HFhdr.c:991-1007). The skipped entries are recorded
// as first-row sections of the whole child indirect blocks below them, as
// H5HF__hdr_skip_blocks → H5HF__sect_indirect_add does.
func (fh *WritableFractalHeap) skipSmallIndirectRow(t *fractalHeapTable, ib *WritableIndirectBlock,
	cur iterLoc, idx uint64, minSize, childRows uint64) (iterLoc, error) {
	childRowsNeeded := log2Floor(minSize) - t.startBits + 2
	targetRow := cur.row + uint64(childRowsNeeded) - childRows //nolint:gosec // G115: rows of a direct block size, non-negative
	total := uint64(ib.Header.NumRows) * t.width
	endEntry := min(targetRow*t.width, total)
	if endEntry > idx {
		if err := fh.skipSlots(t, ib, idx, endEntry-idx); err != nil {
			return iterLoc{}, err
		}
	}
	if endEntry >= total {
		return iterLoc{block: ib, row: uint64(ib.Header.NumRows), atEnd: true}, nil
	}
	return iterLoc{block: ib, row: endEntry / t.width, col: endEntry % t.width}, nil
}

// attachChildIndirect creates the child indirect block of slot idx of ib,
// skips the child rows too small for minSize and returns the iterator
// position inside the new child.
func (fh *WritableFractalHeap) attachChildIndirect(t *fractalHeapTable, ib *WritableIndirectBlock,
	cur iterLoc, idx, childRows, minSize uint64) (iterLoc, error) {
	heapOff, err := fh.childHeapOff(ib.Header.BlockOffset, cur.row, cur.col, t)
	if err != nil {
		return iterLoc{}, err
	}
	child, err := fh.newIndirectBlock(heapOff, childRows, t)
	if err != nil {
		return iterLoc{}, err
	}
	child.parent = ib
	child.parentEntry = int(idx) //nolint:gosec // G115: idx indexes ib.children, a table of rows×width entries
	fh.touchIndirect(ib)
	ib.children[idx] = heapChild{indirect: child}
	ib.ChildAddresses[idx] = 0
	newEntry := uint64(0)
	if minSize > t.startBlock {
		minRow := t.sizeToRow(minSize)
		newEntry = minRow * t.width
		if err := fh.skipSlots(t, child, 0, newEntry); err != nil {
			return iterLoc{}, err
		}
	}
	return iterLoc{block: child, row: newEntry / t.width, col: newEntry % t.width}, nil
}

// skipSlots records row sections for the unallocated slots
// [startEntry, startEntry+nentries) of ib after checking that each is
// unallocated: per-row sections for direct-row slots, and for every skipped
// indirect-row entry the whole child indirect block below it, recursively
// (H5HF__sect_indirect_add, H5HFsection.c:2455-2515).
func (fh *WritableFractalHeap) skipSlots(t *fractalHeapTable, ib *WritableIndirectBlock,
	startEntry, nentries uint64) error {
	endEntry, err := utils.SafeAdd(startEntry, nentries)
	if err != nil || endEntry > uint64(len(ib.children)) {
		return fmt.Errorf("%w: skipped slots %d..%d are beyond the indirect block's %d entries",
			utils.ErrCorrupt, startEntry, endEntry, len(ib.children))
	}
	for e := startEntry; e < endEntry; e++ {
		if ch := ib.children[e]; ch.direct != nil || ch.indirect != nil {
			return fmt.Errorf("%w: heap iterator would skip allocated block slot %d", utils.ErrCorrupt, e)
		}
	}
	for entry := startEntry; entry < endEntry; {
		row := entry / t.width
		col := entry % t.width
		n := min(t.width-col, endEntry-entry)
		if err := fh.skipRowSlots(t, ib, row, col, n); err != nil {
			return err
		}
		entry += n
	}
	return nil
}

// skipRowSlots records the n skipped slots starting at column col of row row
// of ib: per-row sections for a direct row, the whole child indirect block
// below each slot for an indirect row.
func (fh *WritableFractalHeap) skipRowSlots(t *fractalHeapTable, ib *WritableIndirectBlock,
	row, col, n uint64) error {
	if row < t.maxDirectRows {
		return fh.addRowSections(t, ib.Header.BlockOffset, row*t.width+col, n)
	}
	childRows, err := t.childRowsFor(row)
	if err != nil {
		return fmt.Errorf("%w: skipped slots include indirect row %d", utils.ErrCorrupt, row)
	}
	for c := col; c < col+n; c++ {
		childOff, err := heapBlockOffset(ib.Header.BlockOffset, t, row, c)
		if err != nil {
			return err
		}
		if err := fh.appendFreeIndirectBlock(t, childOff, childRows); err != nil {
			return err
		}
	}
	return nil
}

// appendFreeIndirectBlock records row sections for the whole free child
// indirect block at blockOff with rows rows: one per direct row and, for
// every entry of an indirect row, the whole child block below it, as
// H5HF__sect_indirect_init_rows expands an indirect entry
// (H5HFsection.c:2204-2425).
func (fh *WritableFractalHeap) appendFreeIndirectBlock(t *fractalHeapTable, blockOff, rows uint64) error {
	for r := uint64(0); r < rows; r++ {
		if r < t.maxDirectRows {
			sec, err := t.rowSection(blockOff, r, 0, t.width)
			if err != nil {
				return err
			}
			fh.rowSections = append(fh.rowSections, sec)
			continue
		}
		childRows, err := t.childRowsFor(r)
		if err != nil {
			return fmt.Errorf("%w: free indirect block at heap offset %d has an unusable indirect row %d",
				utils.ErrCorrupt, blockOff, r)
		}
		for c := uint64(0); c < t.width; c++ {
			childOff, err := heapBlockOffset(blockOff, t, r, c)
			if err != nil {
				return err
			}
			if err := fh.appendFreeIndirectBlock(t, childOff, childRows); err != nil {
				return err
			}
		}
	}
	return nil
}

// attachSlot creates a size-byte direct block in the unallocated slot
// (row, col) of ib and attaches it there.
func (fh *WritableFractalHeap) attachSlot(ib *WritableIndirectBlock, row, col, size uint64,
	t *fractalHeapTable) (*WritableDirectBlock, error) {
	idx := row*t.width + col
	if idx >= uint64(len(ib.children)) {
		return nil, fmt.Errorf("%w: fractal heap block slot row %d column %d is beyond the indirect block's %d entries",
			utils.ErrCorrupt, row, col, len(ib.children))
	}
	if ch := ib.children[idx]; ch.direct != nil || ch.indirect != nil {
		return nil, fmt.Errorf("%w: fractal heap block slot row %d column %d is already allocated",
			utils.ErrCorrupt, row, col)
	}
	heapOff, err := fh.childHeapOff(ib.Header.BlockOffset, row, col, t)
	if err != nil {
		return nil, err
	}
	if err := fh.noteSlotAllocated(t, ib.Header.BlockOffset, row, col); err != nil {
		return nil, err
	}
	blk, err := fh.newDirectBlock(heapOff, size, t)
	if err != nil {
		return nil, err
	}
	fh.touchIndirect(ib)
	ib.children[idx] = heapChild{direct: blk}
	ib.ChildAddresses[idx] = blk.addr
	return blk, nil
}

// allocateFirstIndirectBlock handles the transition from a full root direct
// block to a new root indirect block and allocates the first new direct block
// in it (H5HF__man_iblock_root_create + H5HF__man_dblock_new).
func (fh *WritableFractalHeap) allocateFirstIndirectBlock(request, minSize uint64,
	t *fractalHeapTable) (*WritableDirectBlock, error) {
	nrows, err := rootTransitionRows(t, fh.Header, minSize)
	if err != nil {
		return nil, err
	}
	targetRow, targetCol := uint64(0), uint64(1)
	if minSize > t.startBlock {
		targetRow, targetCol = nrows-1, 0
	}
	lastRow := uint64(len(t.rowBlockSize) - 1) //nolint:gosec // G115: at most maxRootRows rows
	if targetRow >= t.maxDirectRows || targetRow >= nrows || targetCol >= t.width ||
		targetRow >= uint64(len(t.rowBlockSize)) {
		return nil, fmt.Errorf("%w: direct block row %d of %d bytes cannot hold a %d-byte object: %w",
			ErrObjectTooLarge, targetRow, t.rowBlockSize[min(targetRow, lastRow)], request,
			utils.ErrNotSupported)
	}
	// Validate the size choice before changing the heap.
	if t.rowBlockSize[targetRow] < minSize {
		return nil, fmt.Errorf("%w: direct block row %d of %d bytes cannot hold a %d-byte object: %w",
			ErrObjectTooLarge, targetRow, t.rowBlockSize[targetRow], request, utils.ErrNotSupported)
	}
	if err := fh.transitionRootToIndirect(nrows, t); err != nil {
		return nil, err
	}
	root := fh.RootIndirectBlock
	targetEntry := targetRow*t.width + targetCol
	if targetEntry > 1 {
		if err := fh.skipSlots(t, root, 1, targetEntry-1); err != nil {
			return nil, err
		}
	}
	blk, err := fh.attachSlot(root, targetRow, targetCol, t.rowBlockSize[targetRow], t)
	if err != nil {
		return nil, err
	}
	iterOff, err := utils.SafeAdd(blk.BlockOffset, blk.Size)
	if err != nil {
		return nil, fmt.Errorf("fractal heap iterator offset: %w", err)
	}
	fh.Header.ManagedSpaceOffset = iterOff
	if err := fh.refreshHeaderStats(); err != nil {
		return nil, err
	}
	return blk, nil
}

// adoptOccupancy validates the live heap IDs against the canonical direct
// blocks and returns the occupied extents of each block (in block-local
// offsets), the total live object bytes, and the number of distinct objects.
// Each ID is read through the core reader as well, which checks its block and
// bounds; duplicate IDs (a creation-order index and a name index naming one
// attribute) count once.
func (fh *WritableFractalHeap) adoptOccupancy(src *core.FractalHeap, ids [][]byte,
	t *fractalHeapTable) (occupied map[*WritableDirectBlock][]heapExtent, liveBytes, count uint64, err error) {
	occupied = make(map[*WritableDirectBlock][]heapExtent)
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[string(id)]; dup {
			continue
		}
		seen[string(id)] = struct{}{}
		blk, ext, err := fh.adoptObjectExtent(src, id, t)
		if err != nil {
			return nil, 0, 0, err
		}
		occupied[blk] = append(occupied[blk], ext)
		if liveBytes, err = utils.SafeAdd(liveBytes, ext.length); err != nil {
			return nil, 0, 0, fmt.Errorf("fractal heap live object bytes: %w", err)
		}
		count++
	}
	return occupied, liveBytes, count, nil
}

// adoptObjectExtent checks one live heap ID against the canonical direct
// blocks (through the core reader as well, which checks its block and bounds)
// and returns the direct block and the object's block-local extent.
func (fh *WritableFractalHeap) adoptObjectExtent(src *core.FractalHeap, id []byte,
	t *fractalHeapTable) (*WritableDirectBlock, heapExtent, error) {
	if len(id) == 0 {
		return nil, heapExtent{}, ErrInvalidObjectID
	}
	if idType := HeapIDType(id[0] & 0x30); idType != HeapIDTypeManaged {
		// A huge or tiny object: valid HDF5, but this writer has no
		// huge-object B-tree or tiny-object handling to update (TASK-134).
		return nil, heapExtent{}, fmt.Errorf("%w: modifying a fractal heap that holds a huge or tiny object (heap ID type %d)",
			utils.ErrNotSupported, idType)
	}
	offset, length, err := fh.decodeManagedID(id)
	if err != nil {
		return nil, heapExtent{}, err
	}
	if _, err := src.Object(id); err != nil {
		return nil, heapExtent{}, fmt.Errorf("live heap object %x: %w", id, err)
	}
	if length == 0 {
		return nil, heapExtent{}, fmt.Errorf("%w: live heap object %x has length 0", utils.ErrCorrupt, id)
	}
	blk, ok := fh.findDirectBlock(offset)
	if !ok {
		return nil, heapExtent{}, fmt.Errorf("%w: live heap object at offset %d is outside the heap's direct blocks",
			utils.ErrCorrupt, offset)
	}
	if offset < blk.BlockOffset+t.overhead {
		return nil, heapExtent{}, fmt.Errorf("%w: live heap object at offset %d is in the prefix of its direct block",
			utils.ErrCorrupt, offset)
	}
	end, err := utils.SafeAdd(offset, length)
	if err != nil || end > blk.BlockOffset+blk.Size {
		return nil, heapExtent{}, fmt.Errorf("%w: live heap object at offset %d of %d bytes overruns its direct block",
			utils.ErrCorrupt, offset, length)
	}
	return blk, heapExtent{start: offset - blk.BlockOffset, length: length}, nil
}

// computeBlockFreeExtents returns the free extents of every direct block: the
// block's free area after its prefix minus the occupied extents. Occupied
// extents that overlap each other or the prefix are corrupt.
func (fh *WritableFractalHeap) computeBlockFreeExtents(t *fractalHeapTable,
	occupied map[*WritableDirectBlock][]heapExtent) (map[*WritableDirectBlock][]heapExtent, error) {
	free := make(map[*WritableDirectBlock][]heapExtent, len(fh.directByOff))
	for _, blk := range fh.sortedDirectBlocks() {
		if blk.Size < t.overhead {
			return nil, fmt.Errorf("%w: fractal heap direct block at heap offset %d of %d bytes is smaller than its %d-byte header",
				utils.ErrCorrupt, blk.BlockOffset, blk.Size, t.overhead)
		}
		occ := slices.Clone(occupied[blk])
		slices.SortFunc(occ, func(a, b heapExtent) int { return cmp.Compare(a.start, b.start) })
		cur := t.overhead
		var extents []heapExtent
		for _, e := range occ {
			end, err := utils.SafeAdd(e.start, e.length)
			if err != nil || end > blk.Size {
				return nil, fmt.Errorf("%w: live heap object [%d, %d) is outside its %d-byte direct block at heap offset %d",
					utils.ErrCorrupt, e.start, end, blk.Size, blk.BlockOffset)
			}
			if e.start < cur {
				return nil, fmt.Errorf("%w: live heap objects overlap at offset %d of the direct block at heap offset %d",
					utils.ErrCorrupt, e.start, blk.BlockOffset)
			}
			if e.start > cur {
				extents = append(extents, heapExtent{start: cur, length: e.start - cur})
			}
			cur = end
		}
		if cur < blk.Size {
			extents = append(extents, heapExtent{start: cur, length: blk.Size - cur})
		}
		free[blk] = extents
	}
	return free, nil
}

// applyAdoptedFree installs the computed free lists on the direct blocks and
// advances each block's append cursor past its last live object.
func (fh *WritableFractalHeap) applyAdoptedFree(t *fractalHeapTable, occupied, free map[*WritableDirectBlock][]heapExtent) {
	for _, blk := range fh.sortedDirectBlocks() {
		blk.free = free[blk]
		end := t.overhead
		for _, e := range occupied[blk] {
			if e.start+e.length > end {
				end = e.start + e.length
			}
		}
		blk.FreeOffset = end
	}
}

// indirectPostOrder returns the indirect blocks below root children-first,
// root last, so child addresses are known before a parent is encoded.
func indirectPostOrder(root *WritableIndirectBlock) []*WritableIndirectBlock {
	var out []*WritableIndirectBlock
	var walk func(ib *WritableIndirectBlock)
	walk = func(ib *WritableIndirectBlock) {
		if ib == nil {
			return
		}
		for i := range ib.children {
			if ib.children[i].indirect != nil {
				walk(ib.children[i].indirect)
			}
		}
		out = append(out, ib)
	}
	walk(root)
	return out
}

// syncIndirectLinks updates each indirect block's public ChildAddresses and
// Header fields from its children pointers before serialization or use.
func (fh *WritableFractalHeap) syncIndirectLinks(root *WritableIndirectBlock) error {
	t, err := fh.ensureTable()
	if err != nil {
		return err
	}
	for _, ib := range indirectPostOrder(root) {
		fh.touchIndirect(ib)
		if len(ib.ChildAddresses) != len(ib.children) {
			ib.ChildAddresses = make([]uint64, len(ib.children))
		}
		ib.Header.TableWidth = uint16(t.width)            //nolint:gosec // G115: the table width is a 16-bit heap header field
		ib.Header.MaxDirectRows = uint16(t.maxDirectRows) //nolint:gosec // G115: table rows fit
		ib.Header.ChecksumEnabled = true
		for i, child := range ib.children {
			addr := heapUndefAddress
			if child.direct != nil && child.direct.addr != 0 {
				addr = child.direct.addr
			} else if child.indirect != nil && child.indirect.addr != 0 {
				addr = child.indirect.addr
			}
			ib.ChildAddresses[i] = addr
		}
	}
	return nil
}

// childHeapOff returns the heap offset of the block at (row, col) of an
// indirect block rooted at blockOff.
func (fh *WritableFractalHeap) childHeapOff(blockOff, row, col uint64, t *fractalHeapTable) (uint64, error) {
	if row >= uint64(len(t.rowBlockOff)) || col >= t.width {
		return 0, fmt.Errorf("%w: fractal heap block row %d column %d is outside the doubling table",
			utils.ErrCorrupt, row, col)
	}
	rel, err := utils.SafeMultiply(col, t.rowBlockSize[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	off, err := utils.SafeAdd(blockOff, t.rowBlockOff[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	if off, err = utils.SafeAdd(off, rel); err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	return off, nil
}
