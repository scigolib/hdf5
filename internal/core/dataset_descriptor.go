package core

import (
	"fmt"
	"io"
	"math"

	"github.com/scigolib/hdf5/internal/utils"
)

// maxBTreeChunkBytes is the largest chunk a version 1 B-tree index can
// describe: its keys store the chunk size in 32 bits (H5Dchunk.c:1196-1199).
const maxBTreeChunkBytes uint64 = 0xFFFFFFFF

// DatasetDescriptor is the validated metadata of one dataset: its datatype,
// dataspace, storage layout and filter pipeline, parsed once from the object
// header and checked against each other and against the file before any read.
//
// It is the Go counterpart of the state the C library builds when a dataset is
// opened: H5D__open_oid (H5Dint.c:1766) reads the messages, and
// H5D__layout_oh_read (H5Dlayout.c:475) runs the layout's init callback, which
// validates the storage (H5D__contig_check, H5D__compact_init,
// H5D__chunk_init). Every later read works from that validated state; here
// every reader takes a descriptor instead of parsing messages itself, so no
// reader can reach storage bytes without the checks having run (ADR-004 §1).
//
// A descriptor is immutable after construction and safe for concurrent use.
// The accessors return the parsed messages; callers must not modify them.
type DatasetDescriptor struct {
	datatype       *DatatypeMessage
	dataspace      *DataspaceMessage
	layout         *DataLayoutMessage
	filterPipeline *FilterPipelineMessage

	// efl is the External File List: the storage lives in external raw data
	// files instead of the HDF5 file (H5D_LOPS_EFL); nil for other datasets.
	efl *ExternalFileList

	// fill is the fill value message 0x0005, else 0x0004, else the default
	// (H5Dint.c:1779-1829); never nil.
	fill *FillValueMessage

	nelmts   uint64 // Number of elements in the dataspace, overflow-checked.
	elemSize uint64 // Datatype size in bytes, never zero.

	// dataBytes is nelmts × elemSize, overflow-checked. For contiguous and
	// compact layouts it is also the size of storage that exists in the file.
	dataBytes uint64

	// chunkBytes is the byte size of one chunk (the product of all chunk
	// dimensions, the last of which is the element size); zero unless chunked.
	chunkBytes uint64
}

// NewDatasetDescriptor parses and validates the dataset messages of an object
// header. It is the only constructor: readers obtain storage bytes only through
// a descriptor it returned.
//
// The first message of each type is used, as H5O_msg_read does. Errors caused
// by metadata that contradicts the file or the format wrap utils.ErrCorrupt;
// a decoder error (for example an unsupported datatype) is passed through with
// context, not reclassified.
func NewDatasetDescriptor(r io.ReaderAt, header *ObjectHeader, sb *Superblock) (*DatasetDescriptor, error) {
	if header == nil || sb == nil {
		return nil, fmt.Errorf("dataset descriptor: object header and superblock are required")
	}

	msgs, err := findDatasetMessages(header)
	if err != nil {
		return nil, err
	}

	// A committed datatype is resolved here, so every reader sees a plain
	// datatype (H5O__shared_decode, H5Oshared.c:289).
	datatype, err := ResolveDatatypeHeaderMessage(r, sb, msgs.datatype)
	if err != nil {
		return nil, fmt.Errorf("failed to parse datatype: %w", err)
	}

	// The dataspace and the filter pipeline are sharable message classes too
	// (H5Osdspace.c, H5Opline.c use H5Oshared.h); C writes them shared only
	// into the shared message heap, which messageBody reports as unsupported.
	dataspaceBody, err := messageBody(r, sb, msgs.dataspace)
	if err != nil {
		return nil, fmt.Errorf("failed to parse dataspace: %w", err)
	}

	dataspace, err := ParseDataspaceMessage(dataspaceBody)
	if err != nil {
		return nil, fmt.Errorf("failed to parse dataspace: %w", err)
	}

	layout, err := ParseDataLayoutMessage(msgs.layout.Data, sb)
	if err != nil {
		return nil, fmt.Errorf("failed to parse layout: %w", err)
	}

	var pipeline *FilterPipelineMessage
	if msgs.pipeline != nil {
		pipelineBody, bodyErr := messageBody(r, sb, msgs.pipeline)
		if bodyErr != nil {
			return nil, fmt.Errorf("failed to parse filter pipeline: %w", bodyErr)
		}

		pipeline, err = ParseFilterPipelineMessage(pipelineBody)
		if err != nil {
			return nil, fmt.Errorf("failed to parse filter pipeline: %w", err)
		}
	}

	fill, err := parseFillMessages(r, sb, msgs, datatype)
	if err != nil {
		return nil, fmt.Errorf("failed to parse fill value: %w", err)
	}

	efl, err := parseExternalFileMessage(r, sb, msgs.efl)
	if err != nil {
		return nil, fmt.Errorf("failed to parse external file list: %w", err)
	}

	d, err := buildDatasetDescriptor(r, sb, datatype, dataspace, layout, pipeline, efl)
	if err != nil {
		return nil, err
	}
	if fill != nil {
		d.fill = fill
	}

	return d, nil
}

