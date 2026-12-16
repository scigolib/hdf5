package hdf5_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/scigolib/hdf5"
	"github.com/stretchr/testify/require"
)

// TestRead_ContiguousLayoutSizeMismatchFuzzSeeds opens the two FuzzOpenFile
// inputs that found TASK-111 through the public API. Each file has a
// contiguous dataset /x whose layout stores 12 bytes while its dataspace claims
// millions of elements (6553603 and 1048579); before the fix, Dataset.Read
// returned that many fill values, sized from the dataspace alone. The
// descriptor now rejects the mismatch as corrupt before any read
// (H5Olayout.c:1065 requires the stored version 3 size to be nelmts × dt_size).
func TestRead_ContiguousLayoutSizeMismatchFuzzSeeds(t *testing.T) {
	for _, seed := range []string{"7a5e9d6f33c91480", "8b5a8f587b966d66"} {
		t.Run(seed, func(t *testing.T) {
			path := filepath.Join("testdata", "fuzz", "FuzzOpenFile", seed)
			data := loadFuzzCorpusSeed(t, path)

			filePath := filepath.Join(t.TempDir(), "seed.h5")
			require.NoError(t, os.WriteFile(filePath, data, 0o600))

			f, err := hdf5.Open(filePath)
			require.NoError(t, err)
			defer func() { _ = f.Close() }()

			var target *hdf5.Dataset
			f.Walk(func(p string, obj hdf5.Object) {
				if ds, ok := obj.(*hdf5.Dataset); ok && p == "/x" {
					target = ds
				}
			})
			require.NotNil(t, target, "dataset /x not found")

			values, err := target.Read()
			require.Error(t, err)
			require.ErrorIs(t, err, hdf5.ErrCorrupt)
			require.Nil(t, values)
		})
	}
}

// loadFuzzCorpusSeed decodes one saved go fuzz corpus file:
//
//	go test fuzz v1
//	[]byte("…")
func loadFuzzCorpusSeed(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "corpus file has no value line")
	expr := strings.TrimSpace(lines[1])
	require.True(t, strings.HasPrefix(expr, "[]byte(") && strings.HasSuffix(expr, ")"),
		"unexpected corpus value line: %.40q", expr)

	quoted := expr[len("[]byte(") : len(expr)-1]
	s, err := strconv.Unquote(quoted)
	require.NoError(t, err)

	return []byte(s)
}
