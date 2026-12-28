package hdf5

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Fixtures under testdata/dense_heap. c_attrs_60.h5 and c_links_50.h5 were
// written by HDF5 1.14.6 with depth-1 v2 B-trees and root indirect fractal
// heaps; go_attrs_300_c_appended.h5 was written by this library and then
// appended to by the C library, which grew its heap to an indirect root. See
// testdata/dense_heap/README.md.
const (
	denseHeapCFile      = "testdata/dense_heap/c_attrs_60.h5"
	denseHeapCOrderFile = "testdata/dense_heap/c_attrs_60_order.h5"
	denseHeapCLinkFile  = "testdata/dense_heap/c_links_50.h5"
	denseHeapGoCFile    = "testdata/dense_heap/go_attrs_300_c_appended.h5"
)

// cAttrValues returns the values of the 60 attributes of denseHeapCFile.
func cAttrValues() map[string]int32 {
	values := make(map[string]int32, 60)
	for i := 0; i < 60; i++ {
		values[fmt.Sprintf("c_attr_%03d", i)] = int32(1000 + i)
	}
	return values
}

// TestDenseAttributes_CFileIndirectHeapAppend appends one attribute to the
// C-written dense attribute storage whose name index is depth 1 and whose
// fractal heap has an indirect root; Go must rewrite the heap and every old
// and new attribute must read back and be listed by h5dump.
func TestDenseAttributes_CFileIndirectHeapAppend(t *testing.T) {
	file := copyFixture(t, denseHeapCFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	require.NoError(t, ds.WriteAttribute("zz_go_new", int32(42)))
	require.NoError(t, fw.Close())

	values := cAttrValues()
	values["zz_go_new"] = 42
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, file, values)
}

// TestDenseAttributes_CFileCreationOrderIndirectHeapAppend appends to a C
// dense attribute heap whose object tracks and indexes attribute creation
// order. Both indexes point at the same heap IDs, so the heap must count and
// place each live object once; the new attribute gets the next creation
// index and h5dump lists it in that order.
func TestDenseAttributes_CFileCreationOrderIndirectHeapAppend(t *testing.T) {
	file := copyFixture(t, denseHeapCOrderFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	require.NoError(t, ds.WriteAttribute("zz_go_new", int32(42)))
	require.NoError(t, fw.Close())

	values := cAttrValues()
	values["zz_go_new"] = 42
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, file, values)

	// h5dump lists indexed attributes in creation order: zz_go_new is last.
	out := requireH5dumpClean(t, file)
	if out != "" {
		require.Less(t, strings.Index(out, `ATTRIBUTE "c_attr_059"`), strings.Index(out, `ATTRIBUTE "zz_go_new"`),
			"h5dump creation order of the appended attribute")
	}
}

// TestDenseAttributes_CFileIndirectHeapGrow appends enough attributes to the
// C-written indirect heap to consume its free-space sections, allocate the
// unallocated row slot and then double the root indirect block. All 160
// attributes must read back and h5dump must list them.
func TestDenseAttributes_CFileIndirectHeapGrow(t *testing.T) {
	const extra = 100
	file := copyFixture(t, denseHeapCFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	for i := 0; i < extra; i++ {
		name := fmt.Sprintf("go_add_%03d", i)
		require.NoErrorf(t, ds.WriteAttribute(name, int32(2000+i)), "append attribute %s", name)
	}
	require.NoError(t, fw.Close())

	values := cAttrValues()
	for i := 0; i < extra; i++ {
		values[fmt.Sprintf("go_add_%03d", i)] = int32(2000 + i)
	}
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, file, values)
}

// TestDenseAttributes_CFileIndirectHeapModify overwrites one C attribute in
// place and rewrites another with a different value size (delete + insert in
// the heap), both on the indirect heap; every value must survive.
func TestDenseAttributes_CFileIndirectHeapModify(t *testing.T) {
	file := copyFixture(t, denseHeapCFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	require.NoError(t, ds.WriteAttribute("c_attr_000", int32(777)))
	require.NoError(t, ds.WriteAttribute("c_attr_001", "longer replacement value"))
	require.NoError(t, fw.Close())

	wantInt := cAttrValues()
	delete(wantInt, "c_attr_000")
	delete(wantInt, "c_attr_001")
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Len(t, attrs, len(wantInt)+2)
	for _, a := range attrs {
		v, err := a.ReadValue()
		require.NoErrorf(t, err, "read attribute %s", a.Name)
		switch a.Name {
		case "c_attr_000":
			require.Equal(t, int32(777), v)
		case "c_attr_001":
			require.Equal(t, "longer replacement value", v)
		default:
			want, ok := wantInt[a.Name]
			if !ok {
				require.Failf(t, "unexpected attribute", "%s", a.Name)
				continue
			}
			require.Equalf(t, want, v, "value of %s", a.Name)
		}
	}

	out := requireH5dumpClean(t, file)
	if out != "" {
		require.Equal(t, 60, strings.Count(out, "ATTRIBUTE \""), "attributes listed by h5dump")
		require.Contains(t, h5dumpAttrData(t, out, "c_attr_000"), "(0): 777")
		require.Contains(t, out, `ATTRIBUTE "c_attr_001"`)
	}
}

// TestDenseAttributes_GoHeapGrownByCAppend adds attributes to a heap that
// started as this library's single 64 KiB direct root block and was grown by
// the C library to an indirect root with two 64 KiB direct blocks. Go must
// find the attributes of both blocks, insert new ones and write the file so
// that every old and new value reads back and h5dump lists all of them.
func TestDenseAttributes_GoHeapGrownByCAppend(t *testing.T) {
	const added = 20
	file := copyFixture(t, denseHeapGoCFile)

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	for i := 0; i < added; i++ {
		require.NoErrorf(t, ds.WriteAttribute(fmt.Sprintf("go_more_%03d", i), int32(5000+i)),
			"append attribute %d", i)
	}
	require.NoError(t, fw.Close())

	values := make(map[string]int32, 300+1+added)
	for i := 0; i < 300; i++ {
		values[fmt.Sprintf("go_attr_%03d", i)] = int32(i)
	}
	values["c_extra_000"] = 1000
	for i := 0; i < added; i++ {
		values[fmt.Sprintf("go_more_%03d", i)] = int32(5000 + i)
	}
	f, err := Open(file)
	require.NoError(t, err)
	_, dset := groupAndDataset(f)
	require.NotNil(t, dset)
	attrs, err := dset.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInt32Attrs(t, attrs, values)
	requireH5dumpAttrs(t, file, values)
}
