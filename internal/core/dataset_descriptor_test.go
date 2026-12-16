package core

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"testing"

	"github.com/scigolib/hdf5/internal/utils"
	"github.com/stretchr/testify/require"
)

// Tests of the validated dataset descriptor (ADR-004 §1). Each validation rule
// cites the C check it mirrors; the error must wrap utils.ErrCorrupt so callers
// can tell damaged metadata from a refused read (utils.ErrLimit).

// newDatasetDescriptor validates hand-built messages and builds the
// descriptor of a dataset without a filter pipeline or external storage, so
// tests can exercise the validation without an object header.
func newDatasetDescriptor(
	r io.ReaderAt,
	sb *Superblock,
	datatype *DatatypeMessage,
	dataspace *DataspaceMessage,
	layout *DataLayoutMessage,
) (*DatasetDescriptor, error) {
	return buildDatasetDescriptor(r, sb, datatype, dataspace, layout, nil, nil)
}

func descTestSB() *Superblock {
	return &Superblock{OffsetSize: 8, LengthSize: 8, Endianness: binary.LittleEndian}
}

func float64Type() *DatatypeMessage {
	return &DatatypeMessage{Class: DatatypeFloat, Size: 8, ClassBitField: 0x20}
}

func simpleSpace(dims ...uint64) *DataspaceMessage {
	return &DataspaceMessage{Type: DataspaceSimple, Dimensions: dims}
}

func chunkedLayout(dims ...uint64) *DataLayoutMessage {
	return &DataLayoutMessage{Version: 3, Class: LayoutChunked, ChunkSize: dims, ChunkIndexType: ChunkIndexBTREE}
}

func TestDatasetDescriptor_RejectsZeroDatatypeSize(t *testing.T) {
	// H5Dcontig.c:388 / H5Dcompact.c:253: a zero-sized datatype is rejected.
	dt := &DatatypeMessage{Class: DatatypeFloat, Size: 0}
	layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: 0}

	_, err := newDatasetDescriptor(bytes.NewReader(make([]byte, 64)), descTestSB(), dt, simpleSpace(4), layout)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "datatype size is zero")
}

func TestDatasetDescriptor_RejectsDataspaceOverflow(t *testing.T) {
	// DataspaceMessage.TotalElements wraps silently; the descriptor must not.
	layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: 0}

	_, err := newDatasetDescriptor(bytes.NewReader(nil), descTestSB(), float64Type(),
		simpleSpace(1<<32, 1<<32), layout)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "element count overflows")
}

func TestDatasetDescriptor_RejectsStorageOverflow(t *testing.T) {
	// H5Dcontig.c:392-396: nelmts × dt_size overflow.
	layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: 0}

	_, err := newDatasetDescriptor(bytes.NewReader(nil), descTestSB(), float64Type(),
		simpleSpace(1<<61), layout)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "dataset size overflow")
}

func TestDatasetDescriptor_Contiguous(t *testing.T) {
	r := bytes.NewReader(make([]byte, 128))

	t.Run("inside the file", func(t *testing.T) {
		layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: 32, DataSize: 96}
		desc, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(12), layout)
		require.NoError(t, err)
		require.Equal(t, uint64(96), desc.StorageSize())
		require.Equal(t, uint64(12), desc.NumElements())
		require.Equal(t, uint64(8), desc.ElementSize())
		require.Nil(t, desc.ChunkDims())
	})

	t.Run("past the end of the file", func(t *testing.T) {
		// H5Dcontig.c:408-411.
		layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: 40, DataSize: 96}
		_, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(12), layout)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "read beyond end of file")
	})

	t.Run("unallocated storage", func(t *testing.T) {
		// H5Dcontig.c:399: the region is checked only for a defined address,
		// so the descriptor is valid. It reads as the fill value (H5Dio.c:239-279),
		// which nothing in the file bounds: the read limit refuses 8 TiB before
		// allocating. (It used to be refused as "not allocated".)
		layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: undefinedAddress, DataSize: 1 << 43}
		desc, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(1<<40), layout)
		require.NoError(t, err)
		require.False(t, desc.ContiguousAllocated())

		_, err = desc.ResultSize(desc.NumElements(), ResultFloat64, utils.DefaultReadLimit)
		require.ErrorIs(t, err, utils.ErrLimit)

		// Within the limit, the size is granted.
		size, err := desc.ResultSize(16, ResultFloat64, utils.DefaultReadLimit)
		require.NoError(t, err)
		require.Equal(t, 128, size)
	})
}

