package hdf5

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/scigolib/hdf5/internal/core"
	"github.com/scigolib/hdf5/internal/structures"
	"github.com/stretchr/testify/require"
)

// largeAttrValue returns a distinct fixed-length string for the i-th large
// attribute: its index followed by n-4 filler characters.
func largeAttrValue(i, n int) string {
	head := fmt.Sprintf("%04d", i)
	return head + strings.Repeat("v", n-len(head))
}

// largeAttrValueLen is the size of the large attribute values used to grow
// the dense storage heaps of these tests.
const largeAttrValueLen = 3000

// writeLargeAttrFile creates a dataset /d with count string attributes of
// largeAttrValueLen bytes each in dense storage whose attribute name index
// fits one leaf while the fractal heap outgrows its 64 KiB direct root block.
func writeLargeAttrFile(t *testing.T, count int) string {
	t.Helper()
	return writeOne(t, SuperblockV2, func(fw *FileWriter) (*DatasetWriter, error) {
		return fw.CreateDataset("/d", Int32, []uint64{1})
	}, func(ds *DatasetWriter) error {
		if err := ds.Write([]int32{1}); err != nil {
			return err
		}
		for i := 0; i < count; i++ {
			if err := ds.WriteAttribute(fmt.Sprintf("go_big_%02d", i), largeAttrValue(i, largeAttrValueLen)); err != nil {
				return fmt.Errorf("attribute go_big_%02d: %w", i, err)
			}
		}
		return nil
	})
}

// loadDenseStorageForTest opens file for write and loads the dense attribute
// storage of /d with the same loader the attribute writer uses.
func loadDenseStorageForTest(t *testing.T, file string) (*FileWriter, *denseAttributeStorage, *core.Superblock) {
	t.Helper()
	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fw.Close() })
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	sb := fw.file.Superblock()
	oh, err := core.ReadObjectHeader(fw.writer.Reader(), ds.address, sb)
	require.NoError(t, err)
	st, err := loadDenseAttributeStorage(fw, ds.address, oh, sb)
	require.NoError(t, err)
	return fw, st, sb
}

// TestDenseAttributes_GoHeapDeleteSingleLeafReusesHole: on a dense attribute
// storage whose name index is a single leaf and whose fractal heap has an
// indirect root, deleting two adjacent attributes frees their extents as one
// merged hole; a new attribute takes that hole without allocating a direct
// block. The result reads back and h5dump lists every attribute.
func TestDenseAttributes_GoHeapDeleteSingleLeafReusesHole(t *testing.T) {
	const count, valueLen = 40, largeAttrValueLen
	file := writeLargeAttrFile(t, count)

	fw, before, _ := loadDenseStorageForTest(t, file)
	require.Equal(t, uint16(0), before.names.Depth(), "attribute name index is a single leaf")
	require.NotNil(t, before.heap.RootIndirectBlock, "heap has an indirect root")
	blocks := len(before.heap.DirectBlocks)
	allocated := before.heap.Header.AllocatedManagedSpace
	require.GreaterOrEqual(t, blocks, 2, "heap has several direct blocks")
	require.NoError(t, fw.Close())

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	require.NoError(t, ds.DeleteAttribute("go_big_00"))
	require.NoError(t, ds.DeleteAttribute("go_big_01"))
	require.NoError(t, ds.WriteAttribute("go_new", largeAttrValue(99, 2000)))
	require.NoError(t, fw.Close())

	fw, after, _ := loadDenseStorageForTest(t, file)
	require.Equal(t, uint16(0), after.names.Depth(), "name index stays a single leaf")
	require.NotNil(t, after.heap.RootIndirectBlock)
	require.Equal(t, blocks, len(after.heap.DirectBlocks), "the new attribute reuses the freed hole")
	require.Equal(t, allocated, after.heap.Header.AllocatedManagedSpace, "no direct block was allocated")
	require.Equal(t, uint64(count-1), after.heap.Header.NumManagedObjects)
	require.NoError(t, fw.Close())

	want := make(map[string]string, count-1)
	for i := 2; i < count; i++ {
		want[fmt.Sprintf("go_big_%02d", i)] = largeAttrValue(i, valueLen)
	}
	want["go_new"] = largeAttrValue(99, 2000)

	f, err := Open(file)
	require.NoError(t, err)
	dsRead, ok := findDatasetByName(f, "d")
	require.True(t, ok)
	attrs, err := dsRead.Attributes()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Len(t, attrs, count-1)
	for _, a := range attrs {
		v, err := a.ReadValue()
		require.NoErrorf(t, err, "read attribute %s", a.Name)
		require.Equalf(t, want[a.Name], v, "value of %s", a.Name)
	}
	out := requireH5dumpClean(t, file)
	if out != "" {
		require.Equal(t, count-1, strings.Count(out, "ATTRIBUTE \""), "attributes listed by h5dump")
		require.NotContains(t, out, `ATTRIBUTE "go_big_00"`)
		require.NotContains(t, out, `ATTRIBUTE "go_big_01"`)
		require.Contains(t, out, `ATTRIBUTE "go_new"`)
	}
}

