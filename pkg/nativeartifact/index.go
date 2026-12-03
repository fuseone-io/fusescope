package nativeartifact

import (
	"bytes"
	"cmp"
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/nativeartifact/binformat"
)

const (
	nativeIndexVersion = 1
	maxDecodedBytes    = 32 << 20
	maxNativeHeaders   = 4096
	maxDWARFEntries    = 300000
	maxFunctionSpans   = 200000
	maxLineSpans       = 200000
)

var errInvalidSymbols = errors.MustNewCode("native_artifact_invalid_symbols")

type symbolIndex struct {
	Version   int64
	Names     []string
	Frames    []symbolFrame
	Functions []functionSpan
	Lines     []lineSpan
}

// Zero denotes a missing name or parent. Inline frames carry the location
// in their parent that called them. Line intervals carry execution locations.
type symbolFrame struct {
	Name, Parent, CallFile int
	CallLine               int64
}

type functionSpan struct {
	Low, High uint64
	Frame     int
}

type lineSpan struct {
	Low, High uint64
	File      int
	Line      int
}

func buildIndex(input []byte, key BinaryKey) (index *symbolIndex, err error) {
	defer func() {
		if recover() != nil {
			index = nil
			err = errors.NewInvalidInputf(errInvalidSymbols, "native symbol parser panic")
		}
	}()

	if !validKey(key) {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "invalid native binary identity")
	}
	format, err := binformat.Preflight(input, binformat.Limits{
		MaxFile: maxBinaryBytes, MaxDecoded: maxDecodedBytes, MaxHeaders: maxNativeHeaders, MaxEntries: maxDWARFEntries,
	})
	if err != nil {
		return nil, err
	}

	var data *dwarf.Data
	switch {
	case format == "elf" && key.Kind == KindDebugInfo:
		data, err = elfDWARF(input, key)
	case format == "macho" && key.Kind == KindDSYM:
		data, err = machODWARF(input, key)
	default:
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "native artifact kind does not match the file format")
	}
	if err != nil {
		return nil, err
	}
	return indexDWARF(data)
}

func elfDWARF(input []byte, key BinaryKey) (*dwarf.Data, error) {
	file, err := elf.NewFile(bytes.NewReader(input))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	switch {
	case file.Machine == elf.EM_AARCH64 && file.Class == elf.ELFCLASS64 && key.Architecture == "arm64":
	case file.Machine == elf.EM_ARM && file.Class == elf.ELFCLASS32 && key.Architecture == "arm":
	default:
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "unsupported or mismatched ELF architecture")
	}
	for _, section := range file.Sections {
		if strings.HasPrefix(section.Name, ".zdebug_") {
			return nil, errors.NewInvalidInputf(errInvalidSymbols, "legacy GNU compressed debug sections are unsupported")
		}
	}
	note := file.Section(".note.gnu.build-id")
	if note == nil {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "ELF build ID is missing")
	}
	contents, err := note.Data()
	if err != nil {
		return nil, err
	}
	buildID, err := binformat.ELFGNUBuildID(contents)
	if err != nil {
		return nil, err
	}
	if buildID != key.Identity {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "ELF build ID mismatch")
	}
	info := file.Section(".debug_info")
	if info == nil {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "ELF DWARF information is missing")
	}
	if err := checkDWARFUnits(info.Open(), info.Size); err != nil {
		return nil, err
	}
	return file.DWARF()
}

func machODWARF(input []byte, key BinaryKey) (*dwarf.Data, error) {
	file, err := macho.NewFile(bytes.NewReader(input))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	switch {
	case file.Cpu == macho.CpuArm64 && key.Architecture == "arm64":
	case file.Cpu == macho.CpuAmd64 && key.Architecture == "x86_64":
	default:
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "unsupported or mismatched Mach-O architecture")
	}
	var uuid string
	for _, load := range file.Loads {
		raw := load.Raw()
		if len(raw) == 24 && binary.LittleEndian.Uint32(raw[:4]) == 0x1b {
			if uuid != "" {
				return nil, errors.NewInvalidInputf(errInvalidSymbols, "duplicate Mach-O UUID")
			}
			uuid = hex.EncodeToString(raw[8:24])
		}
	}
	if uuid != key.Identity {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "Mach-O UUID mismatch")
	}
	info := file.Section("__debug_info")
	if info == nil {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "Mach-O DWARF information is missing")
	}
	if err := checkDWARFUnits(info.Open(), info.Size); err != nil {
		return nil, err
	}
	return file.DWARF()
}

