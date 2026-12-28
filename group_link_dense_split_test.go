package hdf5

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/stretchr/testify/require"
)

// TestDenseLinkStorage_RefusesNodeSplit: production dense link storage keeps
// its single-leaf link name index contract. A 4096-byte type-5 leaf holds 371
// records; inserting the 372nd link is refused with ErrNotSupported before
// the heap or the index changes.
func TestDenseLinkStorage_RefusesNodeSplit(t *testing.T) {
	sb := &core.Superblock{Version: 2, OffsetSize: 8, LengthSize: 8, Endianness: binary.LittleEndian}
	st, err := newDenseLinkStorage(sb)
	require.NoError(t, err)
	payload := []byte("dummy link message")
	const capacity = 371
	for i := 0; i < capacity; i++ {
		require.NoErrorf(t, st.insert(fmt.Sprintf("l%03d", i), payload), "link %d", i)
	}
	require.Len(t, st.names.GetRecords(), capacity)

	err = st.insert("overflow", payload)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotSupported)
	require.Contains(t, err.Error(), "node split")
	require.Len(t, st.names.GetRecords(), capacity, "index unchanged after refused insert")
	require.Zero(t, st.names.Depth(), "the link name index stays a single leaf")
}

// TestCreateDenseGroup_RefusesNodeSplit: creating a dense group with 372 links
// through the public API is refused with ErrNotSupported before anything is
// written; the file stays valid and the object is not linked.
func TestCreateDenseGroup_RefusesNodeSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense_links_split.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/target", Int32, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]int32{1}))

	links := make(map[string]string, 372)
	for i := 0; i < 372; i++ {
		links[fmt.Sprintf("l%03d", i)] = "/target"
	}
	err = fw.CreateDenseGroup("/g", links)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotSupported)
	require.Contains(t, err.Error(), "node split")
	require.NoError(t, fw.Close())

	f, err := Open(path)
	require.NoError(t, err)
	require.Nil(t, findDataset(f, "/g"), "the refused group is not linked")
	require.NotNil(t, findDataset(f, "/target"), "the file remains readable")
	require.NoError(t, f.Close())
	requireH5dumpClean(t, path)
}

// TestDenseLinkRMW_RefusesNodeSplit: an existing full single-leaf dense link
// index (371 links) refuses one more link through OpenForWrite with
// ErrNotSupported and leaves the file untouched.
func TestDenseLinkRMW_RefusesNodeSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dense_links_full.h5")
	fw, err := CreateForWrite(path, CreateTruncate)
	require.NoError(t, err)
	ds, err := fw.CreateDataset("/target", Int32, []uint64{1})
	require.NoError(t, err)
	require.NoError(t, ds.Write([]int32{1}))
	links := make(map[string]string, 371)
	for i := 0; i < 371; i++ {
		links[fmt.Sprintf("l%03d", i)] = "/target"
	}
	require.NoError(t, fw.CreateDenseGroup("/g", links))
	require.NoError(t, fw.Close())
	rawBefore, err := os.ReadFile(path)
	require.NoError(t, err)

	fw, err = OpenForWrite(path, OpenReadWrite)
	require.NoError(t, err)
	err = fw.CreateHardLink("/g/overflow", "/target")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotSupported)
	require.Contains(t, err.Error(), "node split")
	require.NoError(t, fw.Close())

	rawAfter, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, rawBefore, rawAfter, "file unchanged after refused link")
	requireH5dumpClean(t, path)
}
