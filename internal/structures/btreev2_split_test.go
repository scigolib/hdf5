package structures

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/stretchr/testify/require"
)

// bt2TestTree is an independent decoder of the v2 B-tree image our writer
// produces (H5B2cache.c: header, internal and leaf serialization; H5B2hdr.c:
// per-depth node information). It checks checksums, record counts, child
// pointers and the zero padding of every node, and returns the records in
// key order.
type bt2TestTree struct {
	raw        []byte
	typ        uint8
	nodeSize   uint64
	recSize    uint64
	depth      int
	rootAddr   uint64
	rootNrec   uint64
	totalNrec  uint64
	split      uint8
	merge      uint8
	maxNrec    []uint64
	cumMaxNrec []uint64
	cumSize    []int
	maxSize    int
	offSize    int
	visited    map[uint64]bool
	records    [][]byte
}

func limitEncBytes(v uint64) int {
	if v == 0 {
		return 1
	}
	n := 0
	for v > 0 {
		n++
		v >>= 8
	}
	return n
}

// readVarLE decodes a variable-width little-endian unsigned integer
// (UINT64ENCODE_VAR, H5encode.h).
func readVarLE(b []byte, size int) uint64 {
	var v uint64
	for i := size - 1; i >= 0; i-- {
		v = v<<8 | uint64(b[i])
	}
	return v
}

func decodeBT2TestTree(t *testing.T, raw []byte, addr uint64) *bt2TestTree {
	t.Helper()
	return decodeBT2TestTreeWidth(t, raw, addr, 8, 8)
}

// decodeBT2TestTreeWidth decodes a tree written for the given superblock
// offset and length sizes (little-endian).
func decodeBT2TestTreeWidth(t *testing.T, raw []byte, addr uint64, offSize, lenSize int) *bt2TestTree {
	t.Helper()
	hdr := raw[addr:]
	require.Equal(t, "BTHD", string(hdr[:4]), "header signature")
	require.Equal(t, uint8(0), hdr[4], "header version")
	hdrLen := 4 + 1 + 1 + 4 + 2 + 2 + 1 + 1 + offSize + 2 + lenSize
	require.GreaterOrEqual(t, len(hdr), hdrLen+4, "header holds the checksum")
	require.Equal(t, core.JenkinsChecksum(hdr[:hdrLen]), binary.LittleEndian.Uint32(hdr[hdrLen:]), "header checksum")

	rootOff := 16
	totalOff := rootOff + offSize + 2
	tr := &bt2TestTree{
		raw:       raw,
		typ:       hdr[5],
		nodeSize:  uint64(binary.LittleEndian.Uint32(hdr[6:])),
		recSize:   uint64(binary.LittleEndian.Uint16(hdr[10:])),
		depth:     int(binary.LittleEndian.Uint16(hdr[12:])),
		split:     hdr[14],
		merge:     hdr[15],
		rootAddr:  readVarLE(hdr[rootOff:rootOff+offSize], offSize),
		rootNrec:  uint64(binary.LittleEndian.Uint16(hdr[rootOff+offSize:])),
		totalNrec: readVarLE(hdr[totalOff:totalOff+lenSize], lenSize),
		offSize:   offSize,
		visited:   map[uint64]bool{},
	}
	require.Greater(t, tr.nodeSize, 10+tr.recSize, "node size holds at least one record")
	require.LessOrEqual(t, tr.nodeSize, uint64(maxBTreeV2NodeSize), "node size cap")

	leafMax := (tr.nodeSize - 10) / tr.recSize
	tr.maxSize = limitEncBytes(leafMax)
	require.LessOrEqual(t, tr.maxSize, 2, "record count field width")
	tr.maxNrec = []uint64{leafMax}
	tr.cumMaxNrec = []uint64{leafMax}
	tr.cumSize = []int{0}
	for d := 1; d <= tr.depth; d++ {
		ptr := uint64(offSize + tr.maxSize)
		if d > 1 {
			ptr += uint64(tr.cumSize[d-1])
		}
		require.Greater(t, tr.nodeSize, 10+ptr, "node holds a pointer at depth %d", d)
		maxN := (tr.nodeSize - (10 + ptr)) / (tr.recSize + ptr)
		require.NotZero(t, maxN, "node holds a record at depth %d", d)
		tr.maxNrec = append(tr.maxNrec, maxN)
		cum := (maxN+1)*tr.cumMaxNrec[d-1] + maxN
		tr.cumMaxNrec = append(tr.cumMaxNrec, cum)
		tr.cumSize = append(tr.cumSize, limitEncBytes(cum))
	}

	if tr.rootAddr == ^uint64(0) {
		require.Zero(t, tr.totalNrec, "empty tree has no records")
		return tr
	}
	require.LessOrEqual(t, tr.rootNrec, tr.maxNrec[tr.depth], "root record count")
	got := tr.walkNode(t, tr.rootAddr, tr.depth, tr.rootNrec)
	require.Equal(t, tr.totalNrec, got, "records walked equal header total")
	return tr
}

