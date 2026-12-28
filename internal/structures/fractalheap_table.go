package structures

import (
	"fmt"

	"github.com/scigolib/hdf5/internal/utils"
)

// heapExtent is a free byte range within one direct block, or a section of
// the heap's free-space manager. Start offsets are in block-local coordinates
// for a direct block's free list and in heap coordinates for free-space
// sections and occupied objects.
type heapExtent struct {
	start  uint64
	length uint64
}

// fractalHeapTable is the doubling table of a fractal heap (H5HF_dtable_t),
// derived from the heap header and the file's address size as
// H5HF__dtable_init and H5HF__hdr_finish_init_phase2 compute it.
type fractalHeapTable struct {
	width          uint64
	startBlock     uint64
	maxDirect      uint64
	startBits      int
	maxDirectBits  int
	firstRowBits   int
	maxRootRows    uint64
	maxDirectRows  uint64
	numIDFirstRow  uint64
	rowBlockSize   []uint64
	rowBlockOff    []uint64
	rowTotFree     []uint64
	offSize        uint8
	lenSize        uint8
	checksumBlocks bool
	overhead       uint64
}

// buildFractalHeapTable derives the doubling table from the heap header.
func buildFractalHeapTable(h *WritableHeapHeader, sizeofAddr uint8) (*fractalHeapTable, error) {
	if h == nil {
		return nil, fmt.Errorf("fractal heap header is nil")
	}
	switch {
	case h.TableWidth == 0 || h.TableWidth&(h.TableWidth-1) != 0:
		return nil, fmt.Errorf("fractal heap width %d is not a power of two", h.TableWidth)
	case h.StartingBlockSize == 0 || h.StartingBlockSize&(h.StartingBlockSize-1) != 0:
		return nil, fmt.Errorf("fractal heap block size %d is not a power of two", h.StartingBlockSize)
	case h.MaxDirectBlockSize < h.StartingBlockSize || h.MaxDirectBlockSize&(h.MaxDirectBlockSize-1) != 0:
		return nil, fmt.Errorf("fractal heap max direct block size %d invalid for block size %d",
			h.MaxDirectBlockSize, h.StartingBlockSize)
	case h.MaxDirectBlockSize < uint64(h.MaxManagedObjectSize):
		return nil, fmt.Errorf("fractal heap max direct block size %d below max managed size %d",
			h.MaxDirectBlockSize, h.MaxManagedObjectSize)
	}

	width := uint64(h.TableWidth)
	start := h.StartingBlockSize
	maxDirect := h.MaxDirectBlockSize
	startBits := log2Floor(start)
	maxDirectBits := log2Floor(maxDirect)
	firstRowBits := startBits + log2Floor(width)
	maxIndex := int(h.MaxHeapSize)
	if maxIndex < firstRowBits {
		return nil, fmt.Errorf("fractal heap address space of %d bits cannot hold a first row of %d-byte blocks",
			h.MaxHeapSize, start)
	}
	maxRootRows := uint64(maxIndex-firstRowBits) + 1     //nolint:gosec // G115: maxIndex >= firstRowBits checked above
	maxDirectRows := uint64(maxDirectBits-startBits) + 2 //nolint:gosec // G115: maxDirect >= start bits

	offSize := h.HeapOffsetSize
	if offSize == 0 {
		offSize = uint8((maxIndex + 7) / 8) //nolint:gosec // G115: maxIndex is at most 64
	}
	lenSize := h.HeapLengthSize
	if lenSize == 0 {
		lenSize = heapLengthSize(maxDirect, h.MaxManagedObjectSize)
	}
	overhead := uint64(4+1) + uint64(sizeofAddr) + uint64(offSize)
	checksum := h.Flags&heapFlagChecksumDirectBlocks != 0
	if checksum {
		overhead += heapChecksumSize
	}

	t := &fractalHeapTable{
		width: width, startBlock: start, maxDirect: maxDirect,
		startBits: startBits, maxDirectBits: maxDirectBits, firstRowBits: firstRowBits,
		maxRootRows: maxRootRows, maxDirectRows: maxDirectRows,
		numIDFirstRow: start * width, offSize: offSize, lenSize: lenSize,
		checksumBlocks: checksum, overhead: overhead,
		rowBlockSize: make([]uint64, maxRootRows),
		rowBlockOff:  make([]uint64, maxRootRows),
		rowTotFree:   make([]uint64, maxRootRows),
	}
	if err := t.initRows(); err != nil {
		return nil, err
	}

	return t, nil
}

