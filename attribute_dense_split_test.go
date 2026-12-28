package hdf5

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/structures"
	"github.com/stretchr/testify/require"
)

// denseAttrCount is the attribute count of the issue #113 regression tests: it
// crosses the 240-record capacity of a 4096-byte attribute name index leaf
// ((4096 - 10) / 17 = 240), so the writer must split the leaf and grow the
// B-tree instead of failing with "b-tree node is full".
const denseAttrCount = 300

// attrHolder is the attribute-writing surface of groups and datasets.
type attrHolder interface {
	WriteAttribute(name string, value interface{}) error
}

// writeStringAttrs writes count attributes named attr_000.. to w, the value
// of attr_i being "value i" (the values of the issue #113 report).
func writeStringAttrs(t *testing.T, what string, w attrHolder, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("attr_%03d", i)
		err := w.WriteAttribute(name, fmt.Sprintf("value %d", i))
		require.NoErrorf(t, err, "%s: write attribute %d of %d (%s)", what, i+1, count, name)
	}
}

// requireStringAttrs requires that attrs holds every attr_i of count written by
// writeStringAttrs, with the matching value.
func requireStringAttrs(t *testing.T, what string, attrs []*core.Attribute, count int) {
	t.Helper()
	require.Lenf(t, attrs, count, "%s: attribute count", what)
	byName := make(map[string]*core.Attribute, len(attrs))
	for _, a := range attrs {
		byName[a.Name] = a
	}
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("attr_%03d", i)
		a, ok := byName[name]
		if !ok {
			require.Failf(t, "missing attribute", "%s: attribute %s not found", what, name)
			continue
		}
		v, err := a.ReadValue()
		require.NoErrorf(t, err, "%s: read attribute %s", what, name)
		require.Equalf(t, fmt.Sprintf("value %d", i), v, "%s: value of %s", what, name)
	}
}

// groupAndDataset returns the group /g and the dataset /d of the files these
// tests write; either is nil when absent or of the other kind.
func groupAndDataset(f *File) (*Group, *Dataset) {
	var g *Group
	var d *Dataset
	f.Walk(func(p string, obj Object) {
		switch o := obj.(type) {
		case *Group:
			if strings.TrimSuffix(p, "/") == "/g" {
				g = o
			}
		case *Dataset:
			if p == "/d" {
				d = o
			}
		}
	})
	return g, d
}

// requireNameIndexRootInternal checks the B-tree header of the attribute
// name index of /d: its depth is 1 and its root node is an internal node
// ("BTIN"). It parses the file bytes directly (H5B2cache.c
// H5B2__cache_hdr_serialize).
func requireNameIndexRootInternal(t *testing.T, file string) {
	t.Helper()
	const wantDepth uint16 = 1
	f, err := Open(file)
	require.NoError(t, err)
	ds := findDataset(f, "/d")
	require.NotNil(t, ds)
	oh, err := core.ReadObjectHeader(f.Reader(), ds.Address(), f.Superblock())
	require.NoError(t, err)
	require.NoError(t, f.Close())

	msg := attributeInfoMessage(oh)
	require.NotNil(t, msg, "attribute info message")
	ainfo, err := core.ParseAttributeInfoMessage(msg.Data, f.Superblock())
	require.NoError(t, err)

	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	hdr := raw[ainfo.BTreeNameIndexAddr:]
	require.Equal(t, "BTHD", string(hdr[:4]), "B-tree header signature")
	require.Equal(t, wantDepth, binary.LittleEndian.Uint16(hdr[12:]), "B-tree depth")
	rootAddr := binary.LittleEndian.Uint64(hdr[16:24])
	root := raw[rootAddr:]
	require.Equal(t, "BTIN", string(root[:4]), "root node signature at depth %d", wantDepth)
}