// parseFillMessages decodes the new fill value message if the header has one,
// else the old one, as H5D__open_oid does (H5Dint.c:1779-1798); nil means
// neither is present and the default applies. Both classes are sharable.
func parseFillMessages(r io.ReaderAt, sb *Superblock, msgs *datasetMessages, datatype *DatatypeMessage) (*FillValueMessage, error) {
	switch {
	case msgs.fillNew != nil:
		body, err := messageBody(r, sb, msgs.fillNew)
		if err != nil {
			return nil, err
		}
		return ParseFillValueMessage(body)
	case msgs.fillOld != nil:
		body, err := messageBody(r, sb, msgs.fillOld)
		if err != nil {
			return nil, err
		}
		return ParseFillValueOldMessage(body, datatype.Size)
	default:
		return nil, nil //nolint:nilnil // No fill message: the caller keeps the default.
	}
}

// datasetMessages are the raw messages a dataset descriptor is built from.
type datasetMessages struct {
	datatype, dataspace, layout, pipeline *HeaderMessage
	fillNew, fillOld                      *HeaderMessage
	efl                                   *HeaderMessage
}

// findDatasetMessages picks the first message of each dataset type and
// requires the datatype, dataspace and layout; the filter pipeline is optional.
func findDatasetMessages(header *ObjectHeader) (*datasetMessages, error) {
	m := &datasetMessages{}

	for _, msg := range header.Messages {
		switch msg.Type {
		case MsgDatatype:
			m.datatype = firstMessage(m.datatype, msg)
		case MsgDataspace:
			m.dataspace = firstMessage(m.dataspace, msg)
		case MsgDataLayout:
			m.layout = firstMessage(m.layout, msg)
		case MsgFilterPipeline:
			m.pipeline = firstMessage(m.pipeline, msg)
		case MsgFillValue:
			m.fillNew = firstMessage(m.fillNew, msg)
		case MsgFillValueOld:
			m.fillOld = firstMessage(m.fillOld, msg)
		case MsgExternalFiles:
			m.efl = firstMessage(m.efl, msg)
		}
	}

	switch {
	case m.datatype == nil:
		return nil, fmt.Errorf("%w: datatype message not found", utils.ErrCorrupt)
	case m.dataspace == nil:
		return nil, fmt.Errorf("%w: dataspace message not found", utils.ErrCorrupt)
	case m.layout == nil:
		return nil, fmt.Errorf("%w: data layout message not found", utils.ErrCorrupt)
	}

	return m, nil
}

// firstMessage keeps the message already found, so the first occurrence of a
// type wins.
func firstMessage(found, msg *HeaderMessage) *HeaderMessage {
	if found != nil {
		return found
	}

	return msg
}

