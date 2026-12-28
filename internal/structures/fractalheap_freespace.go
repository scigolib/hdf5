package structures

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"io"
	"slices"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// Free-space manager constants (H5FSprivate.h, H5FSpkg.h, H5HFpkg.h:165-168).
const (
	fsHeapHeaderSignature  = "FSHD"
	fsHeapSectionSignature = "FSSE"
	fsHeapVersion          = 0
	fsHeapClientFractal    = 0 // H5FS_CLIENT_FHEAP_ID, H5FSprivate.h:145
	fsHeapSectionSingle    = 0 // H5HF_FSPACE_SECT_SINGLE, H5HFpkg.h:165
	fsHeapSectionFirstRow  = 1 // H5HF_FSPACE_SECT_FIRST_ROW
	fsHeapClasses          = 4 // single, first row, normal row, indirect
	fsHeapShrinkPercent    = 80
	fsHeapExpandPercent    = 120
)

// heapFreeSpace is the loaded free-space manager of a fractal heap
// (H5FS_t): its header fields and serialized sections. The writer validates
// the sections when the heap is loaded and rewrites them from the live
// objects' actual free extents when the heap is written.
type heapFreeSpace struct {
	headerAddr   uint64
	totalSpace   uint64
	totalCount   uint64
	serialCount  uint64
	ghostCount   uint64
	maxSectAddr  uint16
	maxSectSize  uint64
	sectAddr     uint64
	sectSize     uint64
	allocSectSz  uint64
	sections     []heapFreeSection
	hasRowSect   bool
	rowSectCount int
}

// heapFreeSection is one section of the free-space manager. Single sections
// (type 0) name a free byte range by its heap offset; first-row sections
// (type 1) also carry the underlying indirect-section range.
type heapFreeSection struct {
	offset    uint64
	size      uint64
	typ       uint8
	iblockOff uint64
	row       uint16
	col       uint16
	nentries  uint16
}

// heapObsoleteBlock is a loaded block that a rewrite supersedes; after a
// successful write it can be returned to the file allocator when supported.
type heapObsoleteBlock struct {
	addr uint64
	size uint64
}

// limitEncSize is H5VM_limit_enc_size: the bytes HDF5 uses to encode a value
// up to limit.
func limitEncSize(limit uint64) int {
	return log2Floor(limit)/8 + 1
}

// fsHeaderSize is H5FS_HEADER_SIZE: signature, version, client, the four
// length counters, four 2-byte parameters, max section size, section info
// address and sizes, and the checksum.
func fsHeaderSize(l, o int) uint64 {
	return uint64(5 + 1 + 4*l + 4*2 + l + o + 2*l + 4) //nolint:gosec // G115: l and o are 4 or 8 (superblock sizes)
}

// parseHeapFreeSpace reads and validates the free-space manager header at
// addr and, when it has serialized sections, its section info
// (H5FS__cache_hdr_deserialize and H5FS__cache_sinfo_deserialize).
func parseHeapFreeSpace(r io.ReaderAt, sb *core.Superblock, h *WritableHeapHeader,
	t *fractalHeapTable, addr uint64) (*heapFreeSpace, error) {
	l, o := int(sb.LengthSize), int(sb.OffsetSize)
	hdrSize := fsHeaderSize(l, o)
	buf, err := core.ReadBlock(r, sb, addr, hdrSize, hdrSize, "fractal heap free-space manager header")
	if err != nil {
		return nil, err
	}
	if err := checkFreeSpaceHeaderImage(buf, addr); err != nil {
		return nil, err
	}

	fs := &heapFreeSpace{headerAddr: addr}
	nclasses := decodeHeapFreeSpaceHeader(fs, buf, l, o)
	if err := fs.checkHeader(h, t, nclasses); err != nil {
		return nil, fmt.Errorf("free-space manager at 0x%X: %w", addr, err)
	}
	hasSections, err := fs.checkCounts(sb)
	if err != nil {
		return nil, err
	}
	if !hasSections {
		return fs, nil
	}
	if err := fs.parseSections(r, sb, t); err != nil {
		return nil, err
	}
	if err := fs.expandSections(t); err != nil {
		return nil, err
	}
	return fs, nil
}

// checkFreeSpaceHeaderImage verifies the signature, version, checksum and
// client of a free-space manager header image at addr.
func checkFreeSpaceHeaderImage(buf []byte, addr uint64) error {
	if string(buf[:4]) != fsHeapHeaderSignature {
		return fmt.Errorf("%w: wrong free-space manager header signature %q at 0x%X",
			utils.ErrCorrupt, buf[:4], addr)
	}
	if buf[4] != fsHeapVersion {
		return fmt.Errorf("%w: wrong free-space manager header version %d at 0x%X",
			utils.ErrCorrupt, buf[4], addr)
	}
	if err := verifyHeapChecksum(buf, "free-space manager header", addr); err != nil {
		return err
	}
	if buf[5] != fsHeapClientFractal {
		return fmt.Errorf("%w: free-space manager at 0x%X serves client %d, not a fractal heap",
			utils.ErrCorrupt, addr, buf[5])
	}
	return nil
}

// decodeHeapFreeSpaceHeader reads the fields of a free-space manager header
// image (H5FS__cache_hdr_deserialize) and returns its section class count.
func decodeHeapFreeSpaceHeader(fs *heapFreeSpace, buf []byte, l, o int) uint16 {
	p := 6
	fs.totalSpace = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	fs.totalCount = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	fs.serialCount = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	fs.ghostCount = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	nclasses := binary.LittleEndian.Uint16(buf[p : p+2])
	p += 2
	p += 2 // shrink percent
	p += 2 // expand percent
	fs.maxSectAddr = binary.LittleEndian.Uint16(buf[p : p+2])
	p += 2
	fs.maxSectSize = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	fs.sectAddr = readUint(buf[p:p+o], o, binary.LittleEndian)
	p += o
	fs.sectSize = readUint(buf[p:p+l], l, binary.LittleEndian)
	p += l
	fs.allocSectSz = readUint(buf[p:p+l], l, binary.LittleEndian)
	return nclasses
}