// initRows fills the row size, row offset and direct-free totals as
// H5HF__dtable_init and H5HF__hdr_finish_init_phase2 do.
func (t *fractalHeapTable) initRows() error {
	if err := t.initRowGeometry(); err != nil {
		return err
	}
	for u := uint64(0); u < t.maxRootRows; u++ {
		free, err := t.rowFree(u)
		if err != nil {
			return err
		}
		t.rowTotFree[u] = free
	}
	return nil
}

// initRowGeometry fills the doubling table's row block sizes and heap
// offsets: H5HF__dtable_init.
func (t *fractalHeapTable) initRowGeometry() error {
	t.rowBlockSize[0] = t.startBlock
	t.rowBlockOff[0] = 0
	tmp, acc := t.startBlock, t.startBlock*t.width
	for u := uint64(1); u < t.maxRootRows; u++ {
		t.rowBlockSize[u] = tmp
		t.rowBlockOff[u] = acc
		var err error
		if tmp, err = utils.SafeMultiply(tmp, 2); err != nil {
			return fmt.Errorf("fractal heap row block size: %w", err)
		}
		if acc, err = utils.SafeMultiply(acc, 2); err != nil {
			return fmt.Errorf("fractal heap row offset: %w", err)
		}
	}
	return nil
}

// rowFree returns the free space of one doubling-table row: the capacity of
// one direct block for a direct row, and for an indirect row the free space
// of the direct rows that fill its block size (H5HF__hdr_compute_free_space).
func (t *fractalHeapTable) rowFree(u uint64) (uint64, error) {
	if u < t.maxDirectRows {
		if t.rowBlockSize[u] <= t.overhead {
			return 0, fmt.Errorf("fractal heap direct block of %d bytes cannot hold its %d-byte header",
				t.rowBlockSize[u], t.overhead)
		}
		return t.rowBlockSize[u] - t.overhead, nil
	}
	var accHeap, accFree uint64
	for curr := uint64(0); accHeap < t.rowBlockSize[u]; curr++ {
		if curr >= u {
			return 0, fmt.Errorf("fractal heap row %d free space does not add up to its block size %d",
				u, t.rowBlockSize[u])
		}
		span, err := utils.SafeMultiply(t.rowBlockSize[curr], t.width)
		if err != nil {
			return 0, fmt.Errorf("fractal heap row span: %w", err)
		}
		if accHeap, err = utils.SafeAdd(accHeap, span); err != nil {
			return 0, fmt.Errorf("fractal heap row span: %w", err)
		}
		free, err := utils.SafeMultiply(t.rowTotFree[curr], t.width)
		if err != nil {
			return 0, fmt.Errorf("fractal heap row free space: %w", err)
		}
		if accFree, err = utils.SafeAdd(accFree, free); err != nil {
			return 0, fmt.Errorf("fractal heap row free space: %w", err)
		}
	}
	return accFree, nil
}

// rootSpan returns the heap address-space span covered by nrows rows of the
// root indirect block (H5HF__hdr_adjust_heap's new_size arguments).
func (t *fractalHeapTable) rootSpan(nrows uint64) (uint64, error) {
	if nrows == 0 {
		return t.startBlock, nil
	}
	if nrows > t.maxRootRows {
		return 0, fmt.Errorf("fractal heap root has %d rows, the heap allows %d", nrows, t.maxRootRows)
	}
	if nrows < t.maxRootRows {
		return t.rowBlockOff[nrows], nil
	}
	size, err := utils.SafeMultiply(t.rowBlockSize[nrows-1], t.width)
	if err != nil {
		return 0, fmt.Errorf("fractal heap root span: %w", err)
	}
	return utils.SafeAdd(t.rowBlockOff[nrows-1], size)
}