func checkDWARFUnits(reader io.Reader, remaining uint64) error {
	if remaining == 0 {
		return errors.NewInvalidInputf(errInvalidSymbols, "empty DWARF information")
	}
	for remaining > 0 {
		var length uint32
		if err := binary.Read(reader, binary.LittleEndian, &length); err != nil {
			return err
		}
		unitLength, prefix := uint64(length), uint64(4)
		if length == 0xffffffff {
			if err := binary.Read(reader, binary.LittleEndian, &unitLength); err != nil {
				return err
			}
			prefix = 12
		} else if length >= 0xfffffff0 {
			return errors.NewInvalidInputf(errInvalidSymbols, "reserved DWARF unit length")
		}
		if unitLength < 2 || !binformat.Within(prefix, unitLength, remaining) {
			return errors.NewInvalidInputf(errInvalidSymbols, "DWARF unit exceeds the debug information section")
		}
		var version uint16
		if err := binary.Read(reader, binary.LittleEndian, &version); err != nil {
			return err
		}
		if version != 4 && version != 5 {
			return errors.NewInvalidInputf(errInvalidSymbols, "unsupported DWARF version")
		}
		if _, err := io.CopyN(io.Discard, reader, int64(unitLength-2)); err != nil {
			return err
		}
		remaining -= prefix + unitLength
	}
	return nil
}

type indexBuilder struct {
	index      symbolIndex
	names      map[string]int
	nameBytes  int
	references *dwarf.Reader
	resolved   map[dwarf.Offset]string
	lineFiles  []*dwarf.LineFile
}