// TestDenseAttributes_TooLargeObjectRefusedWithoutChanges: an attribute
// message larger than the heap's maximum managed object size needs a huge
// object (TASK-134); the write is refused with ErrNotSupported and leaves
// the file byte for byte unchanged. The C-written heap allows 4096 bytes of
// managed object, the heaps this library writes 65536.
func TestDenseAttributes_TooLargeObjectRefusedWithoutChanges(t *testing.T) {
	cases := []struct {
		name      string
		fixture   string
		valueLen  int
		wantAttrs int
	}{
		{"C heap max managed 4096", denseHeapCFile, 5000, 60},
		{"Go heap max managed 65536", denseHeapGoCFile, 70000, 301},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := copyFixture(t, tc.fixture)
			rawBefore, err := os.ReadFile(file)
			require.NoError(t, err)

			fw, err := OpenForWrite(file, OpenReadWrite)
			require.NoError(t, err)
			ds, err := fw.OpenDataset("/d")
			require.NoError(t, err)
			err = ds.WriteAttribute("zz_huge", strings.Repeat("H", tc.valueLen))
			require.Error(t, err)
			require.ErrorIs(t, err, ErrNotSupported, "huge object needed: %v", err)
			require.NoError(t, fw.Close())

			rawAfter, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, rawBefore, rawAfter, "file unchanged after the refused write")

			f, err := Open(file)
			require.NoError(t, err)
			dsRead, ok := findDatasetByName(f, "d")
			require.True(t, ok)
			attrs, err := dsRead.Attributes()
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.Len(t, attrs, tc.wantAttrs)
		})
	}
}

// recordKey is the exported part of an index record; the rest is a name
// cache the resolver fills on lookup.
type recordKey struct {
	hash   uint32
	id     [8]byte
	flags  uint8
	corder uint32
}

func recordKeys(recs []structures.IndexRecord) []recordKey {
	out := make([]recordKey, len(recs))
	for i, rec := range recs {
		out[i] = recordKey{hash: rec.NameHash, id: rec.HeapID, flags: rec.Flags, corder: rec.CreationOrder}
	}
	return out
}

