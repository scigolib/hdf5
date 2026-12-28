// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"errors"
	"fmt"
	"slices"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
)

// encodedHeapBlock is a block image with the address it is written at.
type encodedHeapBlock struct {
	addr uint64
	data []byte
	what string
}

// heapFSOperation is the free-space manager state a heap write publishes.
type heapFSOperation struct {
	present    bool
	headerAddr uint64
	sectAddr   uint64
	header     []byte
	sect       []byte
	obsolete   []heapObsoleteBlock
}

// HeapWritePlan is a fully validated, allocated and encoded heap rewrite:
// Write emits the images in dependency order (direct blocks, free-space
// sections, free-space header, indirect blocks children first, heap header)
// and returns the superseded blocks to the allocator once the header is
// published. Rollback discards an unwritten plan.
type HeapWritePlan struct {
	images    []encodedHeapBlock
	obsolete  []heapObsoleteBlock
	allocator Allocator
	commit    func()
	rollback  func()
	release   func()
	done      bool
}

// Write writes every prepared image in order, commits the plan and then
// frees the superseded blocks. Any failure before the last image keeps the
// heap header unpublished: it is written last. A failure to release a
// superseded block after the commit is returned as a PostCommitCleanupError:
// the new heap is published and the plan is committed.
func (p *HeapWritePlan) Write(writer Writer) error {
	for _, b := range p.images {
		if err := writer.WriteAtAddress(b.data, b.addr); err != nil {
			return fmt.Errorf("failed to write %s at 0x%X: %w", b.what, b.addr, err)
		}
	}
	p.done = true
	p.commit()
	if err := freeObsoleteBlocks(p.allocator, p.obsolete); err != nil {
		return &PostCommitCleanupError{Err: err}
	}
	return nil
}

// PostCommitCleanupError reports a heap rewrite that was fully written and
// committed, but whose superseded blocks could not all be returned to the
// allocator. The new heap header is published and the file is consistent;
// the blocks named by the wrapped error stay unreferenced until the
// allocator reclaims them. Callers keep their in-memory state as committed
// and report this error to their caller.
type PostCommitCleanupError struct {
	Err error
}

// Error describes the post-commit cleanup failure.
func (e *PostCommitCleanupError) Error() string {
	return "fractal heap published, but superseded blocks could not be released: " + e.Err.Error()
}

// Unwrap returns the joined allocator errors.
func (e *PostCommitCleanupError) Unwrap() error { return e.Err }

// IsPostCommitCleanup reports whether err is a cleanup-only outcome: the
// heap rewrite was fully written and committed and only the release of
// superseded blocks failed. It unwraps single-error wrappers (fmt.Errorf
// with %w) but not errors.Join or a PartialWriteError: a later write failure
// joined with a cleanup failure is not cleanup-only.
func IsPostCommitCleanup(err error) bool {
	for err != nil {
		if _, multi := err.(interface{ Unwrap() []error }); multi {
			// errors.Join and other multi-error wrappers are never cleanup-only.
			return false
		}
		if _, ok := err.(interface{ postCommitCleanup() }); ok {
			return true
		}
		single, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = single.Unwrap()
	}
	return false
}

// postCommitCleanup marks the cleanup-only error type for IsPostCommitCleanup;
// PartialWriteError does not implement it.
func (*PostCommitCleanupError) postCommitCleanup() {}

// PartialWriteError reports a multi-structure change that wrote some of its
// structures and then failed: at least one earlier structure (for a dense
// change, the fractal heap) is already published, and a later write (name
// index, creation-order index or object header patch) failed. The file is
// therefore partial: the new heap sits next to an older index or message.
// Cleanup carries an earlier PostCommitCleanupError when the published heap
// also could not release its superseded blocks. Callers must not treat
// in-memory state as matching the file; the file must be closed and reloaded
// before further use. The hdf5.FileWriter records this error and refuses every
// later attribute or link mutation on it until the file is reloaded.
type PartialWriteError struct {
	Err     error
	Cleanup error
}

