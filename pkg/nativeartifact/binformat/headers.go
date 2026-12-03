// Package binformat validates native binary envelopes before decoding DWARF.
package binformat

import (
	"encoding/binary"
	"strings"

	"github.com/fuseone-io/fusescope/pkg/errors"
)

type Limits struct {
	MaxFile, MaxDecoded    uint64
	MaxHeaders, MaxEntries int
}

func reject(format string, args ...any) error {
	return errors.NewInvalidInputf(errors.CodeInvalidInput, format, args...)
}

// Within checks whether an offset and size fit without integer overflow.
func Within(offset, size, length uint64) bool { return offset <= length && size <= length-offset }

// Preflight validates the file size and native header tables before decoding.
func Preflight(data []byte, budget Limits) (string, error) {
	if uint64(len(data)) > budget.MaxFile {
		return "", reject("file budget exceeded")
	}
	if len(data) < 4 {
		return "", reject("truncated magic")
	}
	switch string(data[:4]) {
	case "\x7fELF":
		return "elf", CheckELF(data, budget)
	case "\xcf\xfa\xed\xfe":
		return "macho", checkMachO(data, budget)
	default:
		return "", reject("unsupported format: only little-endian ELF32/ELF64 and thin Mach-O64")
	}
}

// CheckELF validates section and program headers before opening an ELF.
func CheckELF(data []byte, budget Limits) error {
	layout, err := elfLayoutFor(data)
	if err != nil {
		return err
	}
	length := uint64(len(data))
	shoff, phoff := layout.word(data[layout.shoff:]), layout.word(data[layout.phoff:])
	order := binary.LittleEndian
	shnum, phnum := int(order.Uint16(data[layout.shnum:])), int(order.Uint16(data[layout.phnum:]))
	if shnum == 0 || shnum > budget.MaxHeaders || phnum > budget.MaxHeaders || uint64(order.Uint16(data[layout.shnum-2:])) != layout.sectionSize || (phnum > 0 && uint64(order.Uint16(data[layout.phnum-2:])) != layout.programSize) {
		return reject("unsupported ELF header count/entry size, including extended numbering")
	}
	if !Within(shoff, uint64(shnum)*layout.sectionSize, length) || !Within(phoff, uint64(phnum)*layout.programSize, length) {
		return reject("ELF headers exceed file size")
	}
	var decoded uint64
	for i := 0; i < shnum; i++ {
		header := data[shoff+uint64(i)*layout.sectionSize : shoff+uint64(i+1)*layout.sectionSize]
		kind, flags := order.Uint32(header[4:8]), layout.word(header[8:])
		offset, size := layout.word(header[layout.sectionOffset:]), layout.word(header[layout.sectionOffset+layout.wordSize:])
		if kind != 8 {
			if !Within(offset, size, length) {
				return reject("ELF section exceeds file size")
			}
			if flags&0x800 != 0 {
				if size < layout.compressionSize || order.Uint32(data[offset:offset+4]) != 1 {
					return reject("only ELF zlib compression is supported")
				}
				size = layout.word(data[offset+layout.wordSize:])
			}
		}
		if size > budget.MaxDecoded || decoded > budget.MaxDecoded-size {
			return reject("decoded section budget exceeded")
		}
		decoded += size
	}
	for i := 0; i < phnum; i++ {
		header := data[phoff+uint64(i)*layout.programSize : phoff+uint64(i+1)*layout.programSize]
		offset, size := layout.word(header[layout.programOffset:]), layout.word(header[layout.programFileSize:])
		if size > 0 && !Within(offset, size, length) {
			return reject("ELF segment exceeds file size")
		}
	}
	return nil
}