// TestDatasetDescriptor_ContiguousSizeMustMatch checks the stored contiguous
// storage size against nelmts × dt_size, the sanity check C applies when it
// copies a layout for version 3 or later (H5Olayout.c:1061-1066). FuzzOpenFile
// found an unallocated dataset whose layout stores 12 bytes while its dataspace
// claims millions of elements; it read as millions of fill values. Versions 1
// and 2 store no size and are computed from the dataspace by C.
func TestDatasetDescriptor_ContiguousSizeMustMatch(t *testing.T) {
	r := bytes.NewReader(make([]byte, 128))

	for _, tc := range []struct {
		name string
		ver  uint8
		addr uint64
		size uint64
		nel  uint64
		want error
	}{
		{"v3 exact", 3, 32, 96, 12, nil},
		{"v3 short", 3, 32, 88, 12, utils.ErrCorrupt},
		{"v3 long", 3, 32, 104, 12, utils.ErrCorrupt},
		{"v3 unallocated short", 3, undefinedAddress, 12, 12, utils.ErrCorrupt},
		{"v3 unallocated exact", 3, undefinedAddress, 96, 12, nil},
		{"v4 exact", 4, 32, 96, 12, nil},
		{"v4 short", 4, 32, 12, 12, utils.ErrCorrupt},
		{"v5 exact", 5, 32, 96, 12, nil},
		{"v5 short", 5, 32, 12, 12, utils.ErrCorrupt},
		// Versions 1 and 2 have no stored size (DataSize stays 0) and C
		// recomputes it from the dataspace.
		{"v1 unallocated computed", 1, undefinedAddress, 0, 12, nil},
		{"v2 unallocated computed", 2, undefinedAddress, 0, 12, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := &DataLayoutMessage{Version: tc.ver, Class: LayoutContiguous, DataAddress: tc.addr, DataSize: tc.size}
			_, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(tc.nel), layout)
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.want)
			require.Contains(t, err.Error(), "contiguous layout stores")
		})
	}
}

// TestDatasetDescriptor_ContiguousSizeCheckedWithEFL checks that the stored
// size rule also runs for an external file list layout, which takes the EFL
// init callback instead of validateContiguous (H5Dlayout.c:455-469): the EFL
// path must not skip the consistency check.
func TestDatasetDescriptor_ContiguousSizeCheckedWithEFL(t *testing.T) {
	r := bytes.NewReader(make([]byte, 128))
	efl := &ExternalFileList{Slots: []ExternalFileSlot{{Name: "a.bin", Size: 1 << 20}}}
	layout := &DataLayoutMessage{Version: 3, Class: LayoutContiguous, DataAddress: undefinedAddress, DataSize: 88}

	_, err := buildDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(12), layout, nil, efl)
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "contiguous layout stores")

	layout.DataSize = 96
	desc, err := buildDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(12), layout, nil, efl)
	require.NoError(t, err)
	require.NotNil(t, desc.ExternalFiles())
}

func TestDatasetDescriptor_CompactSizeMustMatch(t *testing.T) {
	// H5Dcompact.c:253-270: stored size must equal nelmts × dt_size exactly.
	for _, tc := range []struct {
		name   string
		stored int
		ok     bool
	}{
		{"exact", 32, true},
		{"short", 24, false},
		{"long", 40, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := &DataLayoutMessage{Version: 3, Class: LayoutCompact, CompactData: make([]byte, tc.stored)}
			_, err := newDatasetDescriptor(bytes.NewReader(nil), descTestSB(), float64Type(), simpleSpace(4), layout)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, utils.ErrCorrupt)
			require.Contains(t, err.Error(), "size of compact dataset's data buffer")
		})
	}
}

func TestDatasetDescriptor_Chunked(t *testing.T) {
	r := bytes.NewReader(nil)

	cases := []struct {
		name   string
		space  *DataspaceMessage
		layout *DataLayoutMessage
		want   string // Empty: valid.
	}{
		{"valid", simpleSpace(100, 200), chunkedLayout(10, 20, 8), ""},
		{"element size dimension mismatch", simpleSpace(12), chunkedLayout(4, 4), "does not match datatype description"},
		{"grid shorter than rank+1", simpleSpace(8, 8), chunkedLayout(4, 8), "needs 3"},
		{"grid longer than rank+1", simpleSpace(8), chunkedLayout(4, 4, 8), "needs 2"},
		{"zero chunk dimension", simpleSpace(8), chunkedLayout(0, 8), "chunk dimension 0 is zero"},
		{"scalar dataspace", &DataspaceMessage{Type: DataspaceScalar}, chunkedLayout(8), "simple dataspace"},
		{"over 4 GB with v1 B-tree", simpleSpace(1 << 40), chunkedLayout(1<<30, 8), "< 4GB with v1 b-tree"},
		{"chunk size product overflow", simpleSpace(8, 8), chunkedLayout(1<<40, 1<<40, 8), "chunk size overflows"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newDatasetDescriptor(r, descTestSB(), float64Type(), tc.space, tc.layout)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, utils.ErrCorrupt)
			require.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("over the ADR-003 chunk cap", func(t *testing.T) {
		// 2 GB chunk with a v2 B-tree index: C accepts it, the Go reader caps
		// whole-chunk allocations at utils.MaxChunkSize (documented deviation).
		layout := chunkedLayout(1<<28, 8)
		layout.Version = 4
		layout.ChunkIndexType = ChunkIndexBT2
		_, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(1<<30), layout)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "exceeds the maximum")
	})

	t.Run("chunk dims without element size", func(t *testing.T) {
		desc, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(100, 200), chunkedLayout(10, 20, 8))
		require.NoError(t, err)
		require.Equal(t, []uint64{10, 20}, desc.ChunkDims())
	})
}