// Error describes the later failure and, when present, the earlier cleanup
// failure.
func (e *PartialWriteError) Error() string {
	if e.Cleanup != nil {
		return e.Err.Error() + " (additionally: " + e.Cleanup.Error() + ")"
	}
	return e.Err.Error()
}

// Unwrap returns the later write failure.
func (e *PartialWriteError) Unwrap() error { return e.Err }

// Rollback discards a plan that has not been written: its allocations are
// released and the heap returns to the state before PrepareWrite.
func (p *HeapWritePlan) Rollback() {
	if p.done {
		return
	}
	p.done = true
	p.rollback()
	p.release()
}

// planAllocator wraps the file allocator during one write plan and records
// what the plan allocated, so a failed plan can hand the blocks back.
type planAllocator struct {
	Allocator
	made []heapObsoleteBlock
}

func (p *planAllocator) alloc(size uint64) (uint64, error) {
	addr, err := p.Allocate(size)
	if err != nil {
		return 0, err
	}
	p.made = append(p.made, heapObsoleteBlock{addr: addr, size: size})
	return addr, nil
}

// release returns every block the failed plan allocated to the allocator,
// newest first, so a trailing allocation shrinks the end of the file again.
func (p *planAllocator) release() {
	for i := len(p.made) - 1; i >= 0; i-- {
		// A rollback cannot report a second failure: a block the allocator
		// refuses to take back stays allocated but unreferenced.
		_ = freeObsoleteBlocks(p.Allocator, p.made[i:i+1])
	}
	p.made = nil
}

// assignBlockAddresses gives addresses to every block without one: all
// blocks when fresh is true (WriteToFile of a new heap), otherwise only
// blocks created since the load. It returns the direct blocks in write order
// (new blocks first) and the indirect blocks in post-order, children before
// their parents.
func (fh *WritableFractalHeap) assignBlockAddresses(alloc *planAllocator, t *fractalHeapTable,
	headerAddr uint64, fresh bool) (directs []*WritableDirectBlock, indirects []*WritableIndirectBlock, err error) {
	directs, err = fh.assignDirectAddresses(alloc, headerAddr, fresh)
	if err != nil {
		return nil, nil, err
	}
	indirects, err = fh.assignIndirectAddresses(alloc, t, headerAddr, fresh)
	if err != nil {
		return nil, nil, err
	}
	if err := fh.syncIndirectLinks(fh.RootIndirectBlock); err != nil {
		return nil, nil, err
	}
	if fh.RootIndirectBlock != nil {
		fh.Header.RootBlockAddress = fh.RootIndirectBlock.addr
	} else if fh.DirectBlock != nil {
		fh.Header.RootBlockAddress = fh.DirectBlock.addr
	}
	return directs, indirects, nil
}

// assignDirectAddresses allocates the addresses of new direct blocks (all
// blocks for a fresh heap), points every block at the heap header and returns
// them in write order: new blocks first, existing blocks after them.
func (fh *WritableFractalHeap) assignDirectAddresses(alloc *planAllocator,
	headerAddr uint64, fresh bool) ([]*WritableDirectBlock, error) {
	var newDirect, oldDirect []*WritableDirectBlock
	for _, blk := range fh.sortedDirectBlocks() {
		fh.touchBlock(blk)
		blk.HeapHeaderAddress = headerAddr
		if !fresh && blk.addr != 0 {
			oldDirect = append(oldDirect, blk)
			continue
		}
		addr := blk.addr
		if fresh || addr == 0 {
			allocated, err := alloc.alloc(blk.Size)
			if err != nil {
				return nil, fmt.Errorf("failed to allocate direct block: %w", err)
			}
			addr = allocated
		}
		blk.addr = addr
		blk.loaded = false
		newDirect = append(newDirect, blk)
	}
	return append(newDirect, oldDirect...), nil
}

