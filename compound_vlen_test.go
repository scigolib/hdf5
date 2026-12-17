package hdf5

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReadCompound_VLenStringMember reads testdata/vlen_strings.h5
// /compound_with_vlen: { int32 id; vlen string name; float64 value }.
// The reference values are from h5dump 1.14.6 on the same file. Red before
// TASK-092: ReadCompound treated the record as a heap reference from byte 0,
// without skipping the leading 4-byte sequence length (H5Tvlen.c:717-731,
// H5Tvlen.c:823-844).
func TestReadCompound_VLenStringMember(t *testing.T) {
	_, ds := openDataset(t, "testdata/vlen_strings.h5", "/compound_with_vlen")

	rows, err := ds.ReadCompound()
	require.NoError(t, err)
	require.Len(t, rows, 5)

	want := []struct {
		id    int32
		name  string
		value float64
	}{
		{1, "Alice", 3.14},
		{2, "Bob", 2.71},
		{3, "Charlie Brown", 1.41},
		{4, "", 0},
		{5, "This is a very long string to test heap storage", 9.99},
	}
	for i, w := range want {
		require.Equal(t, w.id, rows[i]["id"], "row %d id", i)
		require.Equal(t, w.name, rows[i]["name"], "row %d name", i)
		require.InDelta(t, w.value, rows[i]["value"], 1e-9, "row %d value", i)
	}
}

// TestReadCompound_VLenStringMembersOfficialFile reads a C-written file from
// the official HDF5 test suite: two vlen string members, two fixed string
// members and arrays of both. Expected values are from h5dump 1.14.6.
func TestReadCompound_VLenStringMembersOfficialFile(t *testing.T) {
	_, ds := openDataset(t, "testdata/hdf5_official/h5diff_comp_vl_strs.h5", "/group/Compound_dset1")

	rows, err := ds.ReadCompound()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	row := rows[0]

	require.Equal(t, "Variable length string", row["VLEN_STR1"])
	require.Equal(t, "Variable length string", row["VLEN_STR2"])
	require.Equal(t, "Fixed length string", row["FIXLEN_STR1"])
	require.Equal(t, "Fixed length string", row["FIXLEN_STR2"])

	vlenArray := []interface{}{
		"1 - Variable length string Array",
		"2 - Testing variable length string array in compound type",
		"3 - Four score and seven\n years ago our forefathers brought forth on this continent a new nation,",
	}
	require.Equal(t, vlenArray, row["VLEN_STR_ARRAY1"])
	require.Equal(t, vlenArray, row["VLEN_STR_ARRAY2"])

	fixedArray := []interface{}{
		"1 - Fixed length string Array",
		"2 - Fixed length string Array",
		"3 - Fixed length string Array",
	}
	require.Equal(t, fixedArray, row["FIXLEN_STR_ARRAY1"])
	require.Equal(t, fixedArray, row["FIXLEN_STR_ARRAY2"])
}
