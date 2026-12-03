package sqlmigration

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuseone-io/fusescope/pkg/modules/rumapplication"
	"github.com/fuseone-io/fusescope/pkg/modules/rumapplication/implrumapplication"
	"github.com/fuseone-io/fusescope/pkg/nativeartifact"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeArtifactStorage(t *testing.T) {
	for name, open := range migrationStores() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			db := s.store.BunDB()
			org, otherOrg := valuer.GenerateUUID(), valuer.GenerateUUID()
			_, err := db.ExecContext(ctx, `CREATE TABLE organizations (id TEXT PRIMARY KEY)`)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO organizations VALUES (?), (?)`, org, otherOrg)
			require.NoError(t, err)

			candidates := &addNativeArtifactCandidates{sqlschema: s.schema}
			require.NoError(t, candidates.Up(ctx, db))
			migration := &addNativeArtifactStorage{sqlschema: s.schema}
			require.NoError(t, migration.Up(ctx, db))
			require.NoError(t, migration.Up(ctx, db))

			dir := t.TempDir()
			files := &faultyNativeStorage{SourceMapStorage: implrumapplication.NewStagedFileArtifactStorage(dir)}
			store := nativeartifact.NewStore(s.store)
			archive := nativeartifact.NewArchive(store, files)
			input := nativeartifact.Admission{
				Key:    nativeartifact.BinaryKey{Kind: nativeartifact.KindDebugInfo, Identity: "bead", Architecture: "arm64"},
				Binary: []byte("file"), Index: []byte("idx"), IndexVersion: 1,
				Origin: nativeartifact.UploadContext{Uploader: "key:collector"},
			}
			const legacyKey = "legacy/source-map"
			legacyFiles := implrumapplication.NewFileSourceMapStorage(dir)
			require.NoError(t, legacyFiles.Put(ctx, legacyKey, strings.NewReader("map")))

			files.failPutAt, files.failDelete = 2, true
			_, err = archive.Admit(ctx, org, 7, input)
			require.Error(t, err)
			found, err := store.List(ctx, org, input.Key)
			require.NoError(t, err)
			require.Empty(t, found, "partial writes must not publish a candidate")
			assert.Equal(t, 2, nativeFileCount(t, dir), "failed cleanup leaves both the binary and partial index")
			_, err = archive.Admit(ctx, org, 7, input)
			require.ErrorContains(t, err, "quota", "failed cleanup must leave bytes reserved")
			files.failPutAt, files.failDelete = 0, false
			require.NoError(t, archive.Collect(ctx, org, time.Now()))
			assert.Zero(t, nativeFileCount(t, dir))

			candidate, err := archive.Admit(ctx, org, 7, input)
			require.NoError(t, err)
			retry, err := archive.Admit(ctx, org, 7, input)
			require.NoError(t, err, "idempotent retry at full quota")
			assert.Equal(t, candidate.ID, retry.ID)
			assert.Equal(t, 2, nativeFileCount(t, dir))
			binary, err := archive.OpenBinary(ctx, org, candidate.ID)
			require.NoError(t, err)
			assert.Equal(t, "file", readNativeStorage(t, binary))
			index, err := archive.OpenIndex(ctx, org, candidate.ID, 1)
			require.NoError(t, err)
			assert.Equal(t, "idx", readNativeStorage(t, index))
			_, err = archive.OpenIndex(ctx, otherOrg, candidate.ID, 1)
			require.Error(t, err)
			_, err = archive.OpenBinary(ctx, otherOrg, candidate.ID)
			require.Error(t, err)

			changed := input
			changed.Index = []byte("different")
			_, err = archive.Admit(ctx, org, 50, changed)
			require.ErrorContains(t, err, "different content")
			changed.IndexVersion = 2
			_, err = archive.Admit(ctx, org, 16, changed)
			require.NoError(t, err, "second version shares the binary")
			index, err = archive.OpenIndex(ctx, org, candidate.ID, 2)
			require.NoError(t, err)
			assert.Equal(t, "different", readNativeStorage(t, index))

			other, err := archive.Admit(ctx, otherOrg, 7, input)
			require.NoError(t, err)
			require.NoError(t, archive.Expire(ctx, org, time.Now()))
			_, err = archive.OpenBinary(ctx, org, candidate.ID)
			require.Error(t, err)
			found, err = store.List(ctx, org, input.Key)
			require.NoError(t, err)
			require.Empty(t, found)
			_, err = archive.Admit(ctx, org, 7, input)
			require.ErrorContains(t, err, "quota", "expired files count until collected")
			require.NoError(t, archive.Collect(ctx, org, time.Now()))
			assert.Equal(t, 2, nativeFileCount(t, dir), "only the other organization's objects remain")
			index, err = archive.OpenIndex(ctx, otherOrg, other.ID, 1)
			require.NoError(t, err)
			assert.Equal(t, "idx", readNativeStorage(t, index))

			start, results := make(chan struct{}), make(chan error, 2)
			for _, id := range []string{"cafe", "feed"} {
				go func() {
					next := input
					next.Key.Identity = id
					<-start
					_, err := archive.Admit(ctx, org, 7, next)
					results <- err
				}()
			}
			close(start)
			first, second := <-results, <-results
			if first == nil {
				first, second = second, first
			}
			require.ErrorContains(t, first, "quota")
			require.NoError(t, second)
			assert.Equal(t, 4, nativeFileCount(t, dir))

			require.NoError(t, archive.Delete(ctx, org, other.ID))
			index, err = archive.OpenIndex(ctx, otherOrg, other.ID, 1)
			require.NoError(t, err)
			assert.Equal(t, "idx", readNativeStorage(t, index))

			require.NoError(t, archive.Delete(ctx, otherOrg, other.ID))
			require.NoError(t, archive.Delete(ctx, otherOrg, other.ID), "deletion is idempotent")
			_, err = archive.OpenIndex(ctx, otherOrg, other.ID, 1)
			require.Error(t, err)
			uploads, err := store.ListUploads(ctx, otherOrg, other.ID)
			require.NoError(t, err)
			require.Empty(t, uploads)
			require.NoError(t, archive.Collect(ctx, otherOrg, time.Now()))
			assert.Equal(t, 2, nativeFileCount(t, dir), "deleting a candidate preserves the other organization's uploads")

			active, err := store.List(ctx, org, nativeartifact.BinaryKey{Kind: nativeartifact.KindDebugInfo, Identity: "cafe", Architecture: "arm64"})
			require.NoError(t, err)
			if len(active) == 0 {
				active, err = store.List(ctx, org, nativeartifact.BinaryKey{Kind: nativeartifact.KindDebugInfo, Identity: "feed", Architecture: "arm64"})
				require.NoError(t, err)
			}
			require.Len(t, active, 1)

			now := time.Now().UTC()
			_, err = db.ExecContext(ctx, "UPDATE native_artifact_candidate SET created_at = ? WHERE id = ?", now.Add(-2*time.Hour), active[0].ID)
			require.NoError(t, err)
			require.NoError(t, archive.Sweep(ctx, now, 0))
			open, err := archive.OpenBinary(ctx, org, active[0].ID)
			require.NoError(t, err, "without a retention policy only detached files are collected")
			assert.Equal(t, "file", readNativeStorage(t, open))

			require.NoError(t, archive.Sweep(ctx, now, time.Hour))
			_, err = archive.OpenBinary(ctx, org, active[0].ID)
			require.Error(t, err)
			assert.Equal(t, 2, nativeFileCount(t, dir), "newly detached objects stay reserved during the cleanup grace period")
			require.NoError(t, archive.Sweep(ctx, now.Add(2*time.Hour), time.Hour))
			assert.Zero(t, nativeFileCount(t, dir), "a later maintenance cycle collects expired objects")

			legacy, err := legacyFiles.Open(ctx, legacyKey)
			require.NoError(t, err)
			assert.Equal(t, "map", readNativeStorage(t, legacy))
		})
	}
}

type faultyNativeStorage struct {
	rumapplication.SourceMapStorage
	puts       atomic.Int64
	failPutAt  int
	failDelete bool
}

func (store *faultyNativeStorage) Put(ctx context.Context, key string, content io.Reader) error {
	if store.puts.Add(1) == int64(store.failPutAt) {
		content = io.MultiReader(io.LimitReader(content, 1), failingNativeReader{})
	}
	return store.SourceMapStorage.Put(ctx, key, content)
}

type failingNativeReader struct{}

func (failingNativeReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func (store *faultyNativeStorage) Delete(ctx context.Context, key string) error {
	if store.failDelete {
		return os.ErrPermission
	}
	return store.SourceMapStorage.Delete(ctx, key)
}

func readNativeStorage(t *testing.T, file io.ReadCloser) string {
	t.Helper()
	defer func() { require.NoError(t, file.Close()) }()
	content, err := io.ReadAll(file)
	require.NoError(t, err)
	return string(content)
}

func nativeFileCount(t *testing.T, dir string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "native", "*", "*"))
	require.NoError(t, err)
	return len(matches)
}