// checkCounts validates the header's section counts and the section info
// location; it reports false for a valid manager without serialized sections.
func (fs *heapFreeSpace) checkCounts(sb *core.Superblock) (hasSections bool, err error) {
	if fs.totalCount != fs.serialCount+fs.ghostCount {
		return false, fmt.Errorf("%w: free-space manager header counts %d sections, %d serializable and %d ghost",
			utils.ErrCorrupt, fs.totalCount, fs.serialCount, fs.ghostCount)
	}
	if fs.serialCount == 0 {
		if fs.totalSpace != 0 || fs.ghostCount != 0 {
			return false, fmt.Errorf("%w: free-space manager has no sections but tracks %d bytes and %d ghost sections",
				utils.ErrCorrupt, fs.totalSpace, fs.ghostCount)
		}
		return false, nil
	}
	if !addrDefined(fs.sectAddr, sb.OffsetSize) || fs.sectSize == 0 || fs.allocSectSz < fs.sectSize {
		return false, fmt.Errorf("%w: free-space manager has %d sections at 0x%X in %d of %d allocated bytes",
			utils.ErrCorrupt, fs.serialCount, fs.sectAddr, fs.sectSize, fs.allocSectSz)
	}
	return true, nil
}

// checkHeader checks the free-space header fields against the heap header
// and the counts its section reader relies on.
func (fs *heapFreeSpace) checkHeader(h *WritableHeapHeader, t *fractalHeapTable, nclasses uint16) error {
	if nclasses != fsHeapClasses {
		return fmt.Errorf("%w: free-space manager has %d section classes, want %d",
			utils.ErrCorrupt, nclasses, fsHeapClasses)
	}
	if fs.maxSectAddr != h.MaxHeapSize {
		return fmt.Errorf("%w: free-space manager address space %d bits, heap has %d",
			utils.ErrCorrupt, fs.maxSectAddr, h.MaxHeapSize)
	}
	if fs.maxSectSize != h.MaxDirectBlockSize {
		return fmt.Errorf("%w: free-space manager max section size %d, heap direct block max %d",
			utils.ErrCorrupt, fs.maxSectSize, h.MaxDirectBlockSize)
	}
	if int(fs.maxSectAddr)+7 > 8*8 || int(t.offSize) == 0 {
		return fmt.Errorf("%w: free-space manager address space %d bits cannot be encoded",
			utils.ErrCorrupt, fs.maxSectAddr)
	}
	return nil
}

// parseSections reads and validates the serialized section info allocation.
func (fs *heapFreeSpace) parseSections(r io.ReaderAt, sb *core.Superblock, t *fractalHeapTable) error {
	o := int(sb.OffsetSize)
	buf, err := core.ReadBlock(r, sb, fs.sectAddr, fs.sectSize, utils.MaxChunkSize,
		"fractal heap free-space sections")
	if err != nil {
		return err
	}
	if string(buf[:4]) != fsHeapSectionSignature {
		return fmt.Errorf("%w: wrong free-space sections signature %q at 0x%X",
			utils.ErrCorrupt, buf[:4], fs.sectAddr)
	}
	if buf[4] != fsHeapVersion {
		return fmt.Errorf("%w: wrong free-space sections version %d at 0x%X",
			utils.ErrCorrupt, buf[4], fs.sectAddr)
	}
	if err := verifyHeapChecksum(buf, "free-space sections", fs.sectAddr); err != nil {
		return err
	}
	if hdrAddr := readUint(buf[5:5+o], o, binary.LittleEndian); hdrAddr != fs.headerAddr {
		return fmt.Errorf("%w: free-space sections at 0x%X belong to the manager at 0x%X, not 0x%X",
			utils.ErrCorrupt, fs.sectAddr, hdrAddr, fs.headerAddr)
	}

	cntWidth := limitEncSize(fs.serialCount)
	lenWidth := limitEncSize(fs.maxSectSize)
	offWidth := (int(fs.maxSectAddr) + 7) / 8
	p, end := 5+o, len(buf)-heapChecksumSize
	fs.sections = make([]heapFreeSection, 0, min(fs.serialCount, 1<<20))
	var count uint64
	for count < fs.serialCount {
		if end-p < cntWidth+lenWidth {
			return fmt.Errorf("%w: free-space sections at 0x%X are truncated before section %d",
				utils.ErrCorrupt, fs.sectAddr, count)
		}
		n := readUint(buf[p:p+cntWidth], cntWidth, binary.LittleEndian)
		p += cntWidth
		if n == 0 || n > fs.serialCount-count {
			return fmt.Errorf("%w: free-space sections at 0x%X have a group of %d of %d sections",
				utils.ErrCorrupt, fs.sectAddr, n, fs.serialCount-count)
		}
		size := readUint(buf[p:p+lenWidth], lenWidth, binary.LittleEndian)
		p += lenWidth
		if size == 0 {
			return fmt.Errorf("%w: free-space sections at 0x%X have a zero-size section", utils.ErrCorrupt, fs.sectAddr)
		}
		var err error
		fs.sections, p, err = fs.readSectionGroup(buf, p, end, n, size, offWidth, t)
		if err != nil {
			return err
		}
		count += n
	}
	for ; p < end; p++ {
		if buf[p] != 0 {
			return fmt.Errorf("%w: free-space sections at 0x%X have non-zero padding after the %d sections",
				utils.ErrCorrupt, fs.sectAddr, fs.serialCount)
		}
	}
	return nil
}

