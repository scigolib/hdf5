// Copyright (c) 2025 SciGo HDF5 Library Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be found in the LICENSE file.

package structures

import (
	"errors"
	"fmt"

	"github.com/scigolib/hdf5/internal/core"
)

// btChange is the in-memory snapshot BeginChange takes: the root pointer, the
// header and, for nodes whose file address a write plan assigns, the previous
// address. Mutation methods replace the tree with a structural copy before
// changing it (cloneForMutation), so the captured root stays intact.
type btChange struct {
	root   *bt2Node
	header BTreeV2Header
	nodes  map[*bt2Node]btNodeChange
}

type btNodeChange struct {
	addr      uint64
	addressed bool
}

// BeginChange snapshots the tree's in-memory state for a change that
// CommitChange keeps or RollbackChange undoes. Nested calls share the outer
// snapshot.
func (bt *WritableBTreeV2) BeginChange() {
	if bt.change != nil {
		return
	}
	bt.change = &btChange{root: bt.root, nodes: make(map[*bt2Node]btNodeChange)}
	if bt.header != nil {
		bt.change.header = *bt.header
	}
}

// CommitChange makes the changes since BeginChange permanent.
func (bt *WritableBTreeV2) CommitChange() {
	bt.change = nil
}

// RollbackChange restores the tree to the state BeginChange captured.
func (bt *WritableBTreeV2) RollbackChange() {
	ch := bt.change
	if ch == nil {
		return
	}
	bt.change = nil
	bt.root = ch.root
	if bt.header != nil {
		*bt.header = ch.header
	}
	for n, orig := range ch.nodes {
		n.addr = orig.addr
		n.addressed = orig.addressed
	}
}

// touchNode captures n's file address before a write plan assigns one.
func (bt *WritableBTreeV2) touchNode(n *bt2Node) {
	ch := bt.change
	if ch == nil || n == nil {
		return
	}
	if _, ok := ch.nodes[n]; !ok {
		ch.nodes[n] = btNodeChange{addr: n.addr, addressed: n.addressed}
	}
}

// cloneForMutation replaces the tree by a structural copy that shares record
// pointers, so the tree a snapshot holds stays unchanged; a mutator that
// changes a record replaces its pointer in the copy with a new record.
func (bt *WritableBTreeV2) cloneForMutation() {
	if bt.root != nil {
		bt.root = cloneBT2Node(bt.root)
	}
}

// replaceRecord swaps target for replacement in the tree; it reports whether
// target was found.
func replaceRecord(n *bt2Node, target, replacement *IndexRecord) bool {
	for i, r := range n.records {
		if r == target {
			n.records[i] = replacement
			return true
		}
	}
	for _, ch := range n.children {
		if replaceRecord(ch, target, replacement) {
			return true
		}
	}
	return false
}

// BTreeWritePlan is an allocated and encoded in-place rewrite of a loaded
// B-tree, ready to write. Write emits the new nodes, the existing nodes and
// the header last and commits the plan; Rollback releases the allocations
// and restores the tree when a plan is discarded before writing.
type BTreeWritePlan struct {
	bt       *WritableBTreeV2
	nodes    []*bt2Node
	images   [][]byte
	header   []byte
	commit   func()
	rollback func()
	release  func()
	done     bool
}

// Write writes every node image and then the B-tree header, and commits the
// plan's in-memory state.
func (p *BTreeWritePlan) Write(writer Writer) error {
	for i, n := range p.nodes {
		if err := writer.WriteAtAddress(p.images[i], n.addr); err != nil {
			return fmt.Errorf("failed to write B-tree node at 0x%X: %w", n.addr, err)
		}
	}
	if err := writer.WriteAtAddress(p.header, p.bt.loadedHeaderAddress); err != nil {
		return fmt.Errorf("failed to write header at 0x%X: %w", p.bt.loadedHeaderAddress, err)
	}
	p.done = true
	p.commit()
	return nil
}

// Rollback discards a plan that has not been written: its allocations are
// released and the tree returns to the state before PrepareWrite.
func (p *BTreeWritePlan) Rollback() {
	if p.done {
		return
	}
	p.done = true
	p.rollback()
	p.release()
}

// PrepareWrite validates the loaded tree, allocates the nodes created since
// the load and encodes every node and the header without writing a byte. A
// failure while preparing leaves the tree and the allocator as they were.
func (bt *WritableBTreeV2) PrepareWrite(allocator Allocator, sb *core.Superblock) (*BTreeWritePlan, error) {
	if allocator == nil || sb == nil {
		return nil, errors.New("writer, superblock, or allocator is nil")
	}
	if bt.loadedHeaderAddress == 0 {
		return nil, errors.New("cannot use WriteAt: B-tree not loaded from file (use WriteToFile for new B-trees)")
	}
	commit, rollback := bt.planSnapshot()
	pa := &planAllocator{Allocator: allocator}
	fail := func(err error) (*BTreeWritePlan, error) {
		rollback()
		pa.release()
		return nil, err
	}
	lay, err := bt.layout(int(sb.OffsetSize))
	if err != nil {
		return fail(fmt.Errorf("failed to compute B-tree node layout: %w", err))
	}
	bt.syncHeaderFromRoot()

	newNodes, existingNodes := bt2SplitUnaddressed(bt.root)
	for _, n := range newNodes {
		addr, aerr := pa.alloc(uint64(bt.nodeSize))
		if aerr != nil {
			return fail(fmt.Errorf("failed to allocate B-tree node: %w", aerr))
		}
		bt.touchNode(n)
		n.addr = addr
		n.addressed = true
	}
	if bt.root != nil {
		bt.header.RootNodeAddr = bt.root.addr
	}
	// Encode every node before the first write; new nodes go first, the
	// existing nodes after them, the header last.
	nodes := make([]*bt2Node, 0, len(newNodes)+len(existingNodes))
	nodes = append(nodes, newNodes...)
	nodes = append(nodes, existingNodes...)
	images, err := bt.encodeBT2Nodes(lay, sb, nodes)
	if err != nil {
		return fail(err)
	}
	headerData, err := bt.encodeHeader(sb)
	if err != nil {
		return fail(fmt.Errorf("failed to encode header: %w", err))
	}
	return &BTreeWritePlan{
		bt: bt, nodes: nodes, images: images, header: headerData,
		commit: commit, rollback: rollback, release: pa.release,
	}, nil
}

// planSnapshot snapshots the tree for a write plan unless an outer change
// already holds a snapshot.
func (bt *WritableBTreeV2) planSnapshot() (commit, rollback func()) {
	if bt.change != nil {
		return func() {}, func() {}
	}
	bt.BeginChange()
	ch := bt.change
	return func() {
			if bt.change == ch {
				bt.change = nil
			}
		}, func() {
			if bt.change == ch {
				bt.RollbackChange()
			}
		}
}