// childRowsFor returns the number of rows of a child indirect block that
// occupies an entry of indirect row row (H5HF__dtable_size_to_rows): the
// rows whose combined span equals the entry's block size. A direct row, or
// an indirect row whose blocks are smaller than the first row span, cannot
// hold a child indirect block.
func (t *fractalHeapTable) childRowsFor(row uint64) (uint64, error) {
	if row < t.maxDirectRows || row >= uint64(len(t.rowBlockSize)) {
		return 0, fmt.Errorf("%w: row %d is not an indirect row of the doubling table", utils.ErrCorrupt, row)
	}
	bits := log2Floor(t.rowBlockSize[row])
	if bits < t.firstRowBits {
		return 0, fmt.Errorf("%w: row %d blocks of %d bytes cannot hold a child indirect block",
			utils.ErrCorrupt, row, t.rowBlockSize[row])
	}
	rows := uint64(bits-t.firstRowBits) + 1 //nolint:gosec // G115: bits >= firstRowBits checked above
	if rows > t.maxRootRows {
		return 0, fmt.Errorf("%w: child indirect block of %d rows is larger than the heap's %d rows",
			utils.ErrCorrupt, rows, t.maxRootRows)
	}
	return rows, nil
}

// sizeToRow is H5HF__dtable_size_to_row: the row holding a block of blockSize
// bytes.
func (t *fractalHeapTable) sizeToRow(blockSize uint64) uint64 {
	if blockSize == t.startBlock {
		return 0
	}
	// blockSize is always a power of two at least startBlock here.
	row := log2Floor(blockSize) - t.startBits + 1
	if row < 0 {
		return 0
	}
	return uint64(row)
}

// minDirectBlockSize computes the direct block size H5HF__man_dblock_new
// asks for an object of request bytes, including the direct block header.
func (t *fractalHeapTable) minDirectBlockSize(request uint64) (uint64, error) {
	minSize := t.startBlock
	if request >= t.startBlock {
		if request == ^uint64(0) {
			return 0, ErrObjectTooLarge
		}
		minSize = uint64(1) << (1 + log2Floor(request))
	}
	need, err := utils.SafeAdd(t.overhead, request)
	if err != nil {
		return 0, ErrObjectTooLarge
	}
	if minSize < need {
		if minSize, err = utils.SafeMultiply(minSize, 2); err != nil {
			return 0, ErrObjectTooLarge
		}
	}
	if minSize > t.maxDirect {
		// A larger object would be a huge object in the C library (TASK-134).
		return 0, fmt.Errorf("%w: object of %d bytes needs a %d-byte direct block, the maximum is %d: %w",
			ErrObjectTooLarge, request, minSize, t.maxDirect, utils.ErrNotSupported)
	}
	return minSize, nil
}

// totalFree is the C header's total managed free space before live objects
// are subtracted: sum over every entry of the current root rows of the
// direct block free space that entry could hold (H5HF__hdr_adjust_heap calls
// in H5HFiblock.c:439-449, :564-570, :628-631).
func (t *fractalHeapTable) totalFree(currRootRows uint64) (uint64, error) {
	if currRootRows == 0 {
		return t.rowTotFree[0], nil
	}
	var sum uint64
	for u := uint64(0); u < currRootRows; u++ {
		row, err := utils.SafeMultiply(t.rowTotFree[u], t.width)
		if err != nil {
			return 0, err
		}
		if sum, err = utils.SafeAdd(sum, row); err != nil {
			return 0, err
		}
	}
	return sum, nil
}