func (tr *bt2TestTree) walkNode(t *testing.T, addr uint64, depth int, nrec uint64) uint64 {
	t.Helper()
	require.Falsef(t, tr.visited[addr], "node at 0x%X reached twice", addr)
	tr.visited[addr] = true
	require.LessOrEqual(t, addr+tr.nodeSize, uint64(len(tr.raw)), "node 0x%X lies in the file", addr)

	buf := tr.raw[addr : addr+tr.nodeSize]
	wantSig := "BTLF"
	if depth > 0 {
		wantSig = "BTIN"
	}
	require.Equal(t, wantSig, string(buf[:4]), "node signature at 0x%X", addr)
	require.Equal(t, byte(0), buf[4], "node version")
	require.Equal(t, tr.typ, buf[5], "node type")

	var ptrSize uint64
	if depth > 0 {
		ptrSize = uint64(tr.offSize + tr.maxSize)
		if depth > 1 {
			ptrSize += uint64(tr.cumSize[depth-1])
		}
	}
	used := uint64(6) + nrec*tr.recSize + 4
	if depth > 0 {
		used += (nrec + 1) * ptrSize
	}
	require.LessOrEqualf(t, used, tr.nodeSize, "used bytes of node 0x%X fit the node", addr)
	require.Equalf(t, core.JenkinsChecksum(buf[:used-4]), binary.LittleEndian.Uint32(buf[used-4:used]),
		"node checksum at 0x%X", addr)
	for i := used; i < tr.nodeSize; i++ {
		require.Equalf(t, byte(0), buf[i], "node 0x%X byte %d past the checksum is zero", addr, i)
	}

	recs := buf[6 : 6+nrec*tr.recSize]
	if depth == 0 {
		for i := uint64(0); i < nrec; i++ {
			tr.records = append(tr.records, recs[i*tr.recSize:(i+1)*tr.recSize])
		}
		return nrec
	}

	ptrs := buf[6+nrec*tr.recSize : used-4]
	total := nrec
	for i := uint64(0); i <= nrec; i++ {
		p := ptrs[i*ptrSize:]
		childAddr := readVarLE(p[:tr.offSize], tr.offSize)
		childNrec := readVarLE(p[tr.offSize:tr.offSize+tr.maxSize], tr.maxSize)
		childAll := childNrec
		if depth > 1 {
			childAll = readVarLE(p[tr.offSize+tr.maxSize:], tr.cumSize[depth-1])
		}
		require.NotEqual(t, ^uint64(0), childAddr, "child %d address defined", i)
		require.NotZero(t, childAddr, "child %d of node 0x%X has a non-zero address", i, addr)
		require.NotZero(t, childNrec, "child %d of node 0x%X is not empty", i, addr)
		require.LessOrEqual(t, childNrec, tr.maxNrec[depth-1], "child %d record count", i)
		got := tr.walkNode(t, childAddr, depth-1, childNrec)
		require.Equalf(t, childAll, got, "child %d total records stored in pointer of node 0x%X", i, addr)
		total += got
		if i < nrec {
			tr.records = append(tr.records, recs[i*tr.recSize:(i+1)*tr.recSize])
		}
	}
	return total
}

// requireBT2Hashes checks the decoded tree records are type 5 link-name
// records in ascending hash order and match want.
func requireBT2Hashes(t *testing.T, tr *bt2TestTree, want []uint32) {
	t.Helper()
	require.Len(t, tr.records, len(want), "record count")
	for i, rec := range tr.records {
		require.Len(t, rec, int(tr.recSize))
		got := binary.LittleEndian.Uint32(rec[:4])
		require.Equalf(t, want[i], got, "record %d hash", i)
	}
}

// insertLinks inserts n uniquely named link records with heap IDs i+1.
func insertLinks(t *testing.T, bt *WritableBTreeV2, from, count int) []uint32 {
	t.Helper()
	hashes := make([]uint32, 0, count)
	for i := from; i < from+count; i++ {
		name := fmt.Sprintf("link_%04d", i)
		require.NoErrorf(t, bt.InsertRecord(name, uint64(i+1)), "insert %s", name)
		hashes = append(hashes, jenkinsHash(name))
	}
	return hashes
}

// sortedUniqueHashes returns a sorted copy of hashes and requires no
// duplicates (a test name collision would make the order assertion ambiguous).
func sortedUniqueHashes(t *testing.T, hashes []uint32) []uint32 {
	t.Helper()
	out := slices.Clone(hashes)
	slices.Sort(out)
	for i := 1; i < len(out); i++ {
		require.NotEqual(t, out[i-1], out[i], "test names must not collide in hash")
	}
	return out
}

