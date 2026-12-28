// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import "slices"

// heapChange is the in-memory snapshot BeginChange takes so that
// RollbackChange can restore the heap exactly. It follows copy-on-write:
// blocks and indirect block entry slices are captured only when the change
// is about to modify them, so a clean loaded heap costs nothing per block.
type heapChange struct {
	header       WritableHeapHeader
	root         *WritableIndirectBlock
	direct       *WritableDirectBlock
	directByOff  map[uint64]*WritableDirectBlock
	directBlocks map[uint64]*WritableDirectBlock
	rowSections  []heapFreeSection
	fsMeta       *heapFreeSpace
	liveBytes    uint64
	obsolete     []heapObsoleteBlock
	adopted      bool
	blocks       map[*WritableDirectBlock]*directBlockChange
	indirects    map[*WritableIndirectBlock]*indirectBlockChange
}

type directBlockChange struct {
	objects        []byte
	free           []heapExtent
	freeOffset     uint64
	addr           uint64
	loaded         bool
	heapHeaderAddr uint64
}

type indirectBlockChange struct {
	header         WritableIndirectBlockHeader
	childAddresses []uint64
	children       []heapChild
	parent         *WritableIndirectBlock
	parentEntry    int
	addr           uint64
	loadedAddress  uint64
	loaded         bool
}

// BeginChange snapshots the heap's mutable state for an in-memory change
// that CommitChange keeps or RollbackChange undoes. Nested calls share the
// outer snapshot.
func (fh *WritableFractalHeap) BeginChange() {
	if fh.change != nil {
		return
	}
	ch := &heapChange{
		root:         fh.RootIndirectBlock,
		direct:       fh.DirectBlock,
		directByOff:  make(map[uint64]*WritableDirectBlock, len(fh.directByOff)),
		directBlocks: make(map[uint64]*WritableDirectBlock, len(fh.DirectBlocks)),
		rowSections:  slices.Clone(fh.rowSections),
		fsMeta:       fh.fsMeta,
		liveBytes:    fh.liveBytes,
		obsolete:     slices.Clone(fh.obsolete),
		adopted:      fh.adopted,
		blocks:       make(map[*WritableDirectBlock]*directBlockChange),
		indirects:    make(map[*WritableIndirectBlock]*indirectBlockChange),
	}
	if fh.Header != nil {
		ch.header = *fh.Header
	}
	for k, v := range fh.directByOff {
		ch.directByOff[k] = v
	}
	for k, v := range fh.DirectBlocks {
		ch.directBlocks[k] = v
	}
	fh.change = ch
}

// CommitChange makes the changes since BeginChange permanent.
func (fh *WritableFractalHeap) CommitChange() {
	fh.change = nil
}

// RollbackChange restores the heap to the state BeginChange captured.
func (fh *WritableFractalHeap) RollbackChange() {
	ch := fh.change
	if ch == nil {
		return
	}
	fh.change = nil
	if fh.Header != nil {
		*fh.Header = ch.header
	}
	fh.RootIndirectBlock = ch.root
	fh.DirectBlock = ch.direct
	fh.directByOff = ch.directByOff
	fh.DirectBlocks = ch.directBlocks
	fh.rowSections = ch.rowSections
	fh.fsMeta = ch.fsMeta
	fh.liveBytes = ch.liveBytes
	fh.obsolete = ch.obsolete
	fh.adopted = ch.adopted
	for blk, orig := range ch.blocks {
		blk.Objects = orig.objects
		blk.free = orig.free
		blk.FreeOffset = orig.freeOffset
		blk.addr = orig.addr
		blk.loaded = orig.loaded
		blk.HeapHeaderAddress = orig.heapHeaderAddr
	}
	for ib, orig := range ch.indirects {
		ib.Header = orig.header
		ib.ChildAddresses = orig.childAddresses
		ib.children = orig.children
		ib.parent = orig.parent
		ib.parentEntry = orig.parentEntry
		ib.addr = orig.addr
		ib.loadedAddress = orig.loadedAddress
		ib.loaded = orig.loaded
	}
}

// touchBlock captures blk's mutable state before a change modifies it.
func (fh *WritableFractalHeap) touchBlock(blk *WritableDirectBlock) {
	ch := fh.change
	if ch == nil || blk == nil {
		return
	}
	if _, ok := ch.blocks[blk]; ok {
		return
	}
	ch.blocks[blk] = &directBlockChange{
		objects:        slices.Clone(blk.Objects),
		free:           slices.Clone(blk.free),
		freeOffset:     blk.FreeOffset,
		addr:           blk.addr,
		loaded:         blk.loaded,
		heapHeaderAddr: blk.HeapHeaderAddress,
	}
}

// touchIndirect captures ib's entries and header before a change modifies
// them.
func (fh *WritableFractalHeap) touchIndirect(ib *WritableIndirectBlock) {
	ch := fh.change
	if ch == nil || ib == nil {
		return
	}
	if _, ok := ch.indirects[ib]; ok {
		return
	}
	ch.indirects[ib] = &indirectBlockChange{
		header:         ib.Header,
		childAddresses: slices.Clone(ib.ChildAddresses),
		children:       slices.Clone(ib.children),
		parent:         ib.parent,
		parentEntry:    ib.parentEntry,
		addr:           ib.addr,
		loadedAddress:  ib.loadedAddress,
		loaded:         ib.loaded,
	}
}