// TestWriteAttribute_DenseSplit_GroupRootDataset is the issue #113 regression
// test: writing more than 240 attributes to a group, the root group and a
// dataset must split the dense attribute name index and grow the B-tree to
// depth 1 instead of failing with ErrBTreeNodeFull. The file must read back
// with every attribute and value, and h5dump must list all of them.
func TestWriteAttribute_DenseSplit_GroupRootDataset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense_overflow.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	g, err := fw.CreateGroup("/g")
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/d", Float64, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]float64{1}))

	writeStringAttrs(t, "group /g", g, denseAttrCount)
	writeStringAttrs(t, "root group", fw.Root(), denseAttrCount)
	writeStringAttrs(t, "dataset /d", ds, denseAttrCount)
	require.NoError(t, fw.Close())

	f, err := Open(path)
	require.NoError(t, err)
	rootAttrs, err := f.Root().Attributes()
	require.NoError(t, err)
	grp, dset := groupAndDataset(f)
	require.NotNil(t, grp, "group /g")
	require.NotNil(t, dset, "dataset /d")
	grpAttrs, err := grp.Attributes()
	require.NoError(t, err)
	dsAttrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())

	requireStringAttrs(t, "root group", rootAttrs, denseAttrCount)
	requireStringAttrs(t, "group /g", grpAttrs, denseAttrCount)
	requireStringAttrs(t, "dataset /d", dsAttrs, denseAttrCount)

	requireNameIndexRootInternal(t, path)

	h5dump, err := exec.LookPath("h5dump")
	if err != nil {
		t.Log("h5dump not in PATH: C check skipped")
		return
	}
	out, runErr := runH5Err(h5dump, "--enable-error-stack", path)
	require.NoError(t, runErr, "h5dump:\n%s", out)
	require.NotContains(t, out, "error")
	require.Equal(t, 3*denseAttrCount, strings.Count(out, "ATTRIBUTE \"attr_"),
		"attributes listed by h5dump")
	require.GreaterOrEqual(t, strings.Count(out, `"value 0"`), 3, "first attribute value on every object")
	require.GreaterOrEqual(t, strings.Count(out, `"value 299"`), 3, "last attribute value on every object")
}

// TestWriteAttribute_DenseSplit_ReopenRMW writes a full single-leaf attribute
// name index (240 attributes), closes the file, reopens it for update and adds
// 60 more attributes. The loaded single-leaf tree must split through the
// read-modify-write path, allocating the new nodes, and the result must read
// back whole.
func TestWriteAttribute_DenseSplit_ReopenRMW(t *testing.T) {
	const initial = 240
	path := filepath.Join(t.TempDir(), "dense_rmw_split.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/d", Int32, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]int32{1}))
	for i := 0; i < initial; i++ {
		require.NoErrorf(t, ds.WriteAttribute(fmt.Sprintf("attr_%03d", i), int32(i)),
			"initial attribute %d", i)
	}
	require.NoError(t, fw.Close())

	fw, err = OpenForWrite(path, OpenReadWrite)
	require.NoError(t, err)
	ds, err = fw.OpenDataset("/d")
	require.NoError(t, err)
	for i := initial; i < denseAttrCount; i++ {
		require.NoErrorf(t, ds.WriteAttribute(fmt.Sprintf("attr_%03d", i), int32(i)),
			"reopened attribute %d", i)
	}
	require.NoError(t, fw.Close())

	requireNameIndexRootInternal(t, path)

	f, err := Open(path)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())

	values := make(map[string]int32, denseAttrCount)
	for i := 0; i < denseAttrCount; i++ {
		values[fmt.Sprintf("attr_%03d", i)] = int32(i)
	}
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, path, values)
}

// requireInt32Attrs requires that attrs holds exactly values and that every
// attribute reads back as its int32 value.
func requireInt32Attrs(t *testing.T, attrs []*core.Attribute, values map[string]int32) {
	t.Helper()
	const what = "dataset /d"
	require.Lenf(t, attrs, len(values), "%s: attribute count", what)
	for _, a := range attrs {
		want, ok := values[a.Name]
		if !ok {
			require.Failf(t, "unexpected attribute", "%s: unexpected attribute %q", what, a.Name)
			continue
		}
		v, err := a.ReadValue()
		require.NoErrorf(t, err, "%s: read %s", what, a.Name)
		require.Equalf(t, want, v, "%s: value of %s", what, a.Name)
	}
}