// parseExternalFileMessage parses the External File List message of a
// dataset, nil when the header has none. The list is used whenever the
// header has one (H5Dlayout.c:455-469).
func parseExternalFileMessage(r io.ReaderAt, sb *Superblock, msg *HeaderMessage) (*ExternalFileList, error) {
	if msg == nil {
		return nil, nil //nolint:nilnil // No message: no external storage, not an error.
	}

	body, err := messageBody(r, sb, msg)
	if err != nil {
		return nil, err
	}

	return ParseExternalFileList(r, sb, body)
}

// buildDatasetDescriptor validates parsed messages, including an External
// File List when efl is not nil, and builds the descriptor.
func buildDatasetDescriptor(
	r io.ReaderAt,
	sb *Superblock,
	datatype *DatatypeMessage,
	dataspace *DataspaceMessage,
	layout *DataLayoutMessage,
	pipeline *FilterPipelineMessage,
	efl *ExternalFileList,
) (*DatasetDescriptor, error) {
	if datatype == nil || dataspace == nil || layout == nil {
		return nil, fmt.Errorf("%w: dataset descriptor needs datatype, dataspace and layout", utils.ErrCorrupt)
	}

	// A zero-sized datatype cannot describe storage; C rejects it before any
	// size arithmetic (H5Dcontig.c:388, H5Dcompact.c:253).
	if datatype.Size == 0 {
		return nil, fmt.Errorf("%w: datatype size is zero", utils.ErrCorrupt)
	}

	nelmts, err := dataspaceElements(dataspace)
	if err != nil {
		return nil, err
	}

	elemSize := uint64(datatype.Size)

	// nelmts × dt_size, overflow-checked as C does by division
	// (H5Dcontig.c:392-396, H5Dcompact.c:262-266).
	dataBytes, err := utils.SafeMultiply(nelmts, elemSize)
	if err != nil {
		return nil, fmt.Errorf("%w: dataset size overflow: %d elements of %d bytes (size of dataset's storage overflowed)",
			utils.ErrCorrupt, nelmts, elemSize)
	}

	d := &DatasetDescriptor{
		datatype:       datatype,
		dataspace:      dataspace,
		layout:         layout,
		filterPipeline: pipeline,
		efl:            efl,
		fill:           defaultFillValue(layout.Class),
		nelmts:         nelmts,
		elemSize:       elemSize,
		dataBytes:      dataBytes,
	}

	// A version 3 or later contiguous layout stores its data size, and C
	// requires it to be nelmts × dt_size when it copies a layout
	// (H5Olayout.c:1061-1066); versions 1 and 2 store none and C computes the
	// size from the dataspace. C's read path does not repeat the check, which
	// would let a crafted file read as millions of fill-value elements sized
	// from the dataspace alone while the layout stores a few bytes. Applying
	// the rule here covers contiguous storage with and without an external
	// file list, before any layout callback or allocation runs.
	if layout.Class == LayoutContiguous && layout.Version >= 3 && layout.DataSize != dataBytes {
		return nil, fmt.Errorf("%w: contiguous layout stores %d bytes, but %d elements of %d bytes are %d bytes (H5Olayout.c:1065)",
			utils.ErrCorrupt, layout.DataSize, nelmts, elemSize, dataBytes)
	}

	if err := d.validateLayout(r, sb); err != nil {
		return nil, err
	}

	return d, nil
}

// validateLayout runs the storage validation of the layout class, as
// H5D__layout_oh_read (H5Dlayout.c:417) runs the class's init callback
// (H5Dlayout.c:475). An External File List replaces the layout's own callback
// (H5Dlayout.c:469, H5D__efl_init).
func (d *DatasetDescriptor) validateLayout(r io.ReaderAt, sb *Superblock) error {
	switch {
	case d.efl != nil:
		return d.validateExternal()
	case d.layout.Class == LayoutContiguous:
		return d.validateContiguous(r, sb)
	case d.layout.Class == LayoutCompact:
		return d.validateCompact()
	case d.layout.Class == LayoutChunked:
		if err := d.validateChunked(); err != nil {
			return fmt.Errorf("chunked layout (index at 0x%X): %w", d.layout.DataAddress, err)
		}

		return nil
	case d.layout.Class == LayoutVirtual:
		return fmt.Errorf("virtual dataset layout: %w", utils.ErrNotSupported)
	default:
		return fmt.Errorf("%w: unknown layout class %d", utils.ErrCorrupt, d.layout.Class)
	}
}

