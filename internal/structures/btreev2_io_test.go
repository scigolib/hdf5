package structures

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/utils"
	"github.com/stretchr/testify/require"
)

// TestBTreeV2_DepthZeroGoldenBytes checks that a depth-0 tree is serialized
// exactly as before the split support: the leaf at the first allocated
// address, the header after it, records and addresses as H5B2cache.c writes
// them, lookup3 checksums and zero padding of the whole node.
func TestBTreeV2_DepthZeroGoldenBytes(t *testing.T) {
	sb := createTestSuperblock()
	bt := NewWritableBTreeV2(128)
	const (
		idBeta  = uint64(0x0102030405060708)
		idAlpha = uint64(0x1112131415161718)
	)
	require.NoError(t, bt.InsertRecord("beta", idBeta))
	require.NoError(t, bt.InsertRecord("alpha", idAlpha))

	type rec struct {
		hash uint32
		id   uint64
	}
	recs := []rec{{jenkinsHash("beta"), idBeta}, {jenkinsHash("alpha"), idAlpha}}
	if recs[1].hash < recs[0].hash {
		recs[0], recs[1] = recs[1], recs[0]
	}

	leaf := make([]byte, 128)
	copy(leaf, "BTLF")
	leaf[4] = 0 // version
	leaf[5] = BTreeV2TypeLinkNameIndex
	off := 6
	for _, r := range recs {
		binary.LittleEndian.PutUint32(leaf[off:], r.hash)
		var idBytes [8]byte
		binary.LittleEndian.PutUint64(idBytes[:], r.id)
		copy(leaf[off+4:], idBytes[:7])
		off += linkNameRecordSize
	}
	binary.LittleEndian.PutUint32(leaf[off:], core.JenkinsChecksum(leaf[:off]))
	// The bytes after the checksum stay zero.

	header := make([]byte, 38)
	copy(header, "BTHD")
	header[4] = 0
	header[5] = BTreeV2TypeLinkNameIndex
	binary.LittleEndian.PutUint32(header[6:], 128)
	binary.LittleEndian.PutUint16(header[10:], linkNameRecordSize)
	binary.LittleEndian.PutUint16(header[12:], 0) // depth
	header[14] = DefaultBTreeV2SplitPercent
	header[15] = DefaultBTreeV2MergePercent
	binary.LittleEndian.PutUint64(header[16:], 1000) // root at the first allocation
	binary.LittleEndian.PutUint16(header[24:], 2)
	binary.LittleEndian.PutUint64(header[26:], 2)
	binary.LittleEndian.PutUint32(header[34:], core.JenkinsChecksum(header[:34]))

	file := &growFile{}
	alloc := &countingAllocator{next: 1000}
	headerAddr, err := bt.WriteToFile(file, alloc, sb)
	require.NoError(t, err)
	require.Equal(t, uint64(1000+128), headerAddr, "leaf first, header after it")

	expected := make([]byte, 1000+128+38)
	copy(expected[1000:], leaf)
	copy(expected[1128:], header)
	require.Equal(t, expected, file.b, "depth-0 image byte for byte")
}

// partialWriter records every WriteAtAddress attempt (1-based) and fails the
// attempt selected by failAt without writing it.
type partialWriter struct {
	file     *growFile
	attempts []uint64
	failAt   int
}

func (w *partialWriter) WriteAtAddress(data []byte, addr uint64) error {
	w.attempts = append(w.attempts, addr)
	if w.failAt > 0 && len(w.attempts) == w.failAt {
		return fmt.Errorf("injected write failure on attempt %d", len(w.attempts))
	}
	return w.file.WriteAtAddress(data, addr)
}

// injectAllocator hands out consecutive addresses and fails the call
// selected by failAt.
type injectAllocator struct {
	next   uint64
	calls  int
	failAt int
}

func (a *injectAllocator) Allocate(size uint64) (uint64, error) {
	a.calls++
	if a.failAt > 0 && a.calls == a.failAt {
		return 0, fmt.Errorf("injected allocation failure on call %d", a.calls)
	}
	addr := a.next
	a.next += size
	return addr, nil
}

