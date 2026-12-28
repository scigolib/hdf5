package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scigolib/hdf5/internal/utils"
)

// TestFractalHeap_LayoutRootDirect checks Layout on a root direct block: the
// returned image is the block's bytes and its checksum is verified.
func TestFractalHeap_LayoutRootDirect(t *testing.T) {
	s := defaultFheapSpec()
	s.flags = fheapFlagChecksumDBs
	objOff := fheapTestOverhead + fheapChecksumSize
	img := rootDirectFheap(s, map[int][]byte{objOff: []byte("object")}, nil)
	h := openTestFheap(t, img)
	root, err := h.Layout()
	require.NoError(t, err)
	require.True(t, root.Direct)
	require.Equal(t, uint64(fheapRootDirectAddr), root.Addr)
	require.Zero(t, root.HeapOff)
	require.Equal(t, s.start, root.Size)
	require.Len(t, root.Data, int(s.start))
	require.Equal(t, "object", string(root.Data[objOff:objOff+6]))
	require.Nil(t, root.Children)

	img[fheapRootDirectAddr+objOff] ^= 0x01
	h = openTestFheap(t, img)
	_, err = h.Layout()
	require.ErrorIs(t, err, utils.ErrCorrupt)
	require.Contains(t, err.Error(), "direct block at 0x100 has checksum")
}

// TestFractalHeap_LayoutNestedIndirectBlocks checks Layout on the three-level
// indirect tree of nestedFheap: every block is present with its address, heap
// offset and, for direct blocks, its image.
func TestFractalHeap_LayoutNestedIndirectBlocks(t *testing.T) {
	h := openTestFheap(t, nestedFheap(nil))
	root, err := h.Layout()
	require.NoError(t, err)
	require.False(t, root.Direct)
	require.Equal(t, uint64(nestedRootAddr), root.Addr)
	require.Equal(t, uint64(7), root.Nrows)
	require.Len(t, root.Children, 7*4)

	child := root.Children[6*4]
	require.NotNil(t, child)
	require.False(t, child.Direct)
	require.Equal(t, uint64(nestedChildAddr), child.Addr)
	require.Equal(t, uint64(nestedChildOff), child.HeapOff)
	require.Equal(t, uint64(4), child.Nrows)
	require.Len(t, child.Children, 4*4)

	grandchild := child.Children[3*4]
	require.NotNil(t, grandchild)
	require.False(t, grandchild.Direct)
	require.Equal(t, uint64(nestedGrandchildAddr), grandchild.Addr)
	require.Equal(t, uint64(nestedGrandchildOff), grandchild.HeapOff)
	require.Equal(t, uint64(1), grandchild.Nrows)
	require.Len(t, grandchild.Children, 4)

	direct := grandchild.Children[2]
	require.NotNil(t, direct)
	require.True(t, direct.Direct)
	require.Equal(t, uint64(nestedDBlockAddr), direct.Addr)
	require.Equal(t, uint64(nestedDBlockOff), direct.HeapOff)
	require.Equal(t, uint64(512), direct.Size)
	require.Len(t, direct.Data, 512)
	require.Equal(t, "deep!", string(direct.Data[fheapTestOverhead:fheapTestOverhead+5]))

	// Undefined entries stay nil.
	require.Nil(t, root.Children[0])
	require.Nil(t, child.Children[0])
	require.Nil(t, grandchild.Children[0])
}

// TestFractalHeap_LayoutRejectsCorruption checks the duplicate references,
// cycles and corrupt indirect blocks Layout refuses.
func TestFractalHeap_LayoutRejectsCorruption(t *testing.T) {
	t.Run("child points back at the root", func(t *testing.T) {
		h := openTestFheap(t, nestedFheap(func(_, child, _ []uint64) {
			child[3*4] = nestedRootAddr
		}))
		_, err := h.Layout()
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "at 0x100 is reached as two blocks")
	})

	t.Run("child block checksum", func(t *testing.T) {
		img := nestedFheap(nil)
		img[nestedChildAddr+20] ^= 0xFF
		h := openTestFheap(t, img)
		_, err := h.Layout()
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "indirect block at 0x200 has checksum")
	})

	t.Run("direct block reached twice", func(t *testing.T) {
		s := defaultFheapSpec()
		s.maxDirect, s.root, s.currRows = 512, 256, 1
		ents := undefinedEnts(4)
		ents[0], ents[1] = 512, 512
		img := make([]byte, 1024)
		copy(img, s.bytes())
		copy(img[256:], fheapIndirectBlock(0, ents))
		copy(img[512:], fheapDirectBlock(0, 512, nil))
		h := openTestFheap(t, img)
		_, err := h.Layout()
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "direct block at 0x200 is reached as two blocks")
	})

	t.Run("truncated direct block", func(t *testing.T) {
		h := openTestFheap(t, nestedFheap(nil))
		_, err := h.Layout()
		require.NoError(t, err)
		truncated := nestedFheap(nil)[:nestedDBlockAddr+100]
		h = openTestFheap(t, truncated)
		_, err = h.Layout()
		require.Error(t, err)
		require.ErrorIs(t, err, utils.ErrCorrupt)
	})

	t.Run("direct block under indirect root checksum", func(t *testing.T) {
		s := defaultFheapSpec()
		s.flags = fheapFlagChecksumDBs
		s.root, s.currRows = 256, 1
		ents := undefinedEnts(4)
		ents[0] = 512
		img := make([]byte, 1024)
		copy(img, s.bytes())
		copy(img[256:], fheapIndirectBlock(0, ents))
		db := fheapDirectBlock(0, 512, map[int][]byte{20: []byte("obj")})
		sealFheapDirectBlock(db)
		copy(img[512:], db)
		h := openTestFheap(t, img)
		root, err := h.Layout()
		require.NoError(t, err)
		require.NotNil(t, root.Children[0])
		require.True(t, root.Children[0].Direct)
		require.Equal(t, "obj", string(root.Children[0].Data[20:23]))

		img[512+20] ^= 0x01
		h = openTestFheap(t, img)
		_, err = h.Layout()
		require.ErrorIs(t, err, utils.ErrCorrupt)
		require.Contains(t, err.Error(), "direct block at 0x200 has checksum")
	})
}