// dataspaceElements returns the number of elements a dataspace describes, the
// product of its dimensions checked for overflow. DataspaceMessage.TotalElements
// multiplies without a check, and a wrapped product would make every later
// bound meaningless.
func dataspaceElements(ds *DataspaceMessage) (uint64, error) {
	switch ds.Type {
	case DataspaceNull:
		return 0, nil
	case DataspaceScalar:
		return 1, nil
	case DataspaceSimple:
	default:
		return 0, fmt.Errorf("%w: unknown dataspace type %d", utils.ErrCorrupt, ds.Type)
	}

	total := uint64(1)
	for i, dim := range ds.Dimensions {
		var err error

		total, err = utils.SafeMultiply(total, dim)
		if err != nil {
			return 0, fmt.Errorf("%w: dataspace element count overflows at dimension %d", utils.ErrCorrupt, i)
		}
	}

	return total, nil
}

// validateContiguous mirrors H5D__contig_check (H5Dcontig.c:369-416): the
// storage must lie inside the file. The region is checked only when the
// address is defined; an unallocated dataset has no storage yet (C reads the
// fill value, H5Dcontig.c:399). The stored-size consistency of version 3+
// layouts is checked in buildDatasetDescriptor before the layout callbacks.
func (d *DatasetDescriptor) validateContiguous(r io.ReaderAt, sb *Superblock) error {
	if d.layout.DataAddress == undefinedAddress {
		return nil
	}

	if _, err := contigDataSize(r, sb, d.layout.DataAddress, d.nelmts, d.elemSize, "contiguous dataset storage"); err != nil {
		return fmt.Errorf("%w: %w", utils.ErrCorrupt, err)
	}

	return nil
}

// validateExternal mirrors H5D__efl_init (H5Defl.c:177-217): the dataset's
// nelmts × dt_size bytes must fit in the external storage, whose total size
// must not overflow (H5O_efl_total_size); violations wrap utils.ErrCorrupt.
// The layout's own address is ignored, as C ignores it.
//
// Deviation, stricter: C uses the external files whatever the layout class
// (H5Dlayout.c:455-469), but its writer only creates them for contiguous
// datasets (H5Pset_external makes the layout contiguous). An External File
// List on any other layout is refused here as corrupt.
func (d *DatasetDescriptor) validateExternal() error {
	if d.layout.Class != LayoutContiguous {
		return fmt.Errorf("%w: external file list on a dataset with layout class %d, not contiguous",
			utils.ErrCorrupt, d.layout.Class)
	}
	if len(d.efl.Slots) == 0 {
		return fmt.Errorf("%w: external file list has no slots in use", utils.ErrCorrupt)
	}

	total, err := d.efl.TotalSize()
	if err != nil {
		return err
	}
	if total != ExternalUnlimited && d.dataBytes > total {
		return fmt.Errorf("%w: dataspace size %d exceeds external storage size %d (H5Defl.c:211-212)",
			utils.ErrCorrupt, d.dataBytes, total)
	}

	return nil
}

// validateCompact mirrors H5D__compact_init (H5Dcompact.c:253-270): the data
// stored in the layout message must be exactly nelmts × dt_size bytes. A
// mismatch would let a reader index past the buffer or return short data.
func (d *DatasetDescriptor) validateCompact() error {
	stored := uint64(len(d.layout.CompactData))
	if stored != d.dataBytes {
		return fmt.Errorf("%w: size of compact dataset's data buffer (%d bytes) doesn't match size of dataset data (%d bytes)",
			utils.ErrCorrupt, stored, d.dataBytes)
	}

	return nil
}