// setupLoadedDepthOneTree writes a 10-record type-5 tree (nodeSize 128) to a
// file, loads it and inserts one record so that the root splits into a new
// internal root and a new right leaf, while the old leaf stays at its file
// address: two new nodes and one existing node.
func setupLoadedDepthOneTree(t *testing.T) (*growFile, uint64, *WritableBTreeV2, *core.Superblock) {
	t.Helper()
	sb := createTestSuperblock()
	bt := NewWritableBTreeV2(128)
	for i := 0; i < 10; i++ {
		require.NoError(t, bt.InsertRecord(fmt.Sprintf("fill_%02d", i), uint64(i+1)))
	}
	file := &growFile{}
	headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)

	loaded := NewWritableBTreeV2(128)
	require.NoError(t, loaded.LoadFromFile(file, headerAddr, sb))
	require.NoError(t, loaded.InsertRecord("trigger", 0x99))
	require.Equal(t, uint16(1), loaded.header.Depth)
	return file, headerAddr, loaded, sb
}

func countNodesByAddress(root *bt2Node) (newNodes, existingNodes int) {
	for _, n := range bt2NodesPostOrder(root) {
		if n.addressed {
			existingNodes++
		} else {
			newNodes++
		}
	}
	return newNodes, existingNodes
}

// TestBTreeV2_WriteAt_FailureInjection checks that WriteAt allocates and
// encodes every node before the first write, writes new nodes before
// existing nodes and the header last, and that allocation, encoding and
// write failures at any stage never publish a new header.
func TestBTreeV2_WriteAt_FailureInjection(t *testing.T) {
	t.Run("allocation failures leave the file untouched", func(t *testing.T) {
		for _, failAt := range []int{1, 2} {
			file, headerAddr, loaded, sb := setupLoadedDepthOneTree(t)
			newN, existingN := countNodesByAddress(loaded.root)
			require.Equal(t, 2, newN)
			require.Equal(t, 1, existingN)
			before := slices.Clone(file.b)
			work := &growFile{b: slices.Clone(before)}
			w := &partialWriter{file: work}
			alloc := &injectAllocator{next: uint64(len(before)) + 64, failAt: failAt}

			err := loaded.WriteAt(w, alloc, sb)
			require.Error(t, err)
			require.Contains(t, err.Error(), "allocate")
			require.Empty(t, w.attempts, "no bytes written before every node is allocated")
			require.Equal(t, before, work.b, "file untouched")
			_ = headerAddr
		}
	})

	t.Run("encoding failures leave the file untouched", func(t *testing.T) {
		file, _, loaded, sb := setupLoadedDepthOneTree(t)
		loaded.root.children = loaded.root.children[:1] // internal node with one child for one record
		before := slices.Clone(file.b)
		work := &growFile{b: slices.Clone(before)}
		w := &partialWriter{file: work}
		alloc := &injectAllocator{next: uint64(len(before)) + 64}

		err := loaded.WriteAt(w, alloc, sb)
		require.Error(t, err)
		require.Contains(t, err.Error(), "children")
		require.Empty(t, w.attempts, "no bytes written before every node is encoded")
		require.Equal(t, before, work.b)
	})

	for _, failAt := range []int{1, 2, 3, 4} {
		t.Run(fmt.Sprintf("write failure on attempt %d", failAt), func(t *testing.T) {
			file, headerAddr, loaded, sb := setupLoadedDepthOneTree(t)
			before := slices.Clone(file.b)
			headerBefore := slices.Clone(before[headerAddr : headerAddr+38])
			work := &growFile{b: slices.Clone(before)}
			w := &partialWriter{file: work, failAt: failAt}
			alloc := &injectAllocator{next: uint64(len(before)) + 64}

			err := loaded.WriteAt(w, alloc, sb)
			require.Error(t, err)
			require.Contains(t, err.Error(), "write")
			require.Len(t, w.attempts, failAt)
			if failAt == 4 {
				require.Equal(t, headerAddr, w.attempts[failAt-1], "the header is attempted last")
			}
			for _, a := range w.attempts {
				if failAt < 4 {
					require.NotEqual(t, headerAddr, a, "header attempted before the nodes succeeded")
				}
			}
			require.Equal(t, headerBefore, work.b[headerAddr:headerAddr+38],
				"header bytes unchanged after the failure")
		})
	}

	t.Run("successful write orders new nodes, existing nodes, header", func(t *testing.T) {
		file, headerAddr, loaded, sb := setupLoadedDepthOneTree(t)
		before := slices.Clone(file.b)
		oldLeafAddr := uint64(0)
		for _, n := range bt2NodesPostOrder(loaded.root) {
			if n.addressed {
				oldLeafAddr = n.addr
			}
		}
		work := &growFile{b: slices.Clone(before)}
		w := &partialWriter{file: work}
		alloc := &injectAllocator{next: uint64(len(before)) + 64}

		require.NoError(t, loaded.WriteAt(w, alloc, sb))
		require.Len(t, w.attempts, 4, "two new nodes, one existing node, header")
		require.GreaterOrEqual(t, w.attempts[0], uint64(len(before)))
		require.GreaterOrEqual(t, w.attempts[1], uint64(len(before)))
		require.Equal(t, oldLeafAddr, w.attempts[2], "existing leaf rewritten at its address")
		require.Equal(t, headerAddr, w.attempts[3], "header last")

		tr := decodeBT2TestTree(t, work.b, headerAddr)
		require.Equal(t, 1, tr.depth)
		require.Equal(t, uint64(11), tr.totalNrec)
		reloaded := NewWritableBTreeV2(128)
		require.NoError(t, reloaded.LoadFromFile(work, headerAddr, sb))
		require.Len(t, reloaded.GetRecords(), 11)
	})
}

