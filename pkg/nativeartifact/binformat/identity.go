package binformat

import (
	"encoding/binary"
	"encoding/hex"
)

// ELFGNUBuildID decodes the GNU build ID from a little-endian ELF note section.
func ELFGNUBuildID(data []byte) (string, error) {
	for offset := uint64(0); offset < uint64(len(data)); {
		if !Within(offset, 12, uint64(len(data))) {
			return "", reject("truncated ELF note")
		}
		header := data[offset : offset+12]
		nameSize, descSize := uint64(binary.LittleEndian.Uint32(header[:4])), uint64(binary.LittleEndian.Uint32(header[4:8]))
		nameOffset := offset + 12
		descOffset := nameOffset + (nameSize+3)&^uint64(3)
		if !Within(nameOffset, nameSize, uint64(len(data))) || !Within(descOffset, descSize, uint64(len(data))) {
			return "", reject("ELF note length exceeds file")
		}
		if binary.LittleEndian.Uint32(header[8:12]) == 3 && string(data[nameOffset:nameOffset+nameSize]) == "GNU\x00" {
			return hex.EncodeToString(data[descOffset : descOffset+descSize]), nil
		}
		offset = descOffset + (descSize+3)&^uint64(3)
	}
	return "", reject("GNU build ID note missing")
}