func indexDWARF(data *dwarf.Data) (*symbolIndex, error) {
	builder := indexBuilder{
		index:      symbolIndex{Version: nativeIndexVersion, Names: []string{""}, Frames: []symbolFrame{{}}},
		names:      make(map[string]int),
		references: data.Reader(),
		resolved:   make(map[dwarf.Offset]string),
	}
	reader := data.Reader()
	var scopes []int
	frame := 0
	for visited := 0; ; visited++ {
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if visited >= maxDWARFEntries {
			return nil, errors.NewInvalidInputf(errInvalidSymbols, "DWARF entry budget exceeded")
		}
		if entry.Tag == 0 {
			if len(scopes) == 0 {
				return nil, errors.NewInvalidInputf(errInvalidSymbols, "invalid DWARF child termination")
			}
			frame, scopes = scopes[len(scopes)-1], scopes[:len(scopes)-1]
			continue
		}
		if entry.Children {
			scopes = append(scopes, frame)
		}
		switch entry.Tag {
		case dwarf.TagCompileUnit:
			if err := builder.addLines(data, entry); err != nil {
				return nil, err
			}
		case dwarf.TagSubprogram, dwarf.TagInlinedSubroutine:
			if entry.Children {
				frame, err = builder.addFunction(data, entry, frame)
			} else {
				_, err = builder.addFunction(data, entry, frame)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if len(scopes) != 0 || len(builder.index.Functions) == 0 {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "DWARF function information is incomplete")
	}
	slices.SortStableFunc(builder.index.Functions, func(a, b functionSpan) int { return cmp.Compare(a.Low, b.Low) })
	slices.SortStableFunc(builder.index.Lines, func(a, b lineSpan) int { return cmp.Compare(a.Low, b.Low) })
	return &builder.index, nil
}

func (builder *indexBuilder) addFunction(data *dwarf.Data, entry *dwarf.Entry, parent int) (int, error) {
	ranges, err := data.Ranges(entry)
	if err != nil {
		return 0, err
	}
	if entry.Tag == dwarf.TagSubprogram {
		parent = 0
	} else if parent == 0 {
		return 0, nil
	}
	if len(ranges) == 0 {
		return parent, nil
	}

	name, err := builder.intern(builder.functionName(entry, 0))
	if err != nil {
		return 0, err
	}
	frame := symbolFrame{Name: name, Parent: parent}
	if parent != 0 {
		file, hasFile := entry.Val(dwarf.AttrCallFile).(int64)
		frame.CallLine, _ = entry.Val(dwarf.AttrCallLine).(int64)
		if hasFile && file >= 0 && file < int64(len(builder.lineFiles)) {
			frame.CallFile, err = builder.sourceFile(builder.lineFiles[file])
			if err != nil {
				return 0, err
			}
		}
	}

	frameID := len(builder.index.Frames)
	for _, span := range ranges {
		if span[1] <= span[0] {
			continue
		}
		if len(builder.index.Functions) >= maxFunctionSpans {
			return 0, errors.NewInvalidInputf(errInvalidSymbols, "function index budget exceeded")
		}
		builder.index.Functions = append(builder.index.Functions, functionSpan{Low: span[0], High: span[1], Frame: frameID})
	}
	if len(builder.index.Functions) == 0 || builder.index.Functions[len(builder.index.Functions)-1].Frame != frameID {
		return parent, nil
	}
	builder.index.Frames = append(builder.index.Frames, frame)
	return frameID, nil
}

func (builder *indexBuilder) functionName(entry *dwarf.Entry, depth int) string {
	if name, _ := entry.Val(dwarf.AttrLinkageName).(string); name != "" {
		return name
	}
	if depth < 32 {
		for _, attr := range []dwarf.Attr{dwarf.AttrAbstractOrigin, dwarf.AttrSpecification} {
			offset, ok := entry.Val(attr).(dwarf.Offset)
			if !ok {
				continue
			}
			name, cached := builder.resolved[offset]
			if !cached {
				// Mark before following references to bound cyclic DWARF graphs.
				builder.resolved[offset] = ""
				builder.references.Seek(offset)
				if target, err := builder.references.Next(); err == nil && target != nil {
					name = builder.functionName(target, depth+1)
				}
				builder.resolved[offset] = name
			}
			if name != "" {
				return name
			}
		}
	}
	name, _ := entry.Val(dwarf.AttrName).(string)
	return name
}

func (builder *indexBuilder) addLines(data *dwarf.Data, unit *dwarf.Entry) error {
	builder.lineFiles = nil
	reader, err := data.LineReader(unit)
	if err != nil || reader == nil {
		return err
	}
	var previous dwarf.LineEntry
	for {
		var entry dwarf.LineEntry
		if err := reader.Next(&entry); err != nil {
			if err != io.EOF {
				return err
			}
			break
		}
		if previous.File != nil && previous.Line > 0 && entry.Address > previous.Address {
			if len(builder.index.Lines) >= maxLineSpans {
				return errors.NewInvalidInputf(errInvalidSymbols, "line index budget exceeded")
			}
			file, err := builder.sourceFile(previous.File)
			if err != nil {
				return err
			}
			builder.index.Lines = append(builder.index.Lines, lineSpan{Low: previous.Address, High: entry.Address, File: file, Line: previous.Line})
		}
		previous = entry
		if entry.EndSequence {
			previous.File = nil
		}
	}
	builder.lineFiles = reader.Files()
	return nil
}

func (builder *indexBuilder) sourceFile(file *dwarf.LineFile) (int, error) {
	if file == nil || file.Name == "" {
		return 0, nil
	}
	return builder.intern(path.Base(strings.ReplaceAll(file.Name, "\\", "/")))
}

func (builder *indexBuilder) intern(name string) (int, error) {
	if name == "" {
		return 0, nil
	}
	if id, ok := builder.names[name]; ok {
		return id, nil
	}
	if len(name) > maxIndexBytes-builder.nameBytes {
		return 0, errors.NewInvalidInputf(errInvalidSymbols, "native index name budget exceeded")
	}
	id := len(builder.index.Names)
	builder.index.Names = append(builder.index.Names, name)
	builder.names[name] = id
	builder.nameBytes += len(name)
	return id, nil
}