func TestDatasetDescriptor_ResultSize(t *testing.T) {
	r := bytes.NewReader(nil)

	t.Run("chunked over the read limit wraps ErrLimit", func(t *testing.T) {
		// A sparse 8 MB chunked dataset in an empty file: legitimate, but more
		// than the 1 MB limit given here.
		desc, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(1<<20), chunkedLayout(1024, 8))
		require.NoError(t, err)

		_, err = desc.ResultSize(desc.NumElements(), 1, 1<<20)
		require.ErrorIs(t, err, utils.ErrLimit)
		require.NotErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "8388608 bytes")
		require.Contains(t, err.Error(), "read limit of 1048576 bytes")
		require.Contains(t, err.Error(), "SetReadLimit")

		size, err := desc.ResultSize(desc.NumElements(), 1, 8<<20)
		require.NoError(t, err)
		require.Equal(t, 8<<20, size)
	})

	t.Run("converted result counts against the limit", func(t *testing.T) {
		// 1 Mi uint8 values: 1 MiB raw, 8 MiB as []float64. The larger of the
		// two allocations is compared with the limit.
		u8 := &DatatypeMessage{Class: DatatypeFixed, Size: 1}
		desc, err := newDatasetDescriptor(r, descTestSB(), u8, simpleSpace(1<<20), chunkedLayout(4096, 1))
		require.NoError(t, err)

		_, err = desc.ResultSize(desc.NumElements(), ResultFloat64, 4<<20)
		require.ErrorIs(t, err, utils.ErrLimit)
		require.Contains(t, err.Error(), "needs 8388608 bytes")

		size, err := desc.ResultSize(desc.NumElements(), 1, 4<<20)
		require.NoError(t, err)
		require.Equal(t, 1<<20, size, "the returned size is the raw buffer")

		_, err = desc.ResultSize(desc.NumElements(), math.MaxUint64, math.MaxUint64-1)
		require.ErrorIs(t, err, utils.ErrLimit, "an overflowing converted size is over any limit")
	})

	t.Run("selection larger than the dataset", func(t *testing.T) {
		layout := &DataLayoutMessage{Version: 3, Class: LayoutCompact, CompactData: make([]byte, 32)}
		desc, err := newDatasetDescriptor(r, descTestSB(), float64Type(), simpleSpace(4), layout)
		require.NoError(t, err)

		_, err = desc.ResultSize(5, ResultFloat64, utils.DefaultReadLimit)
		require.Error(t, err)
		require.Contains(t, err.Error(), "exceeds the dataset's 4 elements")

		size, err := desc.ResultSize(4, ResultFloat64, 0) // The limit applies to chunked data only.
		require.NoError(t, err)
		require.Equal(t, 32, size)
	})
}

func TestNewDatasetDescriptor_Messages(t *testing.T) {
	sb := descTestSB()
	r := bytes.NewReader(make([]byte, 256))
	dtype := buildFloat64DatatypeMessage()
	layout := buildContiguousLayoutMessage(0, 32)

	t.Run("missing messages wrap ErrCorrupt", func(t *testing.T) {
		header := &ObjectHeader{Messages: []*HeaderMessage{{Type: MsgDatatype, Data: dtype}}}
		_, err := NewDatasetDescriptor(r, header, sb)
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "dataspace message not found")
	})

	t.Run("first message of a type wins", func(t *testing.T) {
		// H5O_msg_read returns the first message of the requested type.
		header := &ObjectHeader{Messages: []*HeaderMessage{
			{Type: MsgDatatype, Data: dtype},
			{Type: MsgDataspace, Data: buildDataspaceV1Message([]uint64{4})},
			{Type: MsgDataspace, Data: buildDataspaceV1Message([]uint64{1 << 30})},
			{Type: MsgDataLayout, Data: layout},
		}}
		desc, err := NewDatasetDescriptor(r, header, sb)
		require.NoError(t, err)
		require.Equal(t, []uint64{4}, desc.Dims())
	})

	t.Run("nil inputs", func(t *testing.T) {
		_, err := NewDatasetDescriptor(r, nil, sb)
		require.Error(t, err)
	})
}
