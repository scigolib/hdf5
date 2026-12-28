# Dense Storage Fractal Heap Fixtures

Fixtures for round-trip and interop tests of dense attribute and link storage
whose fractal heap has an indirect root block. The files were produced with
HDF5 1.14.6 (`H5Pset_libver_bounds(fapl, H5F_LIBVER_V18, H5F_LIBVER_V18)`)
and, for the reverse-direction case, with this library.

## Files

- `c_attrs_60.h5` — C library wrote dataset `/d` (int32 scalar) with creation
  property `H5Pset_attr_phase_change(dcpl, 8, 6)` and 60 scalar int32
  attributes `c_attr_000`..`c_attr_059` (value `1000 + i`). The dense
  attribute name index is a depth-1 v2 B-tree with 512-byte nodes; the
  fractal heap (width 4, starting block 1024, max direct 65536, max index 40)
  has a root indirect block with one row of four entries, three direct blocks
  of 1024 bytes allocated and one unallocated entry, and a free-space manager
  describing three single sections.
- `c_attrs_60_order.h5` — same as `c_attrs_60.h5`, with
  `H5Pset_attr_creation_order(dcpl, H5P_CRT_ORDER_TRACKED | H5P_CRT_ORDER_INDEXED)`
  so the object also holds the type 9 creation order index pointing at the
  same heap IDs (and its attribute info message records creation-order
  tracking and indexing).
- `c_links_50.h5` — C library wrote group `/g` with 50 hard links
  `l000`..`l049` to dataset `/x`. The dense link name index is a depth-1 v2
  B-tree with 512-byte nodes; the fractal heap (width 4, starting block 512,
  max direct 65536, max index 32, 7-byte heap IDs) has a root indirect block
  with one row and two direct blocks of 512 bytes allocated, and a free-space
  manager describing two single sections.
- `go_links_241_c_appended.h5` — This library (v0.16.2) wrote dataset `/x`
  and group `/g` with an external link seed and 241 hard links `l000`..`l240`
  to `/x` in dense link storage (single 64 KiB direct root block heap, type 5
  name index depth 0); HDF5 1.14.6 then opened the file and added hard link
  `l_extra_000` to `/x` in `/g`, which grew the heap to an indirect root block
  with one row of four 64 KiB entries: the original root block in entry 0 and
  a new block for the C link in entry 1.
- `go_attrs_300_c_appended.h5` — This library (v0.16.2) wrote dataset `/d`
  (int32 scalar) with 300 attributes `go_attr_000`..`go_attr_299` (value
  `i`) in a single 64 KiB direct root block; HDF5 1.14.6 then opened the file
  and added `c_extra_000` (value 1000), which grew the heap to an indirect
  root block with one row of four 64 KiB entries: the original root block in
  entry 0 and a new block for the C attribute in entry 1.

## Regenerating

- `c_attrs_60.h5`: create `/d` with `H5Pset_attr_phase_change(dcpl, 8, 6)`
  and 60 `H5T_STD_I32LE` scalar attributes named `c_attr_%03d` with values
  `1000 + i`.
- `c_links_50.h5`: create dataset `/x` and group `/g`, then 50
  `H5Lcreate_hard(f, "/x", g, "l%03d", ...)` links.
- `go_attrs_300_c_appended.h5`: write `/d` with 300 int32 attributes through
  `CreateForWrite`, close, then in C open `/d` and create `c_extra_000` with
  `H5T_STD_I32LE`, value 1000.