// requireCreationOrderIndexRoots checks that the name index and the creation
// order index of /d are both depth-1 trees rooted at an internal node.
func requireCreationOrderIndexRoots(t *testing.T, file string) {
	t.Helper()
	f, err := Open(file)
	require.NoError(t, err)
	ds := findDataset(f, "/d")
	require.NotNil(t, ds)
	oh, err := core.ReadObjectHeader(f.Reader(), ds.Address(), f.Superblock())
	require.NoError(t, err)
	msg := attributeInfoMessage(oh)
	require.NotNil(t, msg, "attribute info message")
	ainfo, err := core.ParseAttributeInfoMessage(msg.Data, f.Superblock())
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NotZero(t, ainfo.Flags&ainfoIndexCorder, "creation order not indexed")

	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	for _, idx := range []struct {
		name string
		addr uint64
	}{
		{"name index", ainfo.BTreeNameIndexAddr},
		{"creation order index", ainfo.BTreeOrderIndexAddr},
	} {
		hdr := raw[idx.addr:]
		require.Equal(t, "BTHD", string(hdr[:4]), "%s header signature", idx.name)
		require.Equal(t, uint16(1), binary.LittleEndian.Uint16(hdr[12:]), "%s depth", idx.name)
		rootAddr := binary.LittleEndian.Uint64(hdr[16:24])
		require.Equal(t, "BTIN", string(raw[rootAddr:rootAddr+4]), "%s root signature", idx.name)
	}
}

// TestDenseAttributes_CreationOrderIndexSplit adds enough attributes to an
// object with indexed attribute creation order to split both 512-byte index
// trees: the type 8 name index (29 records per leaf) and the type 9 creation
// order index (38 records per leaf). Every write after the split reloads and
// rewrites the multi-level trees, and h5dump must list the attributes in
// creation order with the right values.
func TestDenseAttributes_CreationOrderIndexSplit(t *testing.T) {
	const extra = 100
	names := []string{"n00", "n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "n10", "n11"}
	file := writeDenseAttrFile(t, SuperblockV2, names)
	indexCreationOrder(t, file, names)

	order := append([]string(nil), names...)
	values := denseAttrValues(names)
	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	for i := 0; i < extra; i++ {
		name := fmt.Sprintf("extra_%03d", i)
		v := int32(1000 + i)
		require.NoErrorf(t, ds.WriteAttribute(name, v), "extra attribute %d (%s)", i, name)
		order = append(order, name)
		values[name] = v
	}
	require.NoError(t, fw.Close())

	// Both the name index and the creation order index have depth 1 now.
	requireCreationOrderIndexRoots(t, file)

	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)

	requireCreationOrder(t, file, "-d", "/d", order, values)
}

// TestWriteAttribute_DenseSplit_ReopenAfterDepthLoad closes and reopens the
// file twice after the tree already has depth 1: every later attribute is
// inserted into a loaded multi-level tree and written back with new nodes
// allocated at the file end.
func TestWriteAttribute_DenseSplit_ReopenAfterDepthLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense_reopen_depth1.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/d", Int32, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]int32{1}))
	for i := 0; i < denseAttrCount; i++ {
		require.NoErrorf(t, ds.WriteAttribute(fmt.Sprintf("attr_%03d", i), int32(i)), "initial %d", i)
	}
	require.NoError(t, fw.Close())
	requireNameIndexRootInternal(t, path)

	values := make(map[string]int32, denseAttrCount+50)
	for i := 0; i < denseAttrCount; i++ {
		values[fmt.Sprintf("attr_%03d", i)] = int32(i)
	}
	total := denseAttrCount
	for round := 0; round < 2; round++ {
		fw, err = OpenForWrite(path, OpenReadWrite)
		require.NoError(t, err)
		ds, err = fw.OpenDataset("/d")
		require.NoError(t, err)
		for i := 0; i < 25; i++ {
			name := fmt.Sprintf("round_%d_%02d", round, i)
			v := int32(1000 + round*100 + i)
			require.NoErrorf(t, ds.WriteAttribute(name, v), "round %d attr %d", round, i)
			values[name] = v
			total++
		}
		require.NoError(t, fw.Close())
		requireNameIndexRootInternal(t, path)
	}

	f, err := Open(path)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Len(t, attrs, total)
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, path, values)
}

