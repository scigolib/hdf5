package hdf5

import (
	"errors"
	"fmt"

	"github.com/scigolib/hdf5/internal/structures"
)

// markPartialWrite records a *structures.PartialWriteError on fw once: the
// change published the fractal heap and then failed to write a later structure
// (name index, creation-order index or object header patch). From then on the
// in-memory state may not match the file, so checkWritable refuses every
// attribute and link mutation until the file is closed and reopened.
func (fw *FileWriter) markPartialWrite(err error) {
	if fw.partialWrite != nil {
		return
	}
	var partial *structures.PartialWriteError
	if errors.As(err, &partial) {
		fw.partialWrite = err
	}
}

// checkWritable refuses a mutation on a FileWriter whose earlier change ended
// in a partial write. The sticky error wraps the first partial-write error so
// callers can still inspect its cause with errors.As and errors.Is.
func (fw *FileWriter) checkWritable() error {
	if fw.partialWrite == nil {
		return nil
	}
	return fmt.Errorf("file writer is unusable after an earlier partial write; close and reload the file: %w", fw.partialWrite)
}

// densePlanWriter returns the structures.Writer that dense attribute and link
// write plans write through: fw.writer, or the fault-injection override tests
// set on the FileWriter.
func (fw *FileWriter) densePlanWriter() structures.Writer {
	if fw.testPlanWriter != nil {
		return fw.testPlanWriter
	}
	return fw.writer
}
