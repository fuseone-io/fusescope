package nativeartifact

import (
	"context"
	"encoding/json"
	"io"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/valuer"
)

// IndexWorkerArgument selects the subprocess entry point in the server binary.
const IndexWorkerArgument = "--native-index-worker"

var (
	errWorkerUnavailable = errors.MustNewCode("native_index_worker_unavailable")
	indexWorkerSlot      = make(chan struct{}, 1)
)

// AdmitBinary derives the index under the worker limits before reserving
// storage. The caller supplies the cgroup v2 subtree delegated to the backend.
func (archive *Archive) AdmitBinary(ctx context.Context, cgroupRoot string, orgID valuer.UUID, quotaBytes int64, key BinaryKey, binary []byte, origin UploadContext) (*Candidate, error) {
	if len(binary) == 0 || len(binary) > maxBinaryBytes || !validKey(key) {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "invalid native binary size or identity")
	}
	select {
	case indexWorkerSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-indexWorkerSlot }()
	index, err := runIndexWorker(ctx, cgroupRoot, key, binary)
	if err != nil {
		return nil, err
	}
	return archive.Admit(ctx, orgID, quotaBytes, Admission{
		Key: key, Binary: binary, Index: index, IndexVersion: nativeIndexVersion, Origin: origin,
	})
}

// RunIndexWorker reads one bounded binary from stdin and writes a versioned
// index to stdout. The parent starts this command inside the memory cgroup.
func RunIndexWorker(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 3 {
		return errors.NewInvalidInputf(errInvalidSymbols, "expected native artifact kind, identity and architecture")
	}
	if err := setIndexWorkerLimits(); err != nil {
		return err
	}
	key := BinaryKey{Kind: args[0], Identity: args[1], Architecture: args[2]}
	content, err := io.ReadAll(io.LimitReader(input, maxBinaryBytes+1))
	if err != nil {
		return err
	}
	index, err := buildIndex(content, key)
	if err != nil {
		return err
	}
	return writeNativeIndex(output, index)
}

func writeNativeIndex(output io.Writer, index *symbolIndex) error {
	encoded, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if len(encoded) > maxIndexBytes {
		return errors.NewInvalidInputf(errInvalidSymbols, "serialized native index exceeds its size limit")
	}
	written, err := output.Write(encoded)
	if err == nil && written != len(encoded) {
		return io.ErrShortWrite
	}
	return err
}