// TestDenseAttributeStorage_RollbackRestoresStorage: a staged change across
// the heap, the attribute name index, the creation-order index and the
// attribute info message (insert, different-size modify, delete) is undone
// exactly by rollbackChange; commitChange keeps the staged state.
func TestDenseAttributeStorage_RollbackRestoresStorage(t *testing.T) {
	// 30 large attributes give an indirect-root heap inside single-leaf name
	// and creation-order indexes, so insert, different-size modify and delete
	// all run inside the transaction.
	const count = 30
	file := writeLargeAttrFile(t, count)
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("go_big_%02d", i)
	}
	indexCreationOrderWithNodeSize(t, file, names, 4096)

	fw, st, sb := loadDenseStorageForTest(t, file)
	require.NotNil(t, st.corder, "fixture indexes attribute creation order")
	require.NotNil(t, st.heap.RootIndirectBlock)

	namesBefore := st.names.GetRecords()
	namesBeforeKeys := recordKeys(namesBefore)
	corderBefore := recordKeys(st.corder.GetRecords())
	headerBefore := *st.heap.Header
	infoBefore := *st.info
	infoDirtyBefore := st.infoDirty
	objectsBefore := make(map[string][]byte, len(namesBefore))
	for _, rec := range namesBefore {
		data, err := st.heap.GetObject(rec.HeapID[:])
		require.NoError(t, err)
		objectsBefore[string(rec.HeapID[:])] = data
	}

	// Stage an insert, a different-size replacement and a delete.
	st.beginChange()
	_, insertMsg, err := encodeDenseAttribute(fw, "zz_tx_new", int32(1234), sb)
	require.NoError(t, err)
	require.NoError(t, st.insert("zz_tx_new", insertMsg))
	modAttr, modMsg, err := encodeDenseAttribute(fw, "go_big_05", "replacement value of a different size", sb)
	require.NoError(t, err)
	require.NoError(t, st.upsert("go_big_05", modAttr, modMsg))
	require.NoError(t, st.remove("go_big_07", false))

	// The staged state really changed: indexes, heap statistics and objects.
	require.Len(t, st.names.GetRecords(), len(namesBefore))
	require.Len(t, st.corder.GetRecords(), len(corderBefore))
	require.NotEqual(t, headerBefore, *st.heap.Header)
	require.NotEqual(t, namesBeforeKeys, recordKeys(st.names.GetRecords()))
	newRec, found, err := st.names.FindRecord("zz_tx_new")
	require.NoError(t, err)
	require.True(t, found)
	newID := newRec.HeapID

	st.rollbackChange()
	require.Equal(t, namesBeforeKeys, recordKeys(st.names.GetRecords()), "name index restored")
	require.Equal(t, corderBefore, recordKeys(st.corder.GetRecords()), "creation-order index restored")
	require.Equal(t, headerBefore, *st.heap.Header, "heap header statistics restored")
	require.Equal(t, infoBefore, *st.info, "attribute info message restored")
	require.Equal(t, infoDirtyBefore, st.infoDirty)
	for id, want := range objectsBefore {
		got, err := st.heap.GetObject([]byte(id))
		require.NoErrorf(t, err, "object %x readable after rollback", id)
		require.Equal(t, want, got, "object %x bytes after rollback", id)
	}
	_, found, err = st.names.FindRecord("zz_tx_new")
	require.NoError(t, err)
	require.False(t, found, "the staged name record is gone after rollback")
	if got, err := st.heap.GetObject(newID[:]); err == nil {
		require.NotEqual(t, insertMsg, got, "the staged heap object bytes are gone after rollback")
	}

	// A committed change stays; a later rollback has nothing to undo.
	st.beginChange()
	require.NoError(t, st.insert("zz_tx_kept", insertMsg))
	st.commitChange()
	keptRec, found, err := st.names.FindRecord("zz_tx_kept")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, st.names.GetRecords(), len(namesBefore)+1)
	afterCommit := *st.heap.Header
	st.rollbackChange()
	require.Equal(t, afterCommit, *st.heap.Header)
	require.Len(t, st.names.GetRecords(), len(namesBefore)+1)
	got, err := st.heap.GetObject(keptRec.HeapID[:])
	require.NoError(t, err)
	require.NotEmpty(t, got)
	require.NoError(t, fw.Close())
}

// failingPlanAllocator fails the nth allocation and records the sizes of
// the blocks released to it.
type failingPlanAllocator struct {
	nextAddr uint64
	failAt   int
	calls    int
	freed    []uint64
}

func (a *failingPlanAllocator) Allocate(size uint64) (uint64, error) {
	a.calls++
	if a.calls == a.failAt {
		return 0, errors.New("injected allocation failure")
	}
	addr := a.nextAddr
	a.nextAddr += size
	return addr, nil
}