// TestBTreeV2_SplitGrowsTree: inserting one record past the capacity of a
// small leaf (nodeSize 128, 10 type-5 records) splits the root leaf and
// raises the tree to depth 1 instead of failing with ErrBTreeNodeFull, and
// the serialized tree is a valid depth-1 v2 B-tree (BTIN root, two BTLF
// leaves) that loads back whole.
func TestBTreeV2_SplitGrowsTree(t *testing.T) {
	const nodeSize = 128
	bt := NewWritableBTreeV2(nodeSize)
	maxLeaf := bt.calculateMaxRecords()
	require.Equal(t, 10, maxLeaf, "type 5 leaf capacity of a 128-byte node")

	hashes := insertLinks(t, bt, 0, maxLeaf)
	require.Equal(t, uint16(0), bt.header.Depth, "depth stays 0 at capacity")
	require.Equal(t, uint16(maxLeaf), bt.header.NumRecordsRoot)
	require.Equal(t, uint64(maxLeaf), bt.header.TotalRecords)

	hashes = append(hashes, insertLinks(t, bt, maxLeaf, 1)...)
	require.Equal(t, uint16(1), bt.header.Depth, "inserting past a full root splits it")
	require.Equal(t, uint64(maxLeaf+1), bt.header.TotalRecords)
	require.Equal(t, 1, int(bt.header.NumRecordsRoot), "new root holds the promoted record")
	require.Len(t, bt.GetRecords(), maxLeaf+1)
	wantOrder := sortedUniqueHashes(t, hashes)

	// Write and verify the serialized tree independently.
	file := &growFile{}
	alloc := &countingAllocator{next: 256}
	gotHeader, err := bt.WriteToFile(file, alloc, createTestSuperblock())
	require.NoError(t, err)
	tr := decodeBT2TestTree(t, file.b, gotHeader)
	require.Equal(t, BTreeV2TypeLinkNameIndex, tr.typ)
	require.Equal(t, 1, tr.depth)
	require.Equal(t, uint64(maxLeaf+1), tr.totalNrec)
	requireBT2Hashes(t, tr, wantOrder)

	// Load it back with the production loader.
	loaded := NewWritableBTreeV2(nodeSize)
	require.NoError(t, loaded.LoadFromFile(file, gotHeader, createTestSuperblock()))
	require.Equal(t, uint16(1), loaded.header.Depth)
	require.Equal(t, uint64(maxLeaf+1), loaded.header.TotalRecords)
	require.Len(t, loaded.GetRecords(), maxLeaf+1)
	for i := range loaded.GetRecords() {
		require.Equal(t, wantOrder[i], loaded.GetRecords()[i].NameHash, "loaded record %d", i)
	}

	// Appending after a load keeps the tree valid.
	more := insertLinks(t, loaded, maxLeaf+1, 25)
	tr2 := loadAndDecode(t, loaded, nodeSize)
	require.Equal(t, uint64(maxLeaf+26), tr2.totalNrec)
	require.GreaterOrEqual(t, tr2.depth, 1)
	requireBT2Hashes(t, tr2, sortedUniqueHashes(t, append(hashes, more...)))
}

// loadAndDecode writes bt to an in-memory file, loads it again with a fresh
// tree and verifies the decoded image matches, returning the decoded tree of
// the written buffer.
func loadAndDecode(t *testing.T, bt *WritableBTreeV2, nodeSize uint32) *bt2TestTree {
	t.Helper()
	file := &growFile{}
	addr, err := bt.WriteToFile(file, &countingAllocator{next: 256}, createTestSuperblock())
	require.NoError(t, err)
	tr := decodeBT2TestTree(t, file.b, addr)

	loaded := NewWritableBTreeV2(nodeSize)
	require.NoError(t, loaded.LoadFromFile(file, addr, createTestSuperblock()))
	require.Equal(t, uint64(len(loaded.GetRecords())), loaded.header.TotalRecords)
	require.Equal(t, uint16(tr.depth), loaded.header.Depth)
	return tr
}

// TestBTreeV2_SplitDepthTwo: with 128-byte nodes, the root is split for the
// first time when its leaf fills (11 records) and again when the depth-1
// root fills; the tree then reaches depth 2. Ten further records keep the
// depth-2 tree, which must be built, serialized and loaded back with every
// count and checksum right.
func TestBTreeV2_SplitDepthTwo(t *testing.T) {
	const nodeSize = 128
	bt := NewWritableBTreeV2(nodeSize)
	var hashes []uint32
	for i := 0; bt.header.Depth < 2; i++ {
		require.Lessf(t, i, 400, "depth 2 not reached after %d records", i)
		hashes = append(hashes, insertLinks(t, bt, i, 1)...)
	}
	atDepthTwo := len(hashes)
	for i := 0; i < 10; i++ {
		require.Equalf(t, uint16(2), bt.header.Depth, "depth changed before adding record %d", atDepthTwo+i)
		hashes = append(hashes, insertLinks(t, bt, atDepthTwo+i, 1)...)
	}
	count := len(hashes)

	require.Equal(t, uint16(2), bt.header.Depth, "tree stays at depth 2")
	require.Equal(t, uint64(count), bt.header.TotalRecords)
	require.Len(t, bt.GetRecords(), count)
	for i := 1; i < len(bt.GetRecords()); i++ {
		require.LessOrEqual(t, bt.GetRecords()[i-1].NameHash, bt.GetRecords()[i].NameHash, "flat view sorted")
	}

	tr := loadAndDecode(t, bt, nodeSize)
	require.Equal(t, 2, tr.depth)
	require.Equal(t, uint64(count), tr.totalNrec)
	requireBT2Hashes(t, tr, sortedUniqueHashes(t, hashes))
}