func checkMachO(data []byte, budget Limits) error {
	if len(data) < 32 {
		return reject("truncated Mach-O64 header")
	}
	order := binary.LittleEndian
	count, size := order.Uint32(data[16:20]), uint64(order.Uint32(data[20:24]))
	if uint64(count) > uint64(budget.MaxHeaders) || !Within(32, size, uint64(len(data))) {
		return reject("Mach-O load commands exceed budget/file size")
	}
	end, offset := 32+size, uint64(32)
	var decoded, sectionCount uint64
	for i := uint32(0); i < count; i++ {
		if !Within(offset, 8, end) {
			return reject("truncated Mach-O load command")
		}
		kind, commandSize := order.Uint32(data[offset:offset+4]), uint64(order.Uint32(data[offset+4:offset+8]))
		if commandSize < 8 || !Within(offset, commandSize, end) {
			return reject("invalid Mach-O load command size")
		}
		command := data[offset : offset+commandSize]
		if err := checkMachOTables(kind, command, uint64(len(data)), budget); err != nil {
			return err
		}
		if kind == 0x19 {
			if err := checkMachOSegment(command, uint64(len(data)), budget, &decoded, &sectionCount); err != nil {
				return err
			}
		}
		offset += commandSize
	}
	if offset != end {
		return reject("Mach-O command count/size mismatch")
	}
	return nil
}

func checkMachOTables(kind uint32, command []byte, length uint64, budget Limits) error {
	order := binary.LittleEndian
	if kind == 2 { // LC_SYMTAB: debug/macho allocates from nsyms during NewFile.
		if len(command) < 24 {
			return reject("truncated Mach-O symbol command")
		}
		offset, count := uint64(order.Uint32(command[8:12])), uint64(order.Uint32(command[12:16]))
		stringsOffset, size := uint64(order.Uint32(command[16:20])), uint64(order.Uint32(command[20:24]))
		if count > uint64(budget.MaxEntries) || !Within(offset, count*16, length) || !Within(stringsOffset, size, length) {
			return reject("Mach-O symbol table exceeds budget/file")
		}
	}
	if kind == 11 {
		if len(command) < 80 {
			return reject("truncated Mach-O dynamic symbol command")
		}
		offset, count := uint64(order.Uint32(command[56:60])), uint64(order.Uint32(command[60:64]))
		if count > uint64(budget.MaxEntries) || !Within(offset, count*4, length) {
			return reject("Mach-O indirect symbols exceed budget/file")
		}
	}
	return nil
}

func checkMachOSegment(command []byte, length uint64, budget Limits, decoded, sectionCount *uint64) error {
	order := binary.LittleEndian
	if len(command) < 72 {
		return reject("truncated Mach-O segment")
	}
	sections := uint64(order.Uint32(command[64:68]))
	if sections > uint64(budget.MaxHeaders) || *sectionCount > uint64(budget.MaxHeaders)-sections || !Within(72, sections*80, uint64(len(command))) {
		return reject("Mach-O section count exceeds command/budget")
	}
	*sectionCount += sections
	for j := uint64(0); j < sections; j++ {
		header := command[72+j*80 : 72+(j+1)*80]
		name := strings.TrimRight(string(header[:16]), "\x00")
		if strings.HasPrefix(name, "__zdebug_") {
			return reject("compressed Mach-O is unsupported")
		}
		relocationOffset, count := uint64(order.Uint32(header[56:60])), uint64(order.Uint32(header[60:64]))
		if count > uint64(budget.MaxEntries) || !Within(relocationOffset, count*8, length) {
			return reject("Mach-O relocations exceed budget/file")
		}
		size, offset := order.Uint64(header[40:48]), uint64(order.Uint32(header[48:52]))
		kind := order.Uint32(header[64:68]) & 0xff
		if size > budget.MaxDecoded || *decoded > budget.MaxDecoded-size {
			return reject("Mach-O section budget exceeded")
		}
		*decoded += size
		if kind == 1 || kind == 12 || kind == 18 {
			continue
		}
		if !Within(offset, size, length) {
			return reject("Mach-O section exceeds file size")
		}
	}
	return nil
}