func (a *failingPlanAllocator) Free(_, size uint64) error {
	a.freed = append(a.freed, size)
	return nil
}

// TestDenseAttributeStorage_PreparePlansAllocationFailureRollsBack: when
// preparing the heap, name-index and creation-order-index write plans fails
// at any allocation (the free-space header and sections, the B-tree nodes of
// a split name index), every block allocated so far is released and
// rolling the staged change back restores the heap, both indexes and the
// heap header statistics.
func TestDenseAttributeStorage_PreparePlansAllocationFailureRollsBack(t *testing.T) {
	const count = 29
	file := writeLargeAttrFile(t, count)
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("go_big_%02d", i)
	}
	// 512-byte name index nodes: 29 type-8 records fill one leaf, so adding
	// a 30th record splits the root and allocates new B-tree nodes.
	indexCreationOrderWithNodeSize(t, file, names, 512)

	fw, st, sb := loadDenseStorageForTest(t, file)
	require.NotNil(t, st.corder)
	require.Equal(t, uint16(0), st.names.Depth())
	namesBefore := recordKeys(st.names.GetRecords())
	corderBefore := recordKeys(st.corder.GetRecords())
	headerBefore := *st.heap.Header
	msgAttr, msg, err := encodeDenseAttribute(fw, "zz_split", int32(7), sb)
	require.NoError(t, err)

	const baseAddr = uint64(1) << 40
	successful := false
	var totalAllocs int
	for failAt := 1; failAt <= 16 && !successful; failAt++ {
		st.beginChange()
		require.NoError(t, st.upsert("zz_split", msgAttr, msg))
		alloc := &failingPlanAllocator{nextAddr: baseAddr, failAt: failAt}
		plans, perr := st.preparePlans(alloc, sb)
		if perr == nil {
			successful = true
			totalAllocs = alloc.calls
			require.GreaterOrEqual(t, totalAllocs, 4, "free-space header, sections and split B-tree nodes")
			require.Len(t, alloc.freed, 0)
			plans.heap.Rollback()
			plans.names.Rollback()
			require.Len(t, alloc.freed, totalAllocs, "rolling back the plan releases every allocation")
		} else {
			require.Contains(t, perr.Error(), "injected allocation failure")
			require.Equal(t, failAt, alloc.calls)
			require.Len(t, alloc.freed, failAt-1, "allocations before the failure are released")
		}
		st.rollbackChange()
		require.Equal(t, namesBefore, recordKeys(st.names.GetRecords()), "name index after failure at %d", failAt)
		require.Equal(t, corderBefore, recordKeys(st.corder.GetRecords()), "corder index after failure at %d", failAt)
		require.Equal(t, headerBefore, *st.heap.Header, "heap header after failure at %d", failAt)
		_, found, err := st.names.FindRecord("zz_split")
		require.NoError(t, err)
		require.False(t, found, "the staged record is gone after rollback")
	}
	require.True(t, successful, "preparing the plans succeeds within 16 allocations")
	require.Equal(t, 4, totalAllocs)
}

// fakeWritePlan is a writePlan with a scripted write error and rollback hook.
type fakeWritePlan struct {
	err        error
	onRollback func()
}

func (p *fakeWritePlan) Write(structures.Writer) error { return p.err }
func (p *fakeWritePlan) Rollback() {
	if p.onRollback != nil {
		p.onRollback()
	}
}