// validateChunked mirrors H5D__chunk_set_sizes and H5D__chunk_init:
//   - the chunk grid has one dimension more than the dataspace, the last being
//     the element size in bytes (H5Dchunk.c:909-913 writes it so), and that last
//     dimension must equal the datatype size (H5Dchunk.c:827-831);
//   - every chunk dimension is positive (H5Dchunk.c:1159, also checked when the
//     layout message is parsed);
//   - the chunk's byte size is the product of all dimensions, computed in 64
//     bits with an overflow check (H5Dchunk.c:861-873);
//   - with a version 1 B-tree index a chunk must be below 4 GB
//     (H5Dchunk.c:1196-1199).
//
// Deviation: the chunk size is also capped at utils.MaxChunkSize (1 GB), the
// ADR-003 bound. A reader allocates a whole chunk at once, and Go cannot
// recover from a failed allocation the way C recovers from malloc returning
// NULL.
func (d *DatasetDescriptor) validateChunked() error {
	rank := len(d.dataspace.Dimensions)
	dims := d.layout.ChunkSize

	if d.dataspace.Type != DataspaceSimple || rank == 0 {
		return fmt.Errorf("%w: chunked layout needs a simple dataspace of rank 1 or more", utils.ErrCorrupt)
	}

	if len(dims) != rank+1 {
		return fmt.Errorf("%w: chunked layout has %d dimensions, the dataspace rank %d needs %d",
			utils.ErrCorrupt, len(dims), rank, rank+1)
	}

	if dims[rank] != d.elemSize {
		return fmt.Errorf("%w: stored datatype size in chunk layout (%d) does not match datatype description (%d)",
			utils.ErrCorrupt, dims[rank], d.elemSize)
	}

	chunkBytes := uint64(1)
	for i, dim := range dims {
		if dim == 0 {
			return fmt.Errorf("%w: chunk dimension %d is zero", utils.ErrCorrupt, i)
		}

		var err error

		chunkBytes, err = utils.SafeMultiply(chunkBytes, dim)
		if err != nil {
			return fmt.Errorf("%w: chunk size overflows at dimension %d", utils.ErrCorrupt, i)
		}
	}

	if d.layout.ChunkIndexType == ChunkIndexBTREE && chunkBytes > maxBTreeChunkBytes {
		return fmt.Errorf("%w: chunk size %d must be < 4GB with v1 b-tree index", utils.ErrCorrupt, chunkBytes)
	}

	if chunkBytes > utils.MaxChunkSize {
		return fmt.Errorf("%w: chunk size %d exceeds the maximum %d", utils.ErrCorrupt, chunkBytes, utils.MaxChunkSize)
	}

	d.chunkBytes = chunkBytes

	return nil
}

// Datatype returns the dataset's parsed datatype message.
func (d *DatasetDescriptor) Datatype() *DatatypeMessage { return d.datatype }

// Dataspace returns the dataset's parsed dataspace message.
func (d *DatasetDescriptor) Dataspace() *DataspaceMessage { return d.dataspace }

// Layout returns the dataset's parsed data layout message.
func (d *DatasetDescriptor) Layout() *DataLayoutMessage { return d.layout }

// FilterPipeline returns the dataset's filter pipeline, or nil when it has none.
func (d *DatasetDescriptor) FilterPipeline() *FilterPipelineMessage { return d.filterPipeline }

// ContiguousAllocated reports whether the dataset is contiguous with storage
// in the file; false for unallocated contiguous storage, which reads as the
// fill value (FillUnallocated). Other layouts report true, and so does
// external storage, which C always treats as allocated
// (H5D__efl_is_space_alloc, H5Defl.c:227-236).
func (d *DatasetDescriptor) ContiguousAllocated() bool {
	return d.efl != nil || d.layout.Class != LayoutContiguous || d.layout.DataAddress != undefinedAddress
}

// ExternalFiles returns the dataset's External File List, or nil when its
// storage is in the HDF5 file. Such a dataset is read through
// ExternalFileList.Reader, never at the layout's address.
func (d *DatasetDescriptor) ExternalFiles() *ExternalFileList { return d.efl }

// Dims returns the dataspace dimensions (empty for scalar and null dataspaces).
func (d *DatasetDescriptor) Dims() []uint64 { return d.dataspace.Dimensions }

