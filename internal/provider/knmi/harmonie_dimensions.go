// SPDX-License-Identifier: MIT

package knmi

import (
	"encoding/binary"
	"fmt"

	"github.com/scigolib/hdf5"
)

// checkHarmonieDimensions reads the HDF5 vlen sequences in DIMENSION_LIST.
// The library exposes their metadata and bytes, but does not decode non-string
// vlen attributes. Each sequence must contain exactly one object reference.
func checkHarmonieDimensions(file *hdf5.File, raw []byte, field *hdf5.Dataset, index *objectIndex, names []string) error {
	attrs, err := field.Attributes()
	if err != nil {
		return fmt.Errorf("read DIMENSION_LIST: %w", err)
	}
	sb := file.Superblock()
	offset, length := int(sb.OffsetSize), int(sb.LengthSize)
	if (offset != 2 && offset != 4 && offset != 8) || (length != 2 && length != 4 && length != 8) {
		return fmt.Errorf("DIMENSION_LIST: unsupported HDF5 address/length widths %d/%d", offset, length)
	}
	base, eof := sb.BaseAddress, sb.EOFAddress
	if base > eof || eof > uint64(len(raw)) {
		return fmt.Errorf("DIMENSION_LIST: invalid file address space")
	}
	raw = raw[base:eof]
	found := false
	for _, attr := range attrs {
		if attr.Name != "DIMENSION_LIST" {
			continue
		}
		if found {
			return fmt.Errorf("DIMENSION_LIST occurs more than once")
		}
		found = true
		// HDF5 datatype classes 9 and 7 are vlen and reference. Class
		// bitfield zero selects a sequence and an object reference respectively.
		dt := attr.Datatype
		if dt == nil || dt.Class != 9 || dt.ClassBitField&15 != 0 || dt.Size != uint32(offset+8) ||
			dt.Base == nil || dt.Base.Class != 7 || dt.Base.ClassBitField&15 != 0 ||
			(dt.Base.Size != uint32(offset) && dt.Base.Size != 8) ||
			attr.Dataspace == nil || len(attr.Dataspace.Dimensions) != 1 || attr.Dataspace.Dimensions[0] != uint64(len(names)) ||
			len(attr.Data) < len(names)*(offset+8) {
			return fmt.Errorf("DIMENSION_LIST is not one sequence of object references per dimension")
		}
		for i, name := range names {
			entry := attr.Data[i*(offset+8):][:offset+8]
			if binary.LittleEndian.Uint32(entry[:4]) != 1 {
				return fmt.Errorf("DIMENSION_LIST dimension %d must have exactly one reference", i)
			}
			address := hdf5Number(entry[4 : 4+offset])
			id := binary.LittleEndian.Uint32(entry[4+offset:])
			target, err := harmonieHeapReference(raw, address, id, length, int(dt.Base.Size))
			if err != nil {
				return fmt.Errorf("DIMENSION_LIST dimension %d: %w", i, err)
			}
			axis, ok := harmonieDataset(index, name)
			if target >= uint64(len(raw)) || !ok || target != axis.Address() {
				return fmt.Errorf("DIMENSION_LIST dimension %d does not reference %s", i, name)
			}
		}
	}
	if !found {
		return fmt.Errorf("missing DIMENSION_LIST")
	}
	return nil
}

func hdf5Number(b []byte) uint64 {
	if len(b) == 2 {
		return uint64(binary.LittleEndian.Uint16(b))
	}
	if len(b) == 4 {
		return uint64(binary.LittleEndian.Uint32(b))
	}
	return binary.LittleEndian.Uint64(b)
}

// A vlen value points to an object in a global heap collection. Bound every
// offset by the original input, including the collection's declared size.
func harmonieHeapReference(raw []byte, address uint64, id uint32, length, referenceSize int) (uint64, error) {
	if address > uint64(len(raw)) || uint64(len(raw))-address < uint64(8+length) || id == 0 {
		return 0, fmt.Errorf("invalid global heap reference")
	}
	heap := raw[address:]
	if string(heap[:4]) != "GCOL" || heap[4] != 1 {
		return 0, fmt.Errorf("invalid global heap header")
	}
	size := hdf5Number(heap[8 : 8+length])
	if size < uint64(8+length) || size > uint64(len(heap)) || size%8 != 0 {
		return 0, fmt.Errorf("invalid global heap size")
	}
	heap = heap[:size]
	headerSize := (8 + length + 7) &^ 7
	pos := headerSize
	var target uint64
	found := false
	for pos+headerSize <= len(heap) {
		objectID := binary.LittleEndian.Uint16(heap[pos:])
		objectSize := hdf5Number(heap[pos+8 : pos+8+length])
		if objectID == 0 {
			if objectSize != uint64(len(heap)-pos) {
				return 0, fmt.Errorf("invalid global heap free space")
			}
			break
		}
		start := pos + headerSize
		if objectSize > uint64(len(heap)-start) {
			return 0, fmt.Errorf("invalid global heap object size")
		}
		if uint32(objectID) == id {
			if found {
				return 0, fmt.Errorf("duplicate global heap object %d", id)
			}
			if objectSize != uint64(referenceSize) {
				return 0, fmt.Errorf("invalid object reference size %d", objectSize)
			}
			target = hdf5Number(heap[start : start+referenceSize])
			found = true
		}
		aligned := (objectSize + 7) &^ 7
		if aligned > uint64(len(heap)-start) {
			return 0, fmt.Errorf("invalid global heap object padding")
		}
		pos = start + int(aligned)
	}
	if !found {
		return 0, fmt.Errorf("global heap object %d is missing", id)
	}
	return target, nil
}
