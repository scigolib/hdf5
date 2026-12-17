package main

import (
	"fmt"
	"log"

	"github.com/scigolib/hdf5"
)

func main() {
	filename := "../testdata/vlen_strings.h5"

	fmt.Printf("Opening HDF5 file with variable-length strings: %s\n\n", filename)

	file, err := hdf5.Open(filename)
	if err != nil {
		log.Fatal("Failed to open file:", err)
	}
	defer func() { _ = file.Close() }()

	fmt.Printf("File opened successfully. Superblock version: %d\n", file.SuperblockVersion())
	fmt.Printf("Offset size: %d bytes\n", file.Superblock().OffsetSize)
	fmt.Printf("Length size: %d bytes\n\n", file.Superblock().LengthSize)

	// Walk through datasets
	file.Walk(func(path string, obj hdf5.Object) {
		ds, ok := obj.(*hdf5.Dataset)
		if !ok {
			return
		}

		fmt.Printf("=== Dataset: %s ===\n", path)
		fmt.Printf("Address: 0x%X\n", ds.Address())

		records, err := ds.ReadCompound()
		if err != nil {
			log.Printf("Failed to read %s: %v", path, err)
			return
		}
		for i, record := range records {
			fmt.Printf("  [%d] id=%v name=%q value=%v\n",
				i, record["id"], record["name"], record["value"])
		}
	})
}