// ChunkDims returns the chunk dimensions without the trailing element-size
// dimension, or nil for a dataset that is not chunked.
func (d *DatasetDescriptor) ChunkDims() []uint64 {
	if d.layout.Class != LayoutChunked {
		return nil
	}

	return d.layout.ChunkSize[:len(d.dataspace.Dimensions)]
}

// StorageSize returns nelmts × element size in bytes. For contiguous and
// compact layouts this is the storage the descriptor validated in the file.
func (d *DatasetDescriptor) StorageSize() uint64 { return d.dataBytes }

// ChunkGrid returns the number of chunks along each dataspace dimension,
// ceil(dims[i] / chunkDims[i]), or nil for a dataset that is not chunked.
func (d *DatasetDescriptor) ChunkGrid() []uint64 {
	if d.layout.Class != LayoutChunked {
		return nil
	}

	dims := d.dataspace.Dimensions
	grid := make([]uint64, len(dims))
	for i, dim := range dims {
		c := d.layout.ChunkSize[i]
		grid[i] = dim / c
		if dim%c != 0 {
			grid[i]++
		}
	}

	return grid
}

// iterateBTreeV1 walks the dataset's version 1 chunk B-tree into the sink:
//   - the walk checks node levels and refuses to visit a node twice
//     (BTreeV1Node.walkChunks);
//   - the entry count is at most the number of chunks in the grid, and at most
//     what the file can hold (each entry occupies its own key and child
//     pointer on disk);
//   - every key lies inside the grid (the sink), and the element-size
//     coordinate is 0: the key holds the chunk's first element
//     (H5Dbtree.c:646 checks the alignment while decoding);
//   - a chunk is listed once (the sink). The keys of a chunk B-tree are
//     strictly increasing: C finds a chunk by comparing its offset with the
//     keys around it (H5D__btree_cmp3, H5Dbtree.c:324-360), so a coordinate
//     has one entry at most. A duplicate would let the readers count a chunk
//     twice and read a never-written chunk as zeros instead of the fill value
//     (review-068 finding 3). Deviation, stricter: C does not check this on
//     read, a lookup returns whichever duplicate it reaches.
//
// An undefined address is a dataset with no chunk written
// (H5D__btree_idx_is_space_alloc, H5Dbtree.c:950). Violations wrap
// utils.ErrCorrupt.
func (d *DatasetDescriptor) iterateBTreeV1(r io.ReaderAt, sb *Superblock, s *chunkSink) error {
	layout := d.layout
	if layout.DataAddress == undefinedAddress {
		return nil
	}

	ndims := len(layout.ChunkSize)
	budget := newBlockBudget(r, sb)
	root, err := parseBTreeV1Node(r, layout.DataAddress, sb.OffsetSize, ndims, layout.ChunkSize, budget)
	if err != nil {
		return fmt.Errorf("failed to parse chunk B-tree: %w", err)
	}

	maxEntries := s.maxEntries
	if limit := dataLimit(r, sb); limit > 0 {
		entryBytes := 8 + 8*uint64(ndims) + uint64(sb.OffsetSize) // Key (nbytes, mask, coordinates) and child.
		maxEntries = min(maxEntries, limit/entryBytes)
	}

	var onNode func(addr uint64) error
	if s.block != nil {
		nodeSize := chunkBTreeNodeSize(sb, ndims)
		onNode = func(addr uint64) error { return s.indexBlock(addr, nodeSize) }
	}

	rank := ndims - 1
	return root.walkChunks(r, sb.OffsetSize, layout.ChunkSize, maxEntries, budget, onNode, func(e ChunkEntry) error {
		if e.Key.Scaled[rank] != 0 {
			return fmt.Errorf("%w: chunk at 0x%X has a nonzero element-size coordinate", utils.ErrCorrupt, e.Address)
		}

		return s.add(e.Key.Scaled[:rank], e.Address, uint64(e.Key.Nbytes), e.Key.FilterMask)
	})
}