// readSectionGroup decodes n sections of one size from buf starting at p.
func (fs *heapFreeSpace) readSectionGroup(buf []byte, p, end int, n, size uint64,
	offWidth int, t *fractalHeapTable) ([]heapFreeSection, int, error) {
	sections := fs.sections
	for j := uint64(0); j < n; j++ {
		if end-p < offWidth+1 {
			return nil, 0, fmt.Errorf("%w: free-space sections at 0x%X are truncated",
				utils.ErrCorrupt, fs.sectAddr)
		}
		sec := heapFreeSection{
			offset: readUint(buf[p:p+offWidth], offWidth, binary.LittleEndian),
			size:   size,
		}
		p += offWidth
		sec.typ = buf[p]
		p++
		if sec.typ == fsHeapSectionFirstRow {
			extra := int(t.offSize) + 2 + 2 + 2
			if end-p < extra {
				return nil, 0, fmt.Errorf("%w: free-space row section at 0x%X is truncated",
					utils.ErrCorrupt, fs.sectAddr)
			}
			sec.iblockOff = readUint(buf[p:p+int(t.offSize)], int(t.offSize), binary.LittleEndian)
			p += int(t.offSize)
			sec.row = binary.LittleEndian.Uint16(buf[p : p+2])
			p += 2
			sec.col = binary.LittleEndian.Uint16(buf[p : p+2])
			p += 2
			sec.nentries = binary.LittleEndian.Uint16(buf[p : p+2])
			p += 2
			if sec.nentries == 0 || uint64(sec.col) >= t.width {
				return nil, 0, fmt.Errorf("%w: free-space row section at 0x%X has %d entries at column %d",
					utils.ErrCorrupt, fs.sectAddr, sec.nentries, sec.col)
			}
		} else if sec.typ != fsHeapSectionSingle {
			return nil, 0, fmt.Errorf("%w: free-space section at 0x%X has unsupported type %d",
				utils.ErrCorrupt, fs.sectAddr, sec.typ)
		}
		sections = append(sections, sec)
	}
	fs.sections = sections
	return sections, p, nil
}

// maxExpandedRowSections caps how many direct-row sections the serialized
// first-row descriptors of one free-space manager may expand to. A descriptor
// can legitimately cover a large free indirect range whose nested expansion
// grows combinatorially; the bound refuses such a manager with ErrLimit
// before the expansion allocates beyond it.
const maxExpandedRowSections = 1 << 16

// expandSections validates the serialized sections against the free-space
// manager header and expands every first-row descriptor to one section per
// direct row it covers, the rows C reconstructs on load
// (H5HF__sect_indirect_init_rows, H5HFsection.c:2204-2425). A serialized
// first-row section carries the capacity of the first direct row it covers
// (H5HFsection.c:2301-2315) and an indirect-section descriptor (block
// offset, row, column, entry count) that may span several rows, including
// indirect rows: every indirect entry of the range covers the whole child
// indirect block below it, whose direct rows and nested child blocks expand
// recursively. The rows after the first become ghost row sections in C and
// count toward tot_space and the ghost section count.
func (fs *heapFreeSpace) expandSections(t *fractalHeapTable) error {
	rows := make([]heapFreeSection, 0, len(fs.sections))
	var total, ghosts uint64
	for _, sec := range fs.sections {
		if sec.typ == fsHeapSectionSingle {
			var err error
			if total, err = utils.SafeAdd(total, sec.size); err != nil {
				return fmt.Errorf("%w: free-space sections total: %w", utils.ErrCorrupt, err)
			}
			rows = append(rows, sec)
			continue
		}
		budget := uint64(0)
		if uint64(len(rows)) < maxExpandedRowSections {
			budget = maxExpandedRowSections - uint64(len(rows))
		}
		expanded, ghost, size, err := expandRowDescriptor(t, sec, budget)
		if err != nil {
			return err
		}
		if total, err = utils.SafeAdd(total, size); err != nil {
			return fmt.Errorf("%w: free-space sections total: %w", utils.ErrCorrupt, err)
		}
		ghosts += ghost
		rows = append(rows, expanded...)
	}
	if ghosts != fs.ghostCount {
		return fmt.Errorf("%w: free-space manager counts %d ghost sections, its row sections imply %d",
			utils.ErrCorrupt, fs.ghostCount, ghosts)
	}
	if total != fs.totalSpace {
		return fmt.Errorf("%w: free-space manager tracks %d bytes, its sections total %d",
			utils.ErrCorrupt, fs.totalSpace, total)
	}
	fs.setSections(rows)
	return nil
}

// expandRowDescriptor validates one serialized first-row descriptor and
// expands it to its direct-row sections within budget sections. The first
// section it produces is the serialized one; the others are ghosts.
func expandRowDescriptor(t *fractalHeapTable, sec heapFreeSection,
	budget uint64) (expanded []heapFreeSection, ghosts, total uint64, err error) {
	row, startEntry, endEntry, lastRow, err := checkRowDescriptor(t, sec)
	if err != nil {
		return nil, 0, 0, err
	}
	exp := &fsRowExpansion{t: t, budget: budget}
	if err := exp.expandRange(sec, row, startEntry, endEntry, lastRow); err != nil {
		return nil, 0, 0, err
	}
	if len(exp.rows) == 0 {
		return nil, 0, 0, fmt.Errorf("%w: free-space row section at heap offset %d expands to no direct row",
			utils.ErrCorrupt, sec.offset)
	}
	rows := uint64(len(exp.rows))
	return exp.rows, rows - 1, exp.total, nil
}