// TestBTreeV2_InsertIntoFullMiddleRetries drives H5B2__insert_internal
// through its retry path: the full middle child is redistributed with its
// siblings (redistribute3), the inserted key then belongs to the right child
// which redistribution3 filled, so the key is located again, redistribute2
// fills the middle child, the key is located again, and retries exhausted the
// middle child is split (split1) and the key is located once more before it
// lands in a leaf.
func TestBTreeV2_InsertIntoFullMiddleRetries(t *testing.T) {
	bt := NewAttributeCreationOrderIndex(128)
	mkLeaf := func(keys ...uint32) *bt2Node {
		n := &bt2Node{depth: 0}
		for _, k := range keys {
			n.records = append(n.records, &IndexRecord{CreationOrder: k, HeapID: [8]byte{byte(k)}})
		}
		return n
	}
	rec := func(k uint32) *IndexRecord {
		return &IndexRecord{CreationOrder: k, HeapID: [8]byte{byte(k)}}
	}
	c0 := mkLeaf(0, 1, 2, 3, 4, 5, 6, 7)
	c1 := mkLeaf(20, 21, 22, 23, 24, 25, 26, 27, 28)
	c2 := mkLeaf(50, 51, 52, 53, 54, 55, 56, 57)
	bt.root = &bt2Node{
		depth:    1,
		records:  []*IndexRecord{rec(10), rec(40)},
		children: []*bt2Node{c0, c1, c2},
	}
	bt.syncHeaderFromRoot()
	require.Equal(t, uint64(27), bt.header.TotalRecords)
	checkBT2TreeInvariants(t, bt)

	require.NoError(t, bt.InsertCreationOrderRecord([8]byte{0xee}, 0, 39))
	require.Equal(t, uint64(28), bt.header.TotalRecords)
	require.Equal(t, uint16(1), bt.header.Depth)
	checkBT2TreeInvariants(t, bt)
	found := false
	for _, r := range bt.GetRecords() {
		if r.CreationOrder == 39 && r.HeapID[0] == 0xee {
			found = true
		}
	}
	require.True(t, found, "inserted record present")
	// The retries changed the shape: root now has 3 records and 4 children.
	require.Len(t, bt.root.records, 3)
	require.Len(t, bt.root.children, 4)
}