// TestWriteDensePlansErrorClassification: a cleanup-only heap outcome keeps
// going through the later writes and is returned as PostCommitCleanupError;
// any failure after the heap was published (name index, creation-order index
// or the attribute info patch), with or without a cleanup failure before it,
// is returned as PartialWriteError and never satisfies IsPostCommitCleanup; a
// heap write failure rolls back the later plans.
func TestWriteDensePlansErrorClassification(t *testing.T) {
	writeErr := errors.New("write failed")
	cleanup := &structures.PostCommitCleanupError{Err: errors.New("free failed")}
	var partial *structures.PartialWriteError

	t.Run("heap write failure rolls back later plans", func(t *testing.T) {
		names, corder, patch := 0, 0, 0
		err := writeDensePlans(nil, &fakeWritePlan{err: writeErr},
			&fakeWritePlan{onRollback: func() { names++ }},
			&fakeWritePlan{onRollback: func() { corder++ }},
			func() error { patch++; return nil })
		require.ErrorContains(t, err, "failed to write updated heap")
		require.ErrorIs(t, err, writeErr)
		require.False(t, structures.IsPostCommitCleanup(err))
		require.False(t, errors.As(err, &partial))
		require.Equal(t, 1, names)
		require.Equal(t, 1, corder)
		require.Zero(t, patch, "the info patch is not applied")
	})

	t.Run("cleanup-only committed through all writes", func(t *testing.T) {
		patch := 0
		err := writeDensePlans(nil, &fakeWritePlan{err: cleanup}, &fakeWritePlan{}, &fakeWritePlan{},
			func() error { patch++; return nil })
		require.True(t, structures.IsPostCommitCleanup(err))
		require.False(t, errors.As(err, &partial))
		require.Equal(t, 1, patch)
	})

	t.Run("name index failure after heap published", func(t *testing.T) {
		nameErr := errors.New("name write failed")
		corder, patch := 0, 0
		err := writeDensePlans(nil, &fakeWritePlan{}, &fakeWritePlan{err: nameErr},
			&fakeWritePlan{onRollback: func() { corder++ }},
			func() error { patch++; return nil })
		require.ErrorAs(t, err, &partial)
		require.False(t, structures.IsPostCommitCleanup(err))
		require.ErrorIs(t, err, nameErr)
		require.Nil(t, partial.Cleanup)
		require.Equal(t, 1, corder)
		require.Zero(t, patch)
	})

	t.Run("cleanup joined with name index failure is not cleanup-only", func(t *testing.T) {
		nameErr := errors.New("name write failed")
		err := writeDensePlans(nil, &fakeWritePlan{err: cleanup}, &fakeWritePlan{err: nameErr},
			&fakeWritePlan{}, func() error { return nil })
		require.False(t, structures.IsPostCommitCleanup(err),
			"a cleanup failure followed by a name-index failure must not take the commit-and-report branch")
		require.ErrorAs(t, err, &partial)
		require.ErrorIs(t, err, nameErr)
		require.True(t, structures.IsPostCommitCleanup(partial.Cleanup))
		require.Contains(t, err.Error(), "additionally")
	})

	t.Run("creation-order index failure after cleanup", func(t *testing.T) {
		corderErr := errors.New("corder write failed")
		patch := 0
		err := writeDensePlans(nil, &fakeWritePlan{err: cleanup}, &fakeWritePlan{},
			&fakeWritePlan{err: corderErr}, func() error { patch++; return nil })
		require.ErrorAs(t, err, &partial)
		require.False(t, structures.IsPostCommitCleanup(err))
		require.ErrorIs(t, err, corderErr)
		require.True(t, structures.IsPostCommitCleanup(partial.Cleanup))
		require.Zero(t, patch)
	})

	t.Run("info patch failure after cleanup", func(t *testing.T) {
		patchErr := errors.New("patch write failed")
		err := writeDensePlans(nil, &fakeWritePlan{err: cleanup}, &fakeWritePlan{}, &fakeWritePlan{},
			func() error { return patchErr })
		require.ErrorAs(t, err, &partial)
		require.False(t, structures.IsPostCommitCleanup(err))
		require.ErrorIs(t, err, patchErr)
		require.True(t, structures.IsPostCommitCleanup(partial.Cleanup))
	})

	t.Run("info patch failure without cleanup", func(t *testing.T) {
		patchErr := errors.New("patch write failed")
		err := writeDensePlans(nil, &fakeWritePlan{}, &fakeWritePlan{}, &fakeWritePlan{},
			func() error { return patchErr })
		require.ErrorAs(t, err, &partial)
		require.False(t, structures.IsPostCommitCleanup(err))
		require.ErrorIs(t, err, patchErr)
		require.Nil(t, partial.Cleanup)
	})
}