// chunkBTreeNodeSize is the size C allocates for every node of a version 1
// chunk B-tree, whatever its entry count: sizeof_rnode = H5B_SIZEOF_HDR +
// 2K child addresses + 2K+1 keys (H5B.c:111-114, :1676-1678), with K the
// file's chunk B-tree K and a key of 4 + 4 + ndims × 8 bytes, ndims counting
// the element-size dimension (H5Dbtree.c:774-776). H5B_delete frees each node
// at this size (H5B.c:1580-1638). ndims <= 33 and K < 2^16 keep it small.
func chunkBTreeNodeSize(sb *Superblock, ndims int) uint64 {
	os := uint64(sb.OffsetSize)
	twoK := 2 * uint64(sb.ChunkInternalK)
	rkey := 4 + 4 + 8*uint64(ndims) //nolint:gosec // G115: ndims is a layout rank, at most 33.

	return 4 + 4 + 2*os + twoK*os + (twoK+1)*rkey
}

// ChunkBytes returns the byte size of one chunk (the product of the chunk
// dimensions, element size included), or 0 for a dataset that is not chunked.
// A valid filter pipeline decodes every chunk to exactly this size.
func (d *DatasetDescriptor) ChunkBytes() uint64 { return d.chunkBytes }

// NumElements returns the number of elements in the dataspace.
func (d *DatasetDescriptor) NumElements() uint64 { return d.nelmts }

// ElementSize returns the datatype size in bytes; it is never zero.
func (d *DatasetDescriptor) ElementSize() uint64 { return d.elemSize }

// ResultSize returns the byte size of the raw buffer holding nelmts elements of
// this dataset. It is the one place a dataset reader sizes a result from file
// metadata (ADR-004 §1); a guard test rejects any other allocation sized from
// an element size.
//
// resultElemSize is the in-memory cost of one element of what the reader
// returns (ResultFloat64 for []float64, CompoundResultSize for compound maps,
// …). A read allocates both the raw buffer and that result, so both are
// bounded:
//   - chunked data can legitimately be larger than the file, because unwritten
//     chunks read as the fill value (H5Dchunk.c:3041-3046), so no file-derived
//     bound is correct: the larger of nelmts × elemSize and
//     nelmts × resultElemSize must fit the caller's read limit (ErrLimit);
//   - contiguous and compact data exists in the file, and the descriptor
//     validated its size against it. A conversion of up to maxFreeConversion
//     times the measured bytes (Read's []float64 of a uint8 dataset) is
//     accepted as bounded by the file; a larger result (compound maps cost tens
//     of times their raw bytes) must fit the read limit as well.
//
// Both sizes must also fit in int on this platform; on a 32-bit target that is
// what stops a []float64 larger than the address space (ErrLimit).
//
// C never sizes the result of H5Dread, the caller passes the buffer; this
// library allocates on the caller's behalf and a failed Go allocation cannot be
// recovered, which is why the limit exists (ADR-003, ADR-004).
func (d *DatasetDescriptor) ResultSize(nelmts, resultElemSize, limit uint64) (int, error) {
	if nelmts > d.nelmts {
		return 0, fmt.Errorf("selection of %d elements exceeds the dataset's %d elements", nelmts, d.nelmts)
	}

	// No overflow: nelmts ≤ d.nelmts, and d.nelmts × elemSize was checked when
	// the descriptor was built.
	size := nelmts * d.elemSize

	// A product that overflows is certainly over any limit.
	converted, err := utils.SafeMultiply(nelmts, resultElemSize)
	if err != nil {
		converted = math.MaxUint64
	}
	needed := max(size, converted)

	// Unallocated contiguous storage was not checked against the file
	// (H5Dcontig.c:399): it reads as the fill value, so like chunked data its
	// size is bounded by nothing in the file, only by the read limit. External
	// storage is not in the file either, and bytes past the end of an external
	// file read as zeros (H5Defl.c:376-381), so the files bound nothing.
	limited := d.layout.Class == LayoutChunked || !d.ContiguousAllocated() || d.efl != nil ||
		converted/maxFreeConversion > size
	if limited && needed > limit {
		return 0, fmt.Errorf("%w: reading %d elements needs %d bytes, more than the read limit of %d bytes; "+
			"raise it with (*hdf5.File).SetReadLimit", utils.ErrLimit, nelmts, needed, limit)
	}

	if needed > uint64(math.MaxInt) {
		return 0, fmt.Errorf("%w: reading %d elements needs %d bytes, more than this platform can address",
			utils.ErrLimit, nelmts, needed)
	}

	return int(size), nil //nolint:gosec // G115: size ≤ needed ≤ math.MaxInt, checked above.
}