// fixRawHeaderChecksum recomputes the header checksum at headerAddr in raw.
func fixRawHeaderChecksum(raw []byte, headerAddr uint64) {
	off := headerAddr + 34
	binary.LittleEndian.PutUint32(raw[off:], core.JenkinsChecksum(raw[headerAddr:off]))
}

// fixRawNodeChecksum recomputes the checksum at the end of the used bytes of
// a node whose record count and depth are known.
func fixRawNodeChecksum(raw []byte, addr uint64, used int) {
	off := addr + uint64(used) - 4
	binary.LittleEndian.PutUint32(raw[off:], core.JenkinsChecksum(raw[addr:off]))
}

// TestBTreeV2_LoadCorruptRejected loads damaged images of a valid depth-1
// tree: every damage must be classified as utils.ErrCorrupt (no panic, no
// acceptance).
func TestBTreeV2_LoadCorruptRejected(t *testing.T) {
	sb := createTestSuperblock()
	bt := NewWritableBTreeV2(128)
	insertLinks(t, bt, 0, 12)
	require.Equal(t, uint16(1), bt.header.Depth)
	file := &growFile{}
	headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
	require.NoError(t, err)
	raw := slices.Clone(file.b)

	rootAddr := binary.LittleEndian.Uint64(raw[headerAddr+16:])
	require.Equal(t, "BTIN", string(raw[rootAddr:rootAddr+4]))
	rootNrec := int(binary.LittleEndian.Uint16(raw[headerAddr+24:]))
	ptrSize := 8 + 1 // leaf capacity 10 fits one byte of count; 8-byte addresses
	rootUsed := 6 + rootNrec*linkNameRecordSize + (rootNrec+1)*ptrSize + 4
	ptr0 := rootAddr + uint64(6+rootNrec*linkNameRecordSize)
	leafAddr := binary.LittleEndian.Uint64(raw[ptr0:])
	leafNrec := int(raw[ptr0+8])
	leafUsed := 6 + leafNrec*linkNameRecordSize + 4
	require.Equal(t, "BTLF", string(raw[leafAddr:leafAddr+4]))

	load := func(data []byte) error {
		return NewWritableBTreeV2(128).LoadFromFile(bytes.NewReader(data), headerAddr, sb)
	}
	checkCorrupt := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		require.ErrorIs(t, err, utils.ErrCorrupt)
	}

	t.Run("truncated header", func(t *testing.T) {
		checkCorrupt(t, load(raw[:headerAddr+10]))
	})
	t.Run("truncated last byte of file", func(t *testing.T) {
		checkCorrupt(t, load(raw[:len(raw)-1]))
	})
	t.Run("truncated leaf node", func(t *testing.T) {
		checkCorrupt(t, load(raw[:leafAddr+64]))
	})
	t.Run("header total records mismatch", func(t *testing.T) {
		bad := slices.Clone(raw)
		bad[headerAddr+26]++ // total records + 1
		fixRawHeaderChecksum(bad, headerAddr)
		checkCorrupt(t, load(bad))
	})
	t.Run("node cycle", func(t *testing.T) {
		bad := slices.Clone(raw)
		binary.LittleEndian.PutUint64(bad[ptr0:], rootAddr) // child 0 points at the root
		fixRawNodeChecksum(bad, rootAddr, rootUsed)
		err := load(bad)
		checkCorrupt(t, err)
		require.Contains(t, err.Error(), "reached twice")
	})
	t.Run("child record count mismatch", func(t *testing.T) {
		bad := slices.Clone(raw)
		bad[ptr0+8]++ // child 0 claims one more record
		fixRawNodeChecksum(bad, rootAddr, rootUsed)
		checkCorrupt(t, load(bad))
	})
	t.Run("leaf type mismatch", func(t *testing.T) {
		bad := slices.Clone(raw)
		bad[leafAddr+5] = BTreeV2TypeAttrNameIndex
		fixRawNodeChecksum(bad, leafAddr, leafUsed)
		checkCorrupt(t, load(bad))
	})
	t.Run("node size cap", func(t *testing.T) {
		bad := slices.Clone(raw)
		binary.LittleEndian.PutUint32(bad[headerAddr+6:], 1<<24) // 16 MiB node
		fixRawHeaderChecksum(bad, headerAddr)
		checkCorrupt(t, load(bad))
	})
	t.Run("nonzero tail accepted", func(t *testing.T) {
		good := slices.Clone(raw)
		// C leaves the bytes past the used span zero on write, but the
		// loader validates only the used span, as the reader does.
		good[rootAddr+128-1] = 0xaa
		good[leafAddr+128-1] = 0xbb
		loaded := NewWritableBTreeV2(128)
		require.NoError(t, loaded.LoadFromFile(bytes.NewReader(good), headerAddr, sb))
		require.Len(t, loaded.GetRecords(), 12)
	})
}