// assignIndirectAddresses allocates the addresses of new indirect blocks
// (all of them for a fresh heap), points every block at the heap header and
// returns them post-order: children before their parents.
func (fh *WritableFractalHeap) assignIndirectAddresses(alloc *planAllocator, t *fractalHeapTable,
	headerAddr uint64, fresh bool) ([]*WritableIndirectBlock, error) {
	var indirects []*WritableIndirectBlock
	for _, ib := range indirectPostOrder(fh.RootIndirectBlock) {
		fh.touchIndirect(ib)
		if fresh || !ib.loaded || ib.addr == 0 {
			addr := ib.addr
			if fresh || addr == 0 {
				nrows := uint64(ib.Header.NumRows)
				allocated, err := alloc.alloc(fh.indirectBlockSize(nrows, t))
				if err != nil {
					return nil, fmt.Errorf("failed to allocate indirect block: %w", err)
				}
				addr = allocated
			}
			ib.addr = addr
			ib.loadedAddress = addr
			ib.loaded = false
		}
		ib.Header.HeapHeaderAddr = headerAddr
		indirects = append(indirects, ib)
	}
	return indirects, nil
}

// encodeDirectImages encodes the direct block images in write order.
func (fh *WritableFractalHeap) encodeDirectImages(sb *core.Superblock, directs []*WritableDirectBlock) ([]encodedHeapBlock, error) {
	out := make([]encodedHeapBlock, 0, len(directs))
	for _, blk := range directs {
		img, err := fh.encodeDirectBlock(blk, sb)
		if err != nil {
			return nil, fmt.Errorf("failed to encode direct block at 0x%X: %w", blk.addr, err)
		}
		out = append(out, encodedHeapBlock{addr: blk.addr, data: img, what: "direct block"})
	}
	return out, nil
}

// encodeIndirectImages encodes the indirect block images in write order.
func (fh *WritableFractalHeap) encodeIndirectImages(sb *core.Superblock, t *fractalHeapTable,
	indirects []*WritableIndirectBlock) ([]encodedHeapBlock, error) {
	out := make([]encodedHeapBlock, 0, len(indirects))
	for _, ib := range indirects {
		img, err := ib.encode(sb, t.offSize)
		if err != nil {
			return nil, fmt.Errorf("failed to encode indirect block at 0x%X: %w", ib.addr, err)
		}
		out = append(out, encodedHeapBlock{addr: ib.addr, data: img, what: "indirect block"})
	}
	return out, nil
}

// planFreeSpace plans the free-space manager rewrite: one single section per
// actual free extent of the allocated direct blocks and one first-row
// section per unallocated direct block slot the heap tracks. The new manager
// is written to freshly allocated blocks — a new header (FSHD) and a new
// section image (FSSE) — and published only through the heap header, which
// is written last: until the new header arrives, the loaded header, root
// block and manager blocks of the previous state stay untouched and
// loadable. The superseded manager blocks are returned as obsolete and freed
// after the commit. A heap with no free sections drops the manager
// (HADDR_UNDEF).
func (fh *WritableFractalHeap) planFreeSpace(alloc *planAllocator, sb *core.Superblock,
	t *fractalHeapTable, fresh bool) (*heapFSOperation, error) {
	var old *heapFreeSpace
	if !fresh {
		old = fh.fsMeta
	}
	writeFS := old != nil || fh.Header.CurrentNumRows > 0
	if !writeFS {
		return &heapFSOperation{}, nil
	}
	sections := fh.buildFreeSpaceSections()
	if len(sections) == 0 {
		return fh.dropFreeSpaceManager(old, sb), nil
	}

	l, o := int(sb.LengthSize), int(sb.OffsetSize)
	op := &heapFSOperation{obsolete: obsoleteFreeSpaceManager(old, l, o)}
	headerAddr, err := alloc.alloc(fsHeaderSize(l, o))
	if err != nil {
		return nil, fmt.Errorf("failed to allocate free-space manager header: %w", err)
	}
	sectImg := encodeFreeSpaceSections(sections, headerAddr, sb, fh.Header, int(t.offSize))
	sectSize := uint64(len(sectImg))
	sectAddr, err := alloc.alloc(sectSize)
	if err != nil {
		return nil, fmt.Errorf("failed to allocate free-space sections: %w", err)
	}
	total, err := sectionsTotalSize(sections)
	if err != nil {
		return nil, err
	}
	op.present = true
	op.headerAddr = headerAddr
	op.sectAddr = sectAddr
	op.header = encodeFreeSpaceHeader(fh.Header, sb, total, uint64(len(sections)), sectAddr, sectSize, sectSize)
	op.sect = sectImg
	fh.Header.FreeSectionAddress = headerAddr
	// The heap now describes the manager it is about to write: a later rewrite
	// of the same heap marks this manager as its obsolete predecessor.
	fh.fsMeta = newHeapFreeSpaceState(headerAddr, sectAddr, sectSize, sectSize, total, sections, fh.Header)
	return op, nil
}

