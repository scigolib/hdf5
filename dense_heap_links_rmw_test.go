package hdf5

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/structures"
	"github.com/stretchr/testify/require"
)

const denseHeapGoCLinkFile = "testdata/dense_heap/go_links_241_c_appended.h5"

// denseGroupNames returns the names of the links directly below group path in
// file, sorted.
func denseGroupNames(t *testing.T, file, path string) []string {
	t.Helper()
	f, err := Open(file)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	var g *Group
	f.Walk(func(p string, obj Object) {
		if strings.TrimSuffix(p, "/") == path {
			g, _ = obj.(*Group)
		}
	})
	require.NotNilf(t, g, "group %s not found", path)
	children := g.Children()
	names := make([]string, len(children))
	for i, c := range children {
		names[i] = c.Name()
	}
	slices.Sort(names)
	return names
}

// TestDenseLinks_GoHeapGrownByCAppend adds links to the C-grown indirect
// heap of a Go-written dense group (241 hard links and one C link) whose
// link name index is a single leaf: the heap engine maintains an indirect
// root with several direct blocks while the link index stays single-leaf.
// All 262 links remain readable and h5dump lists them.
func TestDenseLinks_GoHeapGrownByCAppend(t *testing.T) {
	const existingGo, existingC, added = 241, 1, 20
	file := copyFixture(t, denseHeapGoCLinkFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	for i := 0; i < added; i++ {
		name := fmt.Sprintf("l_more_%03d", i)
		require.NoErrorf(t, fw.CreateHardLink("/g/"+name, "/x"), "append link %s", name)
	}
	require.NoError(t, fw.Close())

	names := denseGroupNames(t, file, "/g")
	require.Len(t, names, existingGo+existingC+added)
	want := make([]string, 0, len(names))
	for i := 0; i < existingGo; i++ {
		want = append(want, fmt.Sprintf("l%03d", i))
	}
	want = append(want, "l_extra_000")
	for i := 0; i < added; i++ {
		want = append(want, fmt.Sprintf("l_more_%03d", i))
	}
	slices.Sort(want)
	require.Equal(t, want, names)
	out := requireH5dumpClean(t, file)
	if out != "" {
		require.Equal(t, existingGo+existingC+added+1, strings.Count(out, `DATASET "`), "datasets listed by h5dump")
	}
}

// TestDenseLinks_DeleteSingleLeafIndirectHeap deletes one link from a
// single-leaf dense link name index whose heap has an indirect root: the
// object is freed in its heap block, the free-space manager is rewritten and
// h5dump still reads the group with every remaining link.
func TestDenseLinks_DeleteSingleLeafIndirectHeap(t *testing.T) {
	file := copyFixture(t, denseHeapGoCLinkFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	require.NoError(t, fw.Delete("/g/l000"))
	require.NoError(t, fw.Close())

	names := denseGroupNames(t, file, "/g")
	require.Len(t, names, 241, "242 links minus the deleted one")
	require.NotContains(t, names, "l000")
	require.Contains(t, names, "l_extra_000")
	out := requireH5dumpClean(t, file)
	if out != "" {
		require.Equal(t, 242, strings.Count(out, `DATASET "`), "datasets listed by h5dump: 241 links and /x")
	}
}

// TestDenseLinks_H5statNestedLinkHeapRoundTrip exercises the heap engine on
// the official h5stat_newgrat.h5 root group, whose dense link storage is a
// 16-row indirect heap with 89 direct blocks below child indirect blocks
// (the 35001-link name index is depth 3). The heap loads, adopts all 35001
// live IDs from the C-written free-space manager, takes a new object into a
// free extent of an existing block, is rewritten with fresh free-space
// metadata and reloads with every live ID intact.
func TestDenseLinks_H5statNestedLinkHeapRoundTrip(t *testing.T) {
	raw, err := os.ReadFile(newgratFile)
	require.NoError(t, err)
	f, err := Open(newgratFile)
	require.NoError(t, err)
	sb := f.Superblock()
	oh, err := core.ReadObjectHeader(f.Reader(), f.root.address, sb)
	require.NoError(t, err)
	var linfo *core.LinkInfoMessage
	for _, msg := range oh.Messages {
		if msg.Type == core.MsgLinkInfo {
			linfo, err = core.ParseLinkInfoMessage(msg.Data, sb)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, linfo)
	names := structures.NewWritableBTreeV2(512)
	require.NoError(t, names.LoadFromFile(f.Reader(), linfo.NameBTreeAddress, sb))
	records := names.GetRecords()
	require.Len(t, records, 35001)
	ids := make([][]byte, len(records))
	for i, rec := range records {
		ids[i] = slices.Clone(rec.HeapID[:7])
	}
	require.NoError(t, f.Close())

	heap := structures.NewLinkFractalHeap()
	require.NoError(t, heap.LoadFromFile(bytes.NewReader(raw), linfo.FractalHeapAddress, sb))
	_, err = heap.AdoptObjects(ids)
	require.NoError(t, err)
	require.Equal(t, uint16(16), heap.Header.CurrentNumRows)
	require.Equal(t, uint64(35001), heap.Header.NumManagedObjects)
	require.Len(t, heap.DirectBlocks, 89)
	require.NotNil(t, heap.RootIndirectBlock)

	// A one-byte object fits a free single section of an existing block.
	newID, err := heap.InsertObject([]byte{0x42})
	require.NoError(t, err)
	require.Len(t, newID, 7)

	writer := &memImageWriter{buf: slices.Clone(raw)}
	allocator := &memAddressAllocator{next: uint64(len(raw)) + 4096}
	require.NoError(t, heap.WriteAt(writer, allocator, sb))

	reloaded := structures.NewLinkFractalHeap()
	require.NoError(t, reloaded.LoadFromFile(bytes.NewReader(writer.buf), linfo.FractalHeapAddress, sb))
	_, err = reloaded.AdoptObjects(append(append([][]byte(nil), ids...), newID))
	require.NoError(t, err)
	got, err := reloaded.GetObject(newID)
	require.NoError(t, err)
	require.Equal(t, []byte{0x42}, got)
	require.Equal(t, uint64(35002), reloaded.Header.NumManagedObjects)
}

// TestDenseLinks_HeapFromCFileRoundTrip exercises the heap engine on the
// C-written dense link storage of c_links_50.h5 at the heap layer: 7-byte
// heap IDs, an indirect root with two direct blocks and a free-space manager.
// The heap takes a new managed object through the block iterator and is
// rewritten in place; h5dump still reads the group with all 50 links through
// the unchanged multi-level link name index (TASK-133 owns production
// multi-level link index modification).
func TestDenseLinks_HeapFromCFileRoundTrip(t *testing.T) {
	const fixture = "testdata/dense_heap/c_links_50.h5"
	f, err := Open(fixture)
	require.NoError(t, err)
	sb := f.Superblock()
	var g *Group
	f.Walk(func(p string, obj Object) {
		if strings.TrimSuffix(p, "/") == "/g" {
			g, _ = obj.(*Group)
		}
	})
	require.NotNil(t, g)
	oh, err := core.ReadObjectHeader(f.Reader(), g.address, sb)
	require.NoError(t, err)
	var linfo *core.LinkInfoMessage
	for _, msg := range oh.Messages {
		if msg.Type == core.MsgLinkInfo {
			linfo, err = core.ParseLinkInfoMessage(msg.Data, sb)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, linfo, "link info message of /g")

	names := structures.NewWritableBTreeV2(denseIndexNodeSize)
	require.NoError(t, names.LoadFromFile(f.Reader(), linfo.NameBTreeAddress, sb))
	records := names.GetRecords()
	require.Len(t, records, 50)

	heap := structures.NewLinkFractalHeap()
	require.NoError(t, heap.LoadFromFile(f.Reader(), linfo.FractalHeapAddress, sb))
	require.Equal(t, uint16(7), heap.Header.HeapIDLength)
	ids := make([][]byte, len(records))
	for i, rec := range records {
		ids[i] = slices.Clone(rec.HeapID[:7])
	}
	remap, err := heap.AdoptObjects(ids)
	require.NoError(t, err)
	require.Nil(t, remap, "a C heap keeps its heap IDs")

	idNew, err := heap.InsertObject(bytes.Repeat([]byte{0x5A}, 400))
	require.NoError(t, err)
	require.Len(t, idNew, 7)
	got, err := heap.GetObject(idNew)
	require.NoError(t, err)
	require.Len(t, got, 400)

	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	writer := &memImageWriter{buf: slices.Clone(raw)}
	require.NoError(t, heap.WriteAt(writer, &memAddressAllocator{next: uint64(len(raw)) + 4096}, sb))
	require.NoError(t, f.Close())

	outPath := filepath.Join(t.TempDir(), "c_links_heap.h5")
	require.NoError(t, os.WriteFile(outPath, writer.buf, 0o600))
	out := requireH5dumpClean(t, outPath)
	if out != "" {
		require.Equal(t, 51, strings.Count(out, `DATASET "`), "datasets listed by h5dump: /x and its 50 links")
	}
}

// denseLinkHeapWrites counts the heap plan writes of inserting a soft link
// named name with target targetPath into the dense link storage of groupPath,
// the same change a public CreateSoftLink makes.
func denseLinkHeapWrites(t *testing.T, file, groupPath, name, targetPath string) int {
	t.Helper()
	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	gAddr, ok := fw.linkMessageGroup(groupPath)
	require.True(t, ok, "%s is a link message group", groupPath)
	g, err := fw.loadLinkGroup(gAddr)
	require.NoError(t, err)
	st, err := fw.loadDenseLinkStorage(g.linfo)
	require.NoError(t, err)
	data, err := g.newLink(fw.file.sb, name, newLinkTarget{soft: targetPath})
	require.NoError(t, err)
	st.heap.BeginChange()
	st.names.BeginChange()
	require.NoError(t, st.insert(name, data))
	hp, err := st.heap.PrepareWrite(&failingPlanAllocator{nextAddr: 1 << 20}, fw.file.sb)
	require.NoError(t, err)
	counter := &countingWriter{}
	require.NoError(t, hp.Write(counter))
	require.Positive(t, counter.calls)
	st.heap.RollbackChange()
	st.names.RollbackChange()
	require.NoError(t, fw.Close())
	return counter.calls
}

// TestDenseLinks_PartialWriteInvalidatesWriter drives the dual fault through
// the public API: a one-byte free range seeded inside the old free-space
// manager header of the link heap makes the heap plan fail to release
// superseded blocks after publishing its header, and the wrapped plan writer
// fails the first name-index write. CreateSoftLink must return a
// *PartialWriteError carrying the cleanup failure; every later attribute or
// link mutation on the same FileWriter must be refused with that cause; Close
// must still succeed and release the file handles.
func TestDenseLinks_PartialWriteInvalidatesWriter(t *testing.T) {
	file := copyFixture(t, denseHeapGoCLinkFile)
	heapWrites := denseLinkHeapWrites(t, file, "/g", "l_new", "/x")

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	gAddr, ok := fw.linkMessageGroup("/g")
	require.True(t, ok)
	g, err := fw.loadLinkGroup(gAddr)
	require.NoError(t, err)
	st, err := fw.loadDenseLinkStorage(g.linfo)
	require.NoError(t, err)
	oldFSHeader := st.heap.Header.FreeSectionAddress
	require.NotEqual(t, undefinedAddress, oldFSHeader, "link heap has a free-space manager")
	require.NoError(t, fw.writer.Free(oldFSHeader, 1),
		"seed a one-byte free range inside the old free-space manager header")

	faultWriter := &failAtCallWriter{base: fw.writer, failAt: heapWrites + 1}
	fw.testPlanWriter = faultWriter
	err = fw.CreateSoftLink("/g/l_new", "/x")
	require.Error(t, err)
	var partial *structures.PartialWriteError
	require.ErrorAs(t, err, &partial)
	require.False(t, structures.IsPostCommitCleanup(err))
	require.ErrorIs(t, err, errInjectedDenseWrite)
	require.NotNil(t, partial.Cleanup)
	require.True(t, structures.IsPostCommitCleanup(partial.Cleanup))
	require.Contains(t, partial.Cleanup.Error(), "free superseded block")
	require.Equal(t, heapWrites+1, faultWriter.calls,
		"the heap plan was fully written before the name index failed on its first write")

	calls := faultWriter.calls
	refused := []struct {
		what string
		err  error
	}{
		{"create soft link", fw.CreateSoftLink("/g/l_after", "/x")},
		{"create hard link", fw.CreateHardLink("/g/l_hard", "/x")},
		{"delete link", fw.Delete("/g/l000")},
		{"write root attribute", fw.Root().WriteAttribute("after_partial", int32(1))},
		{"create group", func() error { _, e := fw.CreateGroup("/g2"); return e }()},
	}
	for _, r := range refused {
		require.ErrorContains(t, r.err, "earlier partial write", r.what)
		var cause *structures.PartialWriteError
		require.ErrorAs(t, r.err, &cause, "%s keeps the partial-write cause", r.what)
	}
	require.Equal(t, calls, faultWriter.calls, "refused mutations write nothing")

	fw.testPlanWriter = nil
	require.NoError(t, fw.Close())
	closed := file + ".closed"
	require.NoError(t, os.Rename(file, closed), "Close must release the file handles")
	require.NoError(t, os.Remove(closed))
}