// checkRowDescriptor validates the geometry of one serialized first-row
// descriptor: its row and column, the row range its entries span, the size of
// its first direct row section and its heap offset. It returns the start and
// end (exclusive) entry indices of the range in the descriptor's block.
func checkRowDescriptor(t *fractalHeapTable, sec heapFreeSection) (
	row, startEntry, endEntry, lastRow uint64, err error) {
	row = uint64(sec.row)
	col := uint64(sec.col)
	if row >= uint64(len(t.rowBlockSize)) || col >= t.width {
		return 0, 0, 0, 0, fmt.Errorf("%w: free-space row section at heap offset %d names row %d column %d beyond the heap's %d rows of %d entries",
			utils.ErrCorrupt, sec.offset, row, col, len(t.rowBlockSize), t.width)
	}
	startEntry = row*t.width + col
	endEntry = startEntry + uint64(sec.nentries)
	lastRow = (endEntry - 1) / t.width
	if lastRow >= uint64(len(t.rowBlockSize)) {
		return 0, 0, 0, 0, fmt.Errorf("%w: free-space row section at heap offset %d of %d entries spans rows %d..%d beyond the heap's %d rows",
			utils.ErrCorrupt, sec.offset, sec.nentries, row, lastRow, len(t.rowBlockSize))
	}
	firstSize := t.rowBlockSize[0] - t.overhead
	if row < t.maxDirectRows {
		firstSize = t.rowBlockSize[row] - t.overhead
	}
	if sec.size != firstSize {
		return 0, 0, 0, 0, fmt.Errorf("%w: free-space row section at heap offset %d of %d bytes, its first direct row holds %d bytes",
			utils.ErrCorrupt, sec.offset, sec.size, firstSize)
	}
	wantOff, err := heapBlockOffset(sec.iblockOff, t, row, col)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if sec.offset != wantOff {
		return 0, 0, 0, 0, fmt.Errorf("%w: free-space row section at heap offset %d, the doubling table places its first entry at %d",
			utils.ErrCorrupt, sec.offset, wantOff)
	}
	return row, startEntry, endEntry, lastRow, nil
}

// fsRowExpansion accumulates the direct-row sections one descriptor expands
// to within its section budget.
type fsRowExpansion struct {
	t      *fractalHeapTable
	rows   []heapFreeSection
	total  uint64
	budget uint64
}

// expandRange expands the entries [startEntry, endEntry) of the descriptor's
// block, row by row from row to lastRow.
func (e *fsRowExpansion) expandRange(sec heapFreeSection, row, startEntry, endEntry, lastRow uint64) error {
	for r := row; r <= lastRow; r++ {
		rowBase := r * e.t.width
		from := max(startEntry, rowBase)
		to := min(endEntry, rowBase+e.t.width)
		if err := e.expandRow(sec, r, from-rowBase, to-from); err != nil {
			return err
		}
	}
	return nil
}

// expandRow expands the n entries starting at column col of row r: one direct
// row section, or for an indirect row the whole child indirect block of each
// covered entry.
func (e *fsRowExpansion) expandRow(sec heapFreeSection, r, col, n uint64) error {
	if r < e.t.maxDirectRows {
		out, err := e.t.rowSection(sec.iblockOff, r, col, n)
		if err != nil {
			return err
		}
		return e.add(out)
	}
	childRows, err := e.t.childRowsFor(r)
	if err != nil {
		return fmt.Errorf("%w: free-space row section at heap offset %d covers entries of indirect row %d",
			utils.ErrCorrupt, sec.offset, r)
	}
	for c := col; c < col+n; c++ {
		childOff, err := heapBlockOffset(sec.iblockOff, e.t, r, c)
		if err != nil {
			return err
		}
		if err := e.fullBlock(childOff, childRows); err != nil {
			return err
		}
	}
	return nil
}

// add appends one expanded section, refusing to grow past the budget.
func (e *fsRowExpansion) add(sec heapFreeSection) error {
	if uint64(len(e.rows)) >= e.budget {
		return fmt.Errorf("%w: free-space first-row descriptors expand to more than %d row sections",
			utils.ErrLimit, maxExpandedRowSections)
	}
	total, err := utils.SafeAdd(e.total, sec.size)
	if err != nil {
		return fmt.Errorf("%w: free-space sections total: %w", utils.ErrCorrupt, err)
	}
	e.total = total
	e.rows = append(e.rows, sec)
	return nil
}

// fullBlock expands the whole free child indirect block at blockOff with
// rows rows: one section per direct row and, for every entry of an indirect
// row, the whole child block below it (H5HF__sect_indirect_init_rows,
// H5HFsection.c:2204-2425).
func (e *fsRowExpansion) fullBlock(blockOff, rows uint64) error {
	for r := uint64(0); r < rows; r++ {
		if r < e.t.maxDirectRows {
			sec, err := e.t.rowSection(blockOff, r, 0, e.t.width)
			if err != nil {
				return err
			}
			if err := e.add(sec); err != nil {
				return err
			}
			continue
		}
		childRows, err := e.t.childRowsFor(r)
		if err != nil {
			return fmt.Errorf("%w: free-space indirect block at heap offset %d has an unusable indirect row %d",
				utils.ErrCorrupt, blockOff, r)
		}
		for c := uint64(0); c < e.t.width; c++ {
			childOff, err := heapBlockOffset(blockOff, e.t, r, c)
			if err != nil {
				return err
			}
			if err := e.fullBlock(childOff, childRows); err != nil {
				return err
			}
		}
	}
	return nil
}