// TestBTreeV2_DeletionGuards checks that every deletion and rebalancing entry
// point refuses a depth>0 tree with utils.ErrNotSupported before changing
// anything: records, header counts, node addresses and the file image stay as
// they were.
func TestBTreeV2_DeletionGuards(t *testing.T) {
	sb := createTestSuperblock()

	t.Run("name index", func(t *testing.T) {
		bt := NewWritableBTreeV2(128)
		insertLinks(t, bt, 0, 12)
		require.Equal(t, uint16(1), bt.header.Depth)
		file := &growFile{}
		headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
		require.NoError(t, err)
		rawBefore := slices.Clone(file.b)

		loaded := NewWritableBTreeV2(128)
		require.NoError(t, loaded.LoadFromFile(file, headerAddr, sb))
		before := loaded.GetRecords()
		beforeHeader := *loaded.header

		check := func(t *testing.T, err error) {
			t.Helper()
			require.Error(t, err)
			require.ErrorIs(t, err, utils.ErrNotSupported)
		}
		check(t, loaded.DeleteRecordWithRebalancing("link_0003"))
		check(t, loaded.DeleteRecord("link_0003"))
		loaded.EnableLazyRebalancing(DefaultLazyConfig())
		check(t, loaded.DeleteRecordLazy("link_0003"))
		check(t, loaded.BatchRebalance())
		check(t, loaded.ForceBatchRebalance())
		check(t, loaded.EnableIncrementalRebalancing(DefaultIncrementalConfig()))
		check(t, loaded.RebalanceAll())

		require.Equal(t, before, loaded.GetRecords(), "records unchanged")
		require.Equal(t, beforeHeader, *loaded.header, "header unchanged")
		require.Equal(t, rawBefore, file.b, "file untouched")
	})

	t.Run("creation order index", func(t *testing.T) {
		bt := NewAttributeCreationOrderIndex(128)
		for i := 0; bt.header.Depth == 0; i++ {
			require.Less(t, i, 100)
			require.NoError(t, bt.InsertCreationOrderRecord([8]byte{byte(i)}, 0, uint32(i)))
		}
		file := &growFile{}
		headerAddr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, sb)
		require.NoError(t, err)
		rawBefore := slices.Clone(file.b)

		loaded := NewAttributeCreationOrderIndex(128)
		require.NoError(t, loaded.LoadFromFile(file, headerAddr, sb))
		before := loaded.GetRecords()
		beforeHeader := *loaded.header
		err = loaded.DeleteCreationOrderRecord(3)
		require.Error(t, err)
		require.ErrorIs(t, err, utils.ErrNotSupported)
		require.Equal(t, before, loaded.GetRecords())
		require.Equal(t, beforeHeader, *loaded.header)
		require.Equal(t, rawBefore, file.b)
	})
}
