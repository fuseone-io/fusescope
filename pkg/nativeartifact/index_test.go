package nativeartifact

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/nativeartifact/binformat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == IndexWorkerArgument {
		if err := RunIndexWorker(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestBuildNativeIndex(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		t.Run(platform, func(t *testing.T) {
			content, key, probe := nativeFixture(t, platform)
			index, err := buildIndex(content, key)
			require.NoError(t, err)
			assert.EqualValues(t, nativeIndexVersion, index.Version)

			var concrete, inline, executionLine bool
			for _, span := range index.Functions {
				frame := index.Frames[span.Frame]
				if span.Low <= probe && probe < span.High && index.Names[frame.Name] == "main.probe" {
					concrete = true
				}
				if index.Names[frame.Name] == "main.leaf" && frame.Parent > 0 &&
					index.Names[index.Frames[frame.Parent].Name] == "main.probe" &&
					index.Names[frame.CallFile] == "probe.go" && frame.CallLine > 0 {
					inline = true
				}
			}
			for _, span := range index.Lines {
				if span.Low <= probe && probe < span.High && index.Names[span.File] == "probe.go" && span.Line > 0 {
					executionLine = true
				}
			}
			assert.True(t, concrete, "the index contains the probe function")
			assert.True(t, inline, "the inline leaf points to its caller and call site")
			assert.True(t, executionLine, "the probe has execution line information")

			var first, retry bytes.Buffer
			require.NoError(t, writeNativeIndex(&first, index))
			repeated, err := buildIndex(content, key)
			require.NoError(t, err)
			require.NoError(t, writeNativeIndex(&retry, repeated))
			assert.Equal(t, first.Bytes(), retry.Bytes())

			mismatched := key
			mismatched.Identity = strings.Repeat("0", len(key.Identity))
			_, err = buildIndex(content, mismatched)
			require.ErrorContains(t, err, "mismatch")

			mismatched = key
			mismatched.Architecture = "x86_64"
			if platform == "darwin" {
				mismatched.Kind = KindDebugInfo
			}
			_, err = buildIndex(content, mismatched)
			require.Error(t, err)

			_, err = buildIndex(content[:32], key)
			require.Error(t, err)
		})
	}
}

func TestNativeIndexEncodingLimit(t *testing.T) {
	var output bytes.Buffer
	index := &symbolIndex{Names: []string{strings.Repeat("a", maxIndexBytes)}}
	require.ErrorContains(t, writeNativeIndex(&output, index), "size limit")
	require.Empty(t, output.Bytes())
}

func TestNativeIndexWorkerRequiresIsolation(t *testing.T) {
	_, err := runIndexWorker(t.Context(), t.TempDir(), BinaryKey{}, nil)
	require.True(t, errors.Asc(err, errWorkerUnavailable), "ordinary directories cannot provide worker isolation")
}

func TestIsolatedNativeIndexWorker(t *testing.T) {
	group := os.Getenv("FUSESCOPE_TEST_NATIVE_CGROUP")
	if runtime.GOOS != "linux" || group == "" {
		t.Skip("a delegated Linux cgroup is needed to exercise the worker limits")
	}
	content, key, _ := nativeFixture(t, "linux")
	output, err := runIndexWorker(t.Context(), group, key, content)
	require.NoError(t, err)
	var decoded symbolIndex
	require.NoError(t, json.Unmarshal(output, &decoded))
	require.EqualValues(t, nativeIndexVersion, decoded.Version)
	require.NotEmpty(t, decoded.Lines)

	_, err = runIndexWorker(t.Context(), group, key, content[:32])
	require.Error(t, err)
	remaining, err := filepath.Glob(filepath.Join(group, "fusescope-native-*"))
	require.NoError(t, err)
	require.Empty(t, remaining, "worker cgroups are removed after success and failure")
}

func nativeFixture(t *testing.T, platform string) ([]byte, BinaryKey, uint64) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "probe")
	flags := "-B=gobuildid"
	if platform == "darwin" {
		flags += " -compressdwarf=false"
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags="+flags, "-o", output, "testdata/probe.go")
	cmd.Env = append(os.Environ(), "GOOS="+platform, "GOARCH=arm64", "CGO_ENABLED=0")
	log, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", log)
	content, err := os.ReadFile(output)
	require.NoError(t, err)

	key := BinaryKey{Architecture: "arm64"}
	var address uint64
	if platform == "linux" {
		file, err := elf.NewFile(bytes.NewReader(content))
		require.NoError(t, err)
		defer file.Close()
		note := file.Section(".note.gnu.build-id")
		require.NotNil(t, note)
		noteBytes, err := note.Data()
		require.NoError(t, err)
		key.Kind = KindDebugInfo
		key.Identity, err = binformat.ELFGNUBuildID(noteBytes)
		require.NoError(t, err)
		symbols, err := file.Symbols()
		require.NoError(t, err)
		for _, symbol := range symbols {
			if symbol.Name == "main.probe" {
				address = symbol.Value
			}
		}
	} else {
		file, err := macho.NewFile(bytes.NewReader(content))
		require.NoError(t, err)
		defer file.Close()
		key.Kind = KindDSYM
		for _, load := range file.Loads {
			raw := load.Raw()
			if len(raw) == 24 && bytes.Equal(raw[:4], []byte{0x1b, 0, 0, 0}) {
				key.Identity = hex.EncodeToString(raw[8:])
			}
		}
		for _, symbol := range file.Symtab.Syms {
			if symbol.Name == "main.probe" {
				address = symbol.Value
			}
		}
	}
	require.NotEmpty(t, key.Identity)
	require.NotZero(t, address)
	return content, key, address
}