// dropFreeSpaceManager clears the heap's free-space manager when no free
// section is left and marks the loaded manager's blocks as superseded.
func (fh *WritableFractalHeap) dropFreeSpaceManager(old *heapFreeSpace, sb *core.Superblock) *heapFSOperation {
	op := &heapFSOperation{
		obsolete: obsoleteFreeSpaceManager(old, int(sb.LengthSize), int(sb.OffsetSize)),
	}
	fh.Header.FreeSectionAddress = heapUndefAddress
	fh.fsMeta = nil
	return op
}

// obsoleteFreeSpaceManager lists the blocks of a loaded manager as obsolete:
// its header and its section image.
func obsoleteFreeSpaceManager(old *heapFreeSpace, l, o int) []heapObsoleteBlock {
	if old == nil {
		return nil
	}
	var out []heapObsoleteBlock
	if old.headerAddr != 0 {
		out = append(out, heapObsoleteBlock{addr: old.headerAddr, size: fsHeaderSize(l, o)})
	}
	if old.sectAddr != 0 && old.allocSectSz != 0 {
		out = append(out, heapObsoleteBlock{addr: old.sectAddr, size: old.allocSectSz})
	}
	return out
}

// sectionsTotalSize sums the sizes of the free-space sections.
func sectionsTotalSize(sections []heapFreeSection) (uint64, error) {
	var total uint64
	for _, sec := range sections {
		var err error
		if total, err = utils.SafeAdd(total, sec.size); err != nil {
			return 0, fmt.Errorf("free-space sections total: %w", err)
		}
	}
	return total, nil
}

// newHeapFreeSpaceState describes the manager the heap is about to write.
func newHeapFreeSpaceState(headerAddr, sectAddr, allocSectSz, sectSize, total uint64,
	sections []heapFreeSection, h *WritableHeapHeader) *heapFreeSpace {
	count := uint64(len(sections))
	fs := &heapFreeSpace{
		headerAddr: headerAddr, totalSpace: total, totalCount: count, serialCount: count,
		maxSectAddr: h.MaxHeapSize, maxSectSize: h.MaxDirectBlockSize,
		sectAddr: sectAddr, sectSize: sectSize, allocSectSz: allocSectSz,
		sections: slices.Clone(sections),
	}
	for _, sec := range sections {
		if sec.typ == fsHeapSectionFirstRow {
			fs.hasRowSect = true
			fs.rowSectCount++
		}
	}
	return fs
}

// freeObsoleteBlocks returns superseded blocks to the allocator after the new
// heap header is written. The allocator used by the file writer frees them
// for reuse; allocators without Free leave those bytes unreferenced, which
// does not invalidate the file. Every block is attempted and the errors of
// those that could not be freed are joined and returned.
func freeObsoleteBlocks(allocator Allocator, blocks []heapObsoleteBlock) error {
	fr, ok := allocator.(interface {
		Free(offset, size uint64) error
	})
	if !ok {
		return nil
	}
	var errs []error
	for _, b := range blocks {
		if b.addr == 0 || b.size == 0 {
			continue
		}
		if err := fr.Free(b.addr, b.size); err != nil {
			errs = append(errs, fmt.Errorf("free superseded block at 0x%X of %d bytes: %w", b.addr, b.size, err))
		}
	}
	return errors.Join(errs...)
}
