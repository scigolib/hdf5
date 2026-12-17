package core

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/scigolib/hdf5/internal/utils"
	"github.com/stretchr/testify/require"
)

// vlenStringHeap builds a file image holding one global heap collection at
// heapAddr with object index 1 whose data is payload. offsetSize selects the
// 8-byte (4.0+ files) or 4-byte global heap layout.
func vlenStringHeap(offsetSize int, heapAddr uint64, payload []byte) []byte {
	const objIndex = 1
	buf := make([]byte, 0x400)
	gcol := buf[heapAddr:]
	copy(gcol[0:4], "GCOL")
	gcol[4] = 1

	objOffset := 16
	dataOffset := objOffset + 8 + offsetSize
	if offsetSize == 8 {
		binary.LittleEndian.PutUint64(gcol[8:16], 0x200)
	} else {
		binary.LittleEndian.PutUint32(gcol[8:12], 0x200)
	}
	binary.LittleEndian.PutUint16(gcol[objOffset:objOffset+2], objIndex)
	binary.LittleEndian.PutUint16(gcol[objOffset+2:objOffset+4], 0)
	if offsetSize == 8 {
		binary.LittleEndian.PutUint64(gcol[objOffset+8:objOffset+16], uint64(len(payload)))
	} else {
		binary.LittleEndian.PutUint32(gcol[objOffset+8:objOffset+12], uint32(len(payload)))
	}
	copy(gcol[dataOffset:], payload)
	return buf
}

// vlenStringRecord encodes the on-disk vlen string record: 4-byte LE length,
// then the heap address (offsetSize bytes) and 4-byte object index. C:
// H5T__vlen_disk_getlen (H5Tvlen.c:717-731) reads the length, and
// H5T__vlen_disk_read (H5Tvlen.c:823-844) skips the same 4 bytes before the
// blob ID; H5VL__native_blob_get (H5VLnative_blob.c:112-121) requires the
// heap object size to equal seq_len * base_size.
func vlenStringRecord(offsetSize int, length uint32, heapAddr uint64, objIndex uint32) []byte {
	data := make([]byte, 4+offsetSize+4)
	binary.LittleEndian.PutUint32(data[0:4], length)
	if offsetSize == 8 {
		binary.LittleEndian.PutUint64(data[4:12], heapAddr)
	} else {
		binary.LittleEndian.PutUint32(data[4:8], uint32(heapAddr))
	}
	binary.LittleEndian.PutUint32(data[4+offsetSize:], objIndex)
	return data
}

func newTestHeapReader(r []byte, offsetSize int) *heapReader {
	sb := &Superblock{OffsetSize: uint8(offsetSize), LengthSize: uint8(offsetSize), Endianness: binary.LittleEndian}
	return newHeapReader(bytes.NewReader(r), sb, utils.DefaultReadLimit)
}

// TestHeapReaderReadString_VLenRecords covers valid 8- and 4-byte-offset
// vlen strings, an empty-but-present heap object (length 0, non-zero heap
// address as h5py writes an empty string) and a null reference (address 0).
func TestHeapReaderReadString_VLenRecords(t *testing.T) {
	t.Parallel()

	t.Run("8-byte offsets", func(t *testing.T) {
		t.Parallel()
		const heapAddr = uint64(0x100)
		img := vlenStringHeap(8, heapAddr, []byte("Alice"))
		got, err := newTestHeapReader(img, 8).readString(vlenStringRecord(8, 5, heapAddr, 1))
		require.NoError(t, err)
		require.Equal(t, "Alice", got)
	})

	t.Run("4-byte offsets", func(t *testing.T) {
		t.Parallel()
		const heapAddr = uint64(0x40)
		img := vlenStringHeap(4, heapAddr, []byte("Bob"))
		got, err := newTestHeapReader(img, 4).readString(vlenStringRecord(4, 3, heapAddr, 1))
		require.NoError(t, err)
		require.Equal(t, "Bob", got)
	})

	t.Run("empty heap object", func(t *testing.T) {
		t.Parallel()
		const heapAddr = uint64(0x100)
		img := vlenStringHeap(8, heapAddr, nil)
		got, err := newTestHeapReader(img, 8).readString(vlenStringRecord(8, 0, heapAddr, 1))
		require.NoError(t, err)
		require.Equal(t, "", got)
	})

	t.Run("null reference", func(t *testing.T) {
		t.Parallel()
		img := make([]byte, 0x200)
		got, err := newTestHeapReader(img, 8).readString(vlenStringRecord(8, 0, 0, 0))
		require.NoError(t, err)
		require.Equal(t, "", got)
	})
}

// TestHeapReaderReadString_LengthMismatch mirrors H5VL__native_blob_get's
// size check: a record whose declared length disagrees with the heap object
// is corrupt, not silently accepted.
func TestHeapReaderReadString_LengthMismatch(t *testing.T) {
	t.Parallel()

	const heapAddr = uint64(0x100)
	img := vlenStringHeap(8, heapAddr, []byte("Alice"))

	for _, tc := range []struct {
		name   string
		length uint32
	}{
		{"declared shorter", 4},
		{"declared longer", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := newTestHeapReader(img, 8).readString(vlenStringRecord(8, tc.length, heapAddr, 1))
			require.ErrorIs(t, err, utils.ErrCorrupt)
			require.Contains(t, err.Error(), "does not match global heap object size")
		})
	}
}

// TestHeapReaderReadString_TruncatedRecord rejects a record shorter than the
// 4-byte length plus the heap reference, as corrupt rather than reading into
// neighboring members.
func TestHeapReaderReadString_TruncatedRecord(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, 4, 15} {
		t.Run(fmt.Sprintf("8-byte offsets/%d bytes", n), func(t *testing.T) {
			t.Parallel()
			_, err := newTestHeapReader(make([]byte, 0x100), 8).readString(make([]byte, n))
			require.ErrorIs(t, err, utils.ErrCorrupt)
			require.Contains(t, err.Error(), "insufficient data for vlen string")
		})
	}

	_, err := newTestHeapReader(make([]byte, 0x100), 4).readString(make([]byte, 11))
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "insufficient data for vlen string")
}