// maxFreeConversion is the largest result-to-storage ratio accepted for data
// that exists in the file without consulting the read limit: Read's 8-byte
// float64 per 1-byte integer.
const maxFreeConversion = 8

// In-memory cost of one element of each reader's result, for ResultSize. They
// count the slice element; string and byte-slice contents are copies of raw
// bytes the raw size already counts. Heap-referenced (variable-length) data is
// counted as it is dereferenced (heapReader).
const (
	ResultFloat64 uint64 = 8  // float64.
	ResultString  uint64 = 16 // String header.
	ResultBytes   uint64 = 24 // []byte header.
)

// Cost model of one compound element (CompoundValue, a map[string]any),
// measured with runtime.MemStats.TotalAlloc on 20,000-element reads with Go
// 1.27 (TASK-062 review): 352 B for one float64 member, 408 B for eight,
// 2,273 B for sixteen, 4,736 B for thirty-two (about 148 B per member once
// the map outgrows its first group of eight); a 16-byte string member adds its
// bytes plus a 16-byte header. The constants are upper bounds of those
// measurements, so the estimate never undercounts.
const (
	compoundMapBase  uint64 = 384 // Slice element, map header and first group.
	compoundPerEntry uint64 = 160 // Key, slot share and growth per member.
	compoundBoxed    uint64 = 8   // A numeric value boxed in an interface.
	compoundStrHead  uint64 = 16  // String header of a string member.
	compoundSlice    uint64 = 24  // Slice header of an array member.
	compoundIface    uint64 = 16  // Interface slot of an []interface{} element.
)

// CompoundResultSize returns the in-memory cost of one decoded element of
// compound type ct: the map, one entry per member, and each member's value,
// recursively for nested compounds. Variable-length members count only their
// headers here; their heap bytes are counted when they are dereferenced.
func CompoundResultSize(ct *CompoundType) uint64 {
	total := compoundMapBase
	for _, m := range ct.Members {
		total += compoundPerEntry + memberResultSize(m.Type)
	}

	return total
}

// memberResultSize is the cost of one decoded member value.
func memberResultSize(dt *DatatypeMessage) uint64 {
	switch {
	case dt == nil:
		return compoundBoxed
	case dt.IsCompound():
		nested, err := ParseCompoundType(dt)
		if err != nil {
			return compoundMapBase // Decoding will fail on the same error.
		}
		return CompoundResultSize(nested)
	case dt.IsFixedString():
		return compoundStrHead + uint64(dt.Size)
	case dt.IsVariableString():
		return compoundStrHead
	case dt.Class == DatatypeArray && dt.Base != nil:
		// A slice header plus one slot per element: a typed numeric slice costs
		// at most 8 bytes per element, an []interface{} 16 plus the element's
		// own value. Count is capped by the 32-bit array size (each element
		// takes at least one byte; decoding rejects a mismatch), so the
		// product below cannot overflow uint64; the dimension product itself
		// saturates instead of wrapping.
		count := uint64(1)
		for _, d := range dt.ArrayDims {
			var err error
			if count, err = utils.SafeMultiply(count, uint64(d)); err != nil {
				count = math.MaxUint64
				break
			}
		}
		perElem := max(uint64(dt.Base.Size), 1)
		count = min(count, uint64(dt.Size)/perElem)
		return compoundSlice + count*(compoundIface+memberResultSize(dt.Base))
	default:
		return compoundBoxed
	}
}