// failingFreePlanAllocator allocates normally and fails every Free call.
type failingFreePlanAllocator struct {
	nextAddr uint64
	freeErr  error
}

func (a *failingFreePlanAllocator) Allocate(size uint64) (uint64, error) {
	addr := a.nextAddr
	a.nextAddr += size
	return addr, nil
}

func (a *failingFreePlanAllocator) Free(_, _ uint64) error { return a.freeErr }

// countingWriter counts the writes of a plan.
type countingWriter struct{ calls int }

func (w *countingWriter) WriteAtAddress([]byte, uint64) error {
	w.calls++
	return nil
}

// errInjectedDenseWrite is the failure failAtCallWriter injects.
var errInjectedDenseWrite = errors.New("injected dense write failure")

// failAtCallWriter forwards writes to base and fails on the nth call; failAt
// 0 never fails.
type failAtCallWriter struct {
	base   structures.Writer
	failAt int
	calls  int
}

// denseAttributeHeapWrites counts the heap plan writes of inserting name with
// value into the dense attribute storage of file, the same change a public
// WriteAttribute makes.
func denseAttributeHeapWrites(t *testing.T, file, name string, value any) int {
	t.Helper()
	fw, st, sb := loadDenseStorageForTest(t, file)
	attr, msg, err := encodeDenseAttribute(fw, name, value, sb)
	require.NoError(t, err)
	st.beginChange()
	require.NoError(t, st.upsert(name, attr, msg))
	hp, err := st.heap.PrepareWrite(&failingPlanAllocator{nextAddr: 1 << 20}, sb)
	require.NoError(t, err)
	counter := &countingWriter{}
	require.NoError(t, hp.Write(counter))
	require.Positive(t, counter.calls)
	st.rollbackChange()
	require.NoError(t, fw.Close())
	return counter.calls
}

func (w *failAtCallWriter) WriteAtAddress(data []byte, addr uint64) error {
	w.calls++
	if w.failAt > 0 && w.calls == w.failAt {
		return errInjectedDenseWrite
	}
	return w.base.WriteAtAddress(data, addr)
}

// TestDenseWritePlansDualCleanupAndNameWriteFailure: with real heap and name
// index write plans, an allocator whose Free fails (obsolete blocks cannot be
// released after the heap header is published) followed by a name index write
// failure yields a PartialWriteError carrying the cleanup failure, never the
// cleanup-only outcome. Without the write failure the same run is cleanup-only.
func TestDenseWritePlansDualCleanupAndNameWriteFailure(t *testing.T) {
	file := writeLargeAttrFile(t, 30)

	// Count the heap plan's writes for this staged change.
	heapWrites := denseAttributeHeapWrites(t, file, "zz_dual", int32(9))

	prepare := func() (*structures.HeapWritePlan, *structures.BTreeWritePlan) {
		fw, st, sb := loadDenseStorageForTest(t, file)
		attr, msg, err := encodeDenseAttribute(fw, "zz_dual", int32(9), sb)
		require.NoError(t, err)
		st.beginChange()
		require.NoError(t, st.upsert("zz_dual", attr, msg))
		hp, err := st.heap.PrepareWrite(&failingFreePlanAllocator{
			nextAddr: 1 << 20, freeErr: errors.New("injected free failure"),
		}, sb)
		require.NoError(t, err)
		np, err := st.names.PrepareWrite(&failingPlanAllocator{nextAddr: 1 << 21}, sb)
		require.NoError(t, err)
		return hp, np
	}

	hp, np := prepare()
	writer := &failAtCallWriter{base: &memImageWriter{}, failAt: heapWrites + 1}
	err := writeDensePlans(writer, hp, np, nil, nil)
	require.Error(t, err)
	var partial *structures.PartialWriteError
	require.ErrorAs(t, err, &partial)
	require.False(t, structures.IsPostCommitCleanup(err),
		"a cleanup failure followed by a name-index write failure is not cleanup-only")
	require.ErrorIs(t, err, errInjectedDenseWrite)
	require.Equal(t, heapWrites+1, writer.calls, "the heap plan was written completely before the name index failed")
	require.NotNil(t, partial.Cleanup)
	require.True(t, structures.IsPostCommitCleanup(partial.Cleanup))
	require.Contains(t, partial.Cleanup.Error(), "free superseded block")

	hp2, np2 := prepare()
	okWriter := &failAtCallWriter{base: &memImageWriter{}}
	err = writeDensePlans(okWriter, hp2, np2, nil, nil)
	require.True(t, structures.IsPostCommitCleanup(err), "cleanup-only outcome expected, got %v", err)
	require.False(t, errors.As(err, &partial))
	require.Greater(t, okWriter.calls, heapWrites, "the name index plan was written after the heap")
}