// heapBlockOffset returns the heap offset of slot (row, col) of the indirect
// block at blockOff.
func heapBlockOffset(blockOff uint64, t *fractalHeapTable, row, col uint64) (uint64, error) {
	off, err := utils.SafeAdd(blockOff, t.rowBlockOff[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	rel, err := utils.SafeMultiply(col, t.rowBlockSize[row])
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	off, err = utils.SafeAdd(off, rel)
	if err != nil {
		return 0, fmt.Errorf("fractal heap block offset: %w", err)
	}
	return off, nil
}

// setSections installs the expanded sections and recounts the first-row ones.
func (fs *heapFreeSpace) setSections(rows []heapFreeSection) {
	fs.sections = rows
	fs.hasRowSect = false
	fs.rowSectCount = 0
	for _, sec := range rows {
		if sec.typ == fsHeapSectionFirstRow {
			fs.hasRowSect = true
			fs.rowSectCount++
		}
	}
}

// verifyHeapChecksum checks the Jenkins lookup3 checksum in the last four
// bytes of a free-space header or section info block.
func verifyHeapChecksum(buf []byte, what string, addr uint64) error {
	if len(buf) < heapChecksumSize {
		return fmt.Errorf("%w: %s at 0x%X is too short", utils.ErrCorrupt, what, addr)
	}
	n := len(buf) - heapChecksumSize
	stored := binary.LittleEndian.Uint32(buf[n:])
	if computed := core.JenkinsChecksum(buf[:n]); stored != computed {
		return fmt.Errorf("%w: fractal heap %s at 0x%X has checksum 0x%08X, computed 0x%08X",
			utils.ErrCorrupt, what, addr, stored, computed)
	}
	return nil
}

// validateFreeSpaceBlocks checks that every single section lies in the free
// area of an allocated direct block and that no two single sections overlap.
// Live object extents are checked separately by AdoptObjects.
func (fh *WritableFractalHeap) validateFreeSpaceBlocks() error {
	if fh.fsMeta == nil {
		return nil
	}
	var ranges []heapExtent
	for _, sec := range fh.fsMeta.sections {
		if sec.typ != fsHeapSectionSingle {
			continue
		}
		blk, ok := fh.findDirectBlock(sec.offset)
		if !ok {
			return fmt.Errorf("%w: free-space section at heap offset %d of %d bytes is outside the heap's direct blocks",
				utils.ErrCorrupt, sec.offset, sec.size)
		}
		start := blk.BlockOffset + fh.table.overhead
		end := blk.BlockOffset + blk.Size
		secEnd, err := utils.SafeAdd(sec.offset, sec.size)
		if err != nil || sec.offset < start || secEnd > end {
			return fmt.Errorf("%w: free-space section at heap offset %d of %d bytes is outside the free area [%d, %d) of its direct block",
				utils.ErrCorrupt, sec.offset, sec.size, start, end)
		}
		ranges = append(ranges, heapExtent{start: sec.offset, length: sec.size})
	}
	slices.SortFunc(ranges, func(a, b heapExtent) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(ranges); i++ {
		prevEnd, err := utils.SafeAdd(ranges[i-1].start, ranges[i-1].length)
		if err != nil || ranges[i].start < prevEnd {
			return fmt.Errorf("%w: free-space sections overlap at heap offset %d",
				utils.ErrCorrupt, ranges[i].start)
		}
	}
	return nil
}

// validateFreeSpaceObjectsWith checks that every loaded single free-space
// section is contained in the free extents computed from the live heap IDs; a
// section overlapping a live object is corruption (H5HF__sect_single_valid).
func (fh *WritableFractalHeap) validateFreeSpaceObjectsWith(free map[*WritableDirectBlock][]heapExtent) error {
	if fh.fsMeta == nil {
		return nil
	}
	for _, sec := range fh.fsMeta.sections {
		if sec.typ != fsHeapSectionSingle {
			continue
		}
		blk, ok := fh.findDirectBlock(sec.offset)
		if !ok {
			return fmt.Errorf("%w: free-space section at heap offset %d is outside the heap's direct blocks",
				utils.ErrCorrupt, sec.offset)
		}
		localStart := sec.offset - blk.BlockOffset
		localEnd, err := utils.SafeAdd(localStart, sec.size)
		if err != nil || !extentCovered(free[blk], localStart, localEnd) {
			return fmt.Errorf("%w: free-space section at heap offset %d of %d bytes overlaps a live heap object or block header",
				utils.ErrCorrupt, sec.offset, sec.size)
		}
	}
	return nil
}

// extentCovered reports whether [start, end) lies inside one extent of the
// sorted, non-overlapping free list.
func extentCovered(free []heapExtent, start, end uint64) bool {
	for _, e := range free {
		eEnd := e.start + e.length
		if start >= e.start && end <= eEnd {
			return true
		}
		if e.start > start {
			return false
		}
	}
	return false
}

// rowSection builds the first-row section of one indirect block row: the
// unallocated slots [col, col+nentries) of row row of the block at blockOff.
// Its size is the free capacity of a direct block of that row, not the span
// of the entries (H5HF__sect_row_create, H5HFsection.c:2301-2315).
func (t *fractalHeapTable) rowSection(blockOff, row, col, nentries uint64) (heapFreeSection, error) {
	if row >= t.maxDirectRows || row >= uint64(len(t.rowBlockSize)) {
		return heapFreeSection{}, fmt.Errorf("%w: free-space row %d is not a direct block row", utils.ErrCorrupt, row)
	}
	if nentries == 0 || col >= t.width || col+nentries > t.width {
		return heapFreeSection{}, fmt.Errorf("%w: free-space row section of %d entries at column %d of a %d-wide row",
			utils.ErrCorrupt, nentries, col, t.width)
	}
	return heapFreeSection{
		offset:    blockOff + t.rowBlockOff[row] + col*t.rowBlockSize[row],
		size:      t.rowBlockSize[row] - t.overhead,
		typ:       fsHeapSectionFirstRow,
		iblockOff: blockOff,
		row:       uint16(row),      //nolint:gosec // G115: row < max_direct_rows <= 64
		col:       uint16(col),      //nolint:gosec // G115: col < width
		nentries:  uint16(nentries), //nolint:gosec // G115: nentries <= width
	}, nil
}

// findIndirectBlock returns the indirect block of the heap rooted at
// blockOff: the root (0) or a child indirect block, or nil when the heap has
// no such block.
func (fh *WritableFractalHeap) findIndirectBlock(blockOff uint64) *WritableIndirectBlock {
	for _, ib := range indirectPostOrder(fh.RootIndirectBlock) {
		if ib.Header.BlockOffset == blockOff {
			return ib
		}
	}
	return nil
}

// rowEntryRange is the entry range one first-row section covers in its
// indirect block.
type rowEntryRange struct{ blockOff, start, end uint64 }

// validateRowSections checks the loaded first-row sections against the
// loaded block tree: each names unallocated slots of a direct row of an
// indirect block the tree has or of a child indirect block reached through
// unallocated indirect slots, at the heap offset and size the doubling table
// gives that row, and no two cover the same slot.
func (fh *WritableFractalHeap) validateRowSections(t *fractalHeapTable) error {
	covered := make([]rowEntryRange, 0, len(fh.rowSections))
	for _, sec := range fh.rowSections {
		r, err := fh.validateRowSection(sec, t)
		if err != nil {
			return err
		}
		for _, c := range covered {
			if c.blockOff == r.blockOff && r.start < c.end && c.start < r.end {
				return fmt.Errorf("%w: free-space row sections overlap at entry %d of the indirect block at heap offset %d",
					utils.ErrCorrupt, max(r.start, c.start), sec.iblockOff)
			}
		}
		covered = append(covered, r)
	}
	return nil
}

// validateRowSection checks one loaded first-row section against the block
// tree and returns the range of indirect-block entries it covers.
func (fh *WritableFractalHeap) validateRowSection(sec heapFreeSection, t *fractalHeapTable) (rowEntryRange, error) {
	ib, nrows, err := fh.indirectRowsAt(t, sec.iblockOff)
	if err != nil {
		return rowEntryRange{}, err
	}
	row := uint64(sec.row)
	if uint64(sec.col) >= t.width || row >= nrows {
		return rowEntryRange{}, fmt.Errorf("%w: free-space row section at heap offset %d names row %d column %d of a %d-row, %d-wide indirect block",
			utils.ErrCorrupt, sec.offset, row, sec.col, nrows, t.width)
	}
	if row >= t.maxDirectRows {
		return rowEntryRange{}, fmt.Errorf("%w: free-space row section at heap offset %d names indirect row %d, not a direct row",
			utils.ErrCorrupt, sec.offset, row)
	}
	want, err := t.rowSection(sec.iblockOff, row, uint64(sec.col), uint64(sec.nentries))
	if err != nil {
		return rowEntryRange{}, err
	}
	if sec.offset != want.offset || sec.size != want.size {
		return rowEntryRange{}, fmt.Errorf("%w: free-space row section at heap offset %d of %d bytes, the doubling table gives %d of %d",
			utils.ErrCorrupt, sec.offset, sec.size, want.offset, want.size)
	}
	start := row*t.width + uint64(sec.col)
	end := start + uint64(sec.nentries)
	if end > nrows*t.width {
		return rowEntryRange{}, fmt.Errorf("%w: free-space row section at heap offset %d covers entries %d..%d of a %d-entry indirect block",
			utils.ErrCorrupt, sec.offset, start, end, nrows*t.width)
	}
	if ib != nil {
		for e := start; e < end; e++ {
			if ib.children[e].direct != nil || ib.children[e].indirect != nil {
				return rowEntryRange{}, fmt.Errorf("%w: free-space row section covers allocated block slot %d of the indirect block at heap offset %d",
					utils.ErrCorrupt, e, sec.iblockOff)
			}
		}
	}
	return rowEntryRange{blockOff: sec.iblockOff, start: start, end: end}, nil
}

// indirectRowsAt returns the indirect block the loaded tree holds at heap
// offset blockOff (nil when no such block exists), and its row count. A
// block that does not exist yet is accepted only when the doubling table
// places it in a chain of unallocated indirect slots below the root; its row
// count comes from the slot's row (H5HF__dtable_size_to_rows).
func (fh *WritableFractalHeap) indirectRowsAt(t *fractalHeapTable, blockOff uint64) (*WritableIndirectBlock, uint64, error) {
	if ib := fh.findIndirectBlock(blockOff); ib != nil {
		return ib, uint64(ib.Header.NumRows), nil
	}
	if fh.RootIndirectBlock == nil {
		return nil, 0, fmt.Errorf("%w: free-space row section names indirect block at heap offset %d, but the heap has no indirect root",
			utils.ErrCorrupt, blockOff)
	}
	cur := fh.RootIndirectBlock
	base := uint64(0)
	nrows := uint64(cur.Header.NumRows)
	for {
		if blockOff <= base {
			return nil, 0, fmt.Errorf("%w: free-space row section names indirect block at heap offset %d, which the heap has not",
				utils.ErrCorrupt, blockOff)
		}
		next, childOff, childRows, err := t.indirectSlotFor(cur, base, nrows, blockOff)
		if err != nil {
			return nil, 0, err
		}
		if childOff == blockOff {
			if next != nil {
				return next, uint64(next.Header.NumRows), nil
			}
			return nil, childRows, nil
		}
		cur, base, nrows = next, childOff, childRows
	}
}

// indirectSlotFor returns the slot of the indirect block at base (rows nrows,
// loaded tree node cur; nil below an unallocated block) that contains
// blockOff: its child block offset and child row count, and the loaded child
// indirect block when the slot holds one.
func (t *fractalHeapTable) indirectSlotFor(cur *WritableIndirectBlock, base, nrows, blockOff uint64) (
	next *WritableIndirectBlock, childOff, childRows uint64, err error) {
	row, col, ok := t.slotAt(blockOff - base)
	if !ok || row >= nrows {
		return nil, 0, 0, fmt.Errorf("%w: indirect block at heap offset %d has no slot for heap offset %d",
			utils.ErrCorrupt, base, blockOff)
	}
	if row < t.maxDirectRows {
		return nil, 0, 0, fmt.Errorf("%w: indirect block at heap offset %d lies inside a direct block row",
			utils.ErrCorrupt, blockOff)
	}
	childRows, err = t.childRowsFor(row)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%w: row %d cannot hold a child indirect block", utils.ErrCorrupt, row)
	}
	childOff, err = heapBlockOffset(base, t, row, col)
	if err != nil {
		return nil, 0, 0, err
	}
	if cur != nil {
		switch ch := cur.children[row*t.width+col]; {
		case ch.direct != nil:
			return nil, 0, 0, fmt.Errorf("%w: indirect block at heap offset %d is a slot holding a direct block",
				utils.ErrCorrupt, blockOff)
		case ch.indirect != nil:
			next = ch.indirect
		}
	}
	return next, childOff, childRows, nil
}

// slotAt returns the row and column of the doubling-table slot whose block
// starts at rel bytes from the start of a block, or false when rel lies in no
// row of the table. rel may lie inside a child indirect block's span, in
// which case the returned column is the slot that contains it.
func (t *fractalHeapTable) slotAt(rel uint64) (row, col uint64, ok bool) {
	for r := uint64(0); r < t.maxRootRows; r++ {
		rowStart := t.rowBlockOff[r]
		if rel < rowStart || rel >= rowStart+t.rowBlockSize[r]*t.width {
			continue
		}
		return r, (rel - rowStart) / t.rowBlockSize[r], true
	}
	return 0, 0, false
}

// entrySpan is a run of n indirect-block entries starting at entry start.
type entrySpan struct{ start, n uint64 }

// subtractEntrySpans removes the entry range [from, to) from spans.
func subtractEntrySpans(spans []entrySpan, from, to uint64) []entrySpan {
	var next []entrySpan
	for _, r := range spans {
		re := r.start + r.n
		if to <= r.start || from >= re {
			next = append(next, r)
			continue
		}
		if r.start < from {
			next = append(next, entrySpan{start: r.start, n: from - r.start})
		}
		if to < re {
			next = append(next, entrySpan{start: to, n: re - to})
		}
	}
	return next
}

// addRowSections records first-row sections for the unallocated slots
// [startEntry, startEntry+nentries) of the indirect block at blockOff that
// no section covers yet, one section per direct row (H5HF__hdr_skip_blocks →
// H5HF__sect_indirect_add, H5HFsection.c).
func (fh *WritableFractalHeap) addRowSections(t *fractalHeapTable, blockOff, startEntry, nentries uint64) error {
	ranges := []entrySpan{{start: startEntry, n: nentries}}
	for _, sec := range fh.rowSections {
		if sec.iblockOff != blockOff {
			continue
		}
		es := uint64(sec.row)*t.width + uint64(sec.col)
		ranges = subtractEntrySpans(ranges, es, es+uint64(sec.nentries))
	}
	for _, r := range ranges {
		if err := fh.appendRowSections(t, blockOff, r.start, r.n); err != nil {
			return err
		}
	}
	return nil
}

// appendRowSections appends one first-row section per direct row for the
// entries [start, start+n) of the indirect block at blockOff.
func (fh *WritableFractalHeap) appendRowSections(t *fractalHeapTable, blockOff, start, n uint64) error {
	for n > 0 {
		row := start / t.width
		col := start % t.width
		take := min(n, t.width-col)
		sec, err := t.rowSection(blockOff, row, col, take)
		if err != nil {
			return err
		}
		fh.rowSections = append(fh.rowSections, sec)
		start += take
		n -= take
	}
	return nil
}

// takeRowSectionSlot removes the first entry of the row section at index idx
// and returns the row and column of the slot it described.
func (fh *WritableFractalHeap) takeRowSectionSlot(t *fractalHeapTable, idx int) (row, col uint64, err error) {
	sec := fh.rowSections[idx]
	if sec.nentries == 1 {
		fh.rowSections = append(fh.rowSections[:idx], fh.rowSections[idx+1:]...)
		return uint64(sec.row), uint64(sec.col), nil
	}
	shrunk, err := t.rowSection(sec.iblockOff, uint64(sec.row), uint64(sec.col)+1, uint64(sec.nentries)-1)
	if err != nil {
		return 0, 0, err
	}
	fh.rowSections[idx] = shrunk
	return uint64(sec.row), uint64(sec.col), nil
}

// noteSlotAllocated removes the slot at (row, col) of the indirect block at
// blockOff from the first-row sections: a direct block now occupies it.
func (fh *WritableFractalHeap) noteSlotAllocated(t *fractalHeapTable, blockOff, row, col uint64) error {
	idx := row*t.width + col
	var kept []heapFreeSection
	for _, sec := range fh.rowSections {
		if sec.iblockOff != blockOff {
			kept = append(kept, sec)
			continue
		}
		es := uint64(sec.row)*t.width + uint64(sec.col)
		ee := es + uint64(sec.nentries)
		if idx < es || idx >= ee {
			kept = append(kept, sec)
			continue
		}
		if idx > es {
			part, err := t.rowSection(blockOff, es/t.width, es%t.width, idx-es)
			if err != nil {
				return err
			}
			kept = append(kept, part)
		}
		if idx+1 < ee {
			part, err := t.rowSection(blockOff, (idx+1)/t.width, (idx+1)%t.width, ee-idx-1)
			if err != nil {
				return err
			}
			kept = append(kept, part)
		}
	}
	fh.rowSections = kept
	return nil
}

// buildFreeSpaceSections returns the free-space sections of the heap: one
// single section for every free extent of every allocated direct block (the
// holes inside allocated blocks) and the first-row sections of unallocated
// direct block slots, sorted by size then heap offset for a deterministic
// serialization. Unallocated slots never become type-0 sections: C cannot
// use a single section whose indirect entry has no direct block address
// (H5HFsection.c:581-610).
func (fh *WritableFractalHeap) buildFreeSpaceSections() []heapFreeSection {
	var sections []heapFreeSection
	for _, blk := range fh.directByOff {
		for _, e := range blk.free {
			if e.length == 0 {
				continue
			}
			sections = append(sections, heapFreeSection{
				offset: blk.BlockOffset + e.start,
				size:   e.length,
				typ:    fsHeapSectionSingle,
			})
		}
	}
	sections = append(sections, fh.rowSections...)
	slices.SortFunc(sections, func(a, b heapFreeSection) int {
		if c := cmp.Compare(a.size, b.size); c != 0 {
			return c
		}
		if c := cmp.Compare(a.offset, b.offset); c != 0 {
			return c
		}
		return cmp.Compare(a.typ, b.typ)
	})
	return sections
}

// encodeFreeSpaceSections serializes the section info (FSSE) image for
// sections (H5FS__cache_sinfo_serialize): single sections carry no extra
// payload, first-row sections carry the indirect block offset, row, column
// and entry count (H5HF_SECT_INDIRECT_SERIAL_SIZE, H5HFsection.c:37-42).
func encodeFreeSpaceSections(sections []heapFreeSection, fsHeaderAddr uint64,
	sb *core.Superblock, h *WritableHeapHeader, heapOffSize int) []byte {
	o := int(sb.OffsetSize)
	lenWidth := limitEncSize(h.MaxDirectBlockSize)
	offWidth := (int(h.MaxHeapSize) + 7) / 8
	cntWidth := limitEncSize(uint64(len(sections)))

	type group struct {
		size  uint64
		count uint64
	}
	var groups []group
	total := 5 + o + 4
	for _, sec := range sections {
		if len(groups) == 0 || groups[len(groups)-1].size != sec.size {
			groups = append(groups, group{size: sec.size})
		}
		groups[len(groups)-1].count++
		total += offWidth + 1
		if sec.typ == fsHeapSectionFirstRow {
			total += heapOffSize + 6
		}
	}
	total += len(groups) * (cntWidth + lenWidth)

	buf := make([]byte, total)
	copy(buf, fsHeapSectionSignature)
	buf[4] = fsHeapVersion
	writeUintVar(buf[5:], fsHeaderAddr, o, binary.LittleEndian)
	p := 5 + o
	i := 0
	for _, g := range groups {
		writeUintVar(buf[p:], g.count, cntWidth, binary.LittleEndian)
		p += cntWidth
		writeUintVar(buf[p:], g.size, lenWidth, binary.LittleEndian)
		p += lenWidth
		for j := uint64(0); j < g.count; j++ {
			sec := sections[i]
			writeUintVar(buf[p:], sec.offset, offWidth, binary.LittleEndian)
			p += offWidth
			buf[p] = sec.typ
			p++
			if sec.typ == fsHeapSectionFirstRow {
				writeUintVar(buf[p:], sec.iblockOff, heapOffSize, binary.LittleEndian)
				p += heapOffSize
				binary.LittleEndian.PutUint16(buf[p:], sec.row)
				p += 2
				binary.LittleEndian.PutUint16(buf[p:], sec.col)
				p += 2
				binary.LittleEndian.PutUint16(buf[p:], sec.nentries)
				p += 2
			}
			i++
		}
	}
	binary.LittleEndian.PutUint32(buf[p:], core.JenkinsChecksum(buf[:p]))
	return buf
}

// encodeFreeSpaceHeader serializes the free-space manager header (FSHD)
// image (H5FS__cache_hdr_serialize).
func encodeFreeSpaceHeader(h *WritableHeapHeader, sb *core.Superblock, totalSpace, count,
	sectAddr, sectSize, allocSectSize uint64) []byte {
	l, o := int(sb.LengthSize), int(sb.OffsetSize)
	buf := make([]byte, fsHeaderSize(l, o))
	copy(buf, fsHeapHeaderSignature)
	buf[4] = fsHeapVersion
	buf[5] = fsHeapClientFractal
	p := 6
	writeUintVar(buf[p:], totalSpace, l, binary.LittleEndian)
	p += l
	writeUintVar(buf[p:], count, l, binary.LittleEndian)
	p += l
	writeUintVar(buf[p:], count, l, binary.LittleEndian) // serial_sect_count
	p += l
	writeUintVar(buf[p:], 0, l, binary.LittleEndian) // ghost_sect_count
	p += l
	binary.LittleEndian.PutUint16(buf[p:], fsHeapClasses)
	p += 2
	binary.LittleEndian.PutUint16(buf[p:], fsHeapShrinkPercent)
	p += 2
	binary.LittleEndian.PutUint16(buf[p:], fsHeapExpandPercent)
	p += 2
	binary.LittleEndian.PutUint16(buf[p:], h.MaxHeapSize)
	p += 2
	writeUintVar(buf[p:], h.MaxDirectBlockSize, l, binary.LittleEndian)
	p += l
	writeUintVar(buf[p:], sectAddr, o, binary.LittleEndian)
	p += o
	writeUintVar(buf[p:], sectSize, l, binary.LittleEndian)
	p += l
	writeUintVar(buf[p:], allocSectSize, l, binary.LittleEndian)
	p += l
	binary.LittleEndian.PutUint32(buf[p:], core.JenkinsChecksum(buf[:p]))
	return buf
}
