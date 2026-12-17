# Example 04: Variable-Length Strings

> **Reading a compound dataset whose string member is stored in the Global Heap**

## What This Example Demonstrates

- Opening a file with variable-length strings (`testdata/vlen_strings.h5`)
- Reading a compound dataset with `Dataset.ReadCompound`
- Resolving variable-length string members through the Global Heap

## Quick Start

Run from the `examples/` directory:

```bash
go run ./04-vlen-strings
```

## What You'll See

```
Opening HDF5 file with variable-length strings: ../testdata/vlen_strings.h5

File opened successfully. Superblock version: 0
Offset size: 8 bytes
Length size: 8 bytes

=== Dataset: /compound_with_vlen ===
Address: 0x320
  [0] id=1 name="Alice" value=3.14
  [1] id=2 name="Bob" value=2.71
  [2] id=3 name="Charlie Brown" value=1.41
  [3] id=4 name="" value=0
  [4] id=5 name="This is a very long string to test heap storage" value=9.99
```

The dataset type is `{ int32 id; vlen string name; float64 value }`. `ReadCompound` returns one
`map[string]interface{}` per record; the variable-length `name` member comes back as a Go `string`.

## How a Variable-Length String Is Stored

The string bytes live in a **Global Heap** collection shared by the file. In a dataset record the
member is a fixed-size descriptor:

| Bytes | Meaning |
|-------|---------|
| 0–3 | string length in bytes (little-endian, no terminator) |
| next `offset_size` bytes (8 in this file) | Global Heap collection address |
| next 4 bytes | object index inside that collection |

For example, the first record has length `5`, heap address `0x88C` and object index `1`; object 1
of the collection at `0x88C` is the five bytes `Alice`. An empty string is an object of size 0; a
null reference has heap address 0.

This layout is the same for variable-length sequences and strings on disk (HDF5 C library:
`H5Tvlen.c`, `H5T__vlen_disk_read`). The reader checks that the declared length matches the heap
object size and reports a truncated or inconsistent record as `hdf5.ErrCorrupt`.

## Practical Notes

- `ReadVLenBytes` reads a dataset whose own type is variable-length and returns one `[]byte` per
  element (`string(b)` gives the Go string). `ReadCompound` handles variable-length string members
  inside compound datasets.
- `ReadStrings` reads fixed-length string datasets only.
- The library reads compound datasets with variable-length string members; writing a compound with
  a variable-length member is not supported yet.

## Next Steps

- **[Example 05](../05-comprehensive/)** — object tree and dataset information
- **[Datatypes Guide](../../docs/guides/DATATYPES.md)** — compound and string type details
- **[Reading Data Guide](../../docs/guides/READING_DATA.md)** — reading datasets and attributes