// TestDenseAttribute_PartialWriteInvalidatesWriter drives the dual fault
// through the public API: a one-byte free range seeded inside the old
// free-space manager header makes the heap plan fail to release superseded
// blocks after publishing its header, and the wrapped plan writer fails the
// first name-index write. WriteAttribute must return a *PartialWriteError
// carrying the cleanup failure; every later attribute or link mutation on the
// same FileWriter must be refused with that cause; Close must still succeed
// and release the file handles.
func TestDenseAttribute_PartialWriteInvalidatesWriter(t *testing.T) {
	file := writeLargeAttrFile(t, 30)
	heapWrites := denseAttributeHeapWrites(t, file, "zz_dual", int32(9))

	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	ds, err := fw.OpenDataset("/d")
	require.NoError(t, err)
	sb := fw.file.Superblock()
	oh, err := core.ReadObjectHeader(fw.writer.Reader(), ds.address, sb)
	require.NoError(t, err)
	st, err := loadDenseAttributeStorage(fw, ds.address, oh, sb)
	require.NoError(t, err)
	oldFSHeader := st.heap.Header.FreeSectionAddress
	require.NotEqual(t, undefinedAddress, oldFSHeader, "heap has a free-space manager")
	require.NoError(t, fw.writer.Free(oldFSHeader, 1),
		"seed a one-byte free range inside the old free-space manager header")

	faultWriter := &failAtCallWriter{base: fw.writer, failAt: heapWrites + 1}
	fw.testPlanWriter = faultWriter
	err = ds.WriteAttribute("zz_dual", int32(9))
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
		{"write attribute", ds.WriteAttribute("after_partial", int32(1))},
		{"delete attribute", ds.DeleteAttribute("go_big_00")},
		{"hard link", fw.CreateHardLink("/hard", "/d")},
		{"soft link", fw.CreateSoftLink("/soft", "/d")},
		{"delete object", fw.Delete("/d")},
		{"create group", func() error { _, e := fw.CreateGroup("/g2"); return e }()},
		{"create dataset", func() error { _, e := fw.CreateDataset("/new", Int32, []uint64{1}); return e }()},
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

// TestFileWriter_CloseReleasesHandlesAfterWriteFailure: when the writer's file
// handle fails during Close (its underlying file was closed), Close still
// releases the read-side handle, clears the writer and reports the write
// failure, so a caller closing after a partial write never leaks resources.
func TestFileWriter_CloseReleasesHandlesAfterWriteFailure(t *testing.T) {
	file := writeLargeAttrFile(t, 30)
	fw, err := OpenForWrite(file, OpenReadWrite)
	require.NoError(t, err)
	require.NoError(t, fw.writer.File().Close())

	err = fw.Close()
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to update superblock EOA")
	require.Nil(t, fw.file.osFile, "the read-side handle is closed even after a failed flush")
	require.Nil(t, fw.writer, "Close resets the writer")
	require.NoError(t, fw.Close(), "a second Close is a no-op")

	closed := file + ".closed"
	require.NoError(t, os.Rename(file, closed), "no file handles remain open")
	require.NoError(t, os.Remove(closed))
}