// TestDenseAttributes_IndexedCreationOrderSplit4096 writes 240 attributes
// (a full 4096-byte type-8 leaf), rebuilds both indexes as 4096-byte trees
// of an object that tracks and indexes creation order, then adds 80 more:
// the name index splits at the 241st attribute and the creation order index
// at the 315th, with each later write loading and rewriting the multi-level
// trees. h5dump must list the attributes in exact creation order.
func TestDenseAttributes_IndexedCreationOrderSplit4096(t *testing.T) {
	const initial = 240
	const extra = 80
	names := make([]string, initial)
	for i := range names {
		names[i] = fmt.Sprintf("init_%03d", i)
	}
	file := writeDenseAttrFile(t, SuperblockV2, names)
	indexCreationOrderWithNodeSize(t, file, names, 4096)

	order := append([]string(nil), names...)
	values := denseAttrValues(names)
	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	for i := 0; i < extra; i++ {
		name := fmt.Sprintf("extra_%03d", i)
		v := int32(5000 + i)
		require.NoErrorf(t, ds.WriteAttribute(name, v), "extra %d", i)
		order = append(order, name)
		values[name] = v
	}
	require.NoError(t, fw.Close())

	requireCreationOrderIndexRoots(t, file)
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)
	requireCreationOrder(t, file, "-d", "/d", order, values)
}

// TestDeleteAttribute_DenseMultiLevelRefused: deleting an attribute from a
// multi-level dense index is refused with ErrNotSupported before anything is
// written; the file stays untouched and all attributes remain.
func TestDeleteAttribute_DenseMultiLevelRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense_delete_depth1.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/d", Int32, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]int32{1}))
	for i := 0; i < denseAttrCount; i++ {
		require.NoErrorf(t, ds.WriteAttribute(fmt.Sprintf("attr_%03d", i), int32(i)), "attribute %d", i)
	}
	require.NoError(t, fw.Close())
	requireNameIndexRootInternal(t, path)
	rawBefore, err := os.ReadFile(path)
	require.NoError(t, err)

	fw, err = OpenForWrite(path, OpenReadWrite)
	require.NoError(t, err)
	ds, err = fw.OpenDataset("/d")
	require.NoError(t, err)
	err = ds.DeleteAttribute("attr_000")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotSupported, "deleting from a multi-level index")
	require.NoError(t, fw.Close())

	rawAfter, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, rawBefore, rawAfter, "file unchanged after the refused delete")

	f, err := Open(path)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	values := make(map[string]int32, denseAttrCount)
	for i := 0; i < denseAttrCount; i++ {
		values[fmt.Sprintf("attr_%03d", i)] = int32(i)
	}
	requireInt32Attrs(t, attrs, values)
}

// TestDenseAttributes_CFixtureMultiLevelTreeAppend loads the depth-1,
// 512-byte attribute name index that the C library wrote into the official
// h5stat_newgrat.h5 file, appends a record to the B-tree in memory, writes
// the tree to a new image and validates it with the core reader. The C file's
// fractal heap has an indirect root, which the writable heap does not modify
// yet, so this checks the B-tree loader/writer on a real C-shaped tree.
func TestDenseAttributes_CFixtureMultiLevelTreeAppend(t *testing.T) {
	f, err := Open(newgratFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	ds, ok := findDatasetByName(f, "DATASET_NAME")
	require.True(t, ok)
	sb := f.Superblock()
	oh, err := core.ReadObjectHeader(f.Reader(), ds.Address(), sb)
	require.NoError(t, err)
	msg := attributeInfoMessage(oh)
	require.NotNil(t, msg)
	ainfo, err := core.ParseAttributeInfoMessage(msg.Data, sb)
	require.NoError(t, err)

	names := structures.NewAttributeNameIndex(512)
	require.NoError(t, names.LoadFromFile(f.Reader(), ainfo.BTreeNameIndexAddr, sb))
	require.Len(t, names.GetRecords(), 100, "C-written depth-1 attribute name index")
	require.NoError(t, names.InsertNameRecord("zz_go_appended", [8]byte{1, 2, 3}, 0, 65535))
	require.Len(t, names.GetRecords(), 101)

	mem := &memImageWriter{}
	addr, err := names.WriteToFile(mem, &memAddressAllocator{next: 4096}, sb)
	require.NoError(t, err)
	tree, err := core.ReadBT2Tree(bytes.NewReader(mem.buf), sb, addr, structures.BTreeV2TypeAttrNameIndex)
	require.NoError(t, err)
	require.Equal(t, uint64(101), tree.TotalRecords)
	require.GreaterOrEqual(t, tree.Depth, uint16(1))
}

// TestDenseAttributes_CFileMultiLevelHeapAppend: the C-written depth-1
// attribute name index and indirect-root fractal heap of h5stat_newgrat.h5
// (/DATASET_NAME, 100 attributes ATTR1..ATTR100 in a heap of 1024-byte
// blocks) take a new attribute through OpenForWrite; every old attribute
// survives, the new one reads back and h5dump lists all 101.
func TestDenseAttributes_CFileMultiLevelHeapAppend(t *testing.T) {
	file := copyFixture(t, newgratFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/DATASET_NAME")
	require.NoError(t, err)
	require.NoError(t, ds.WriteAttribute("zz_go_new", int32(1)))
	require.NoError(t, fw.Close())

	f, err := Open(file)
	require.NoError(t, err)
	dsRead, ok := findDatasetByName(f, "DATASET_NAME")
	require.True(t, ok)
	attrs, err := dsRead.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Len(t, attrs, 101)
	names := make(map[string]bool, len(attrs))
	var newValue any
	for _, a := range attrs {
		names[a.Name] = true
		if a.Name == "zz_go_new" {
			newValue, err = a.ReadValue()
			require.NoError(t, err)
		}
	}
	require.Equal(t, int32(1), newValue, "value of the appended attribute")
	for i := 1; i <= 100; i++ {
		require.Truef(t, names[fmt.Sprintf("ATTR%d", i)], "attribute ATTR%d of the C file", i)
	}

	h5dump, err := exec.LookPath("h5dump")
	if err != nil {
		t.Log("h5dump not in PATH: C check skipped")
		return
	}
	out, runErr := runH5Err(h5dump, "-d", "/DATASET_NAME", file)
	require.NoError(t, runErr, "h5dump:\n%s", out)
	require.NotContains(t, out, "error")
	require.Equal(t, 100, strings.Count(out, "ATTRIBUTE \"ATTR"), "C lists the original attributes")
	require.Contains(t, h5dumpAttrData(t, out, "zz_go_new"), "(0): 1")
	require.Equal(t, 101, strings.Count(out, "ATTRIBUTE \""), "attributes listed by h5dump")
}

// memImageWriter is an in-memory Writer for the structures package.
type memImageWriter struct{ buf []byte }

func (w *memImageWriter) WriteAtAddress(data []byte, addr uint64) error {
	end := int(addr) + len(data)
	if end > len(w.buf) {
		w.buf = append(w.buf, make([]byte, end-len(w.buf))...)
	}
	copy(w.buf[addr:], data)
	return nil
}

type memAddressAllocator struct{ next uint64 }

func (a *memAddressAllocator) Allocate(size uint64) (uint64, error) {
	addr := a.next
	a.next += size
	return addr, nil
}
