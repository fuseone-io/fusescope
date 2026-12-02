package sqlmigration

import (
	"context"
	"strings"
	"testing"

	"github.com/fuseone-io/fusescope/pkg/nativeartifact"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeArtifactCandidates(t *testing.T) {
	for name, open := range migrationStores() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			db := s.store.BunDB()
			org, anotherOrg := valuer.GenerateUUID(), valuer.GenerateUUID()
			app, anotherApp := valuer.GenerateUUID(), valuer.GenerateUUID()

			_, err := db.ExecContext(ctx, `CREATE TABLE organizations (id TEXT PRIMARY KEY)`)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `CREATE TABLE rum_application (id TEXT PRIMARY KEY, org_id TEXT NOT NULL)`)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO organizations VALUES (?), (?)`, org, anotherOrg)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO rum_application VALUES (?, ?), (?, ?)`, app, org, anotherApp, anotherOrg)
			require.NoError(t, err)

			legacy := &addRUMSourceMaps{sqlstore: s.store, sqlschema: s.schema}
			require.NoError(t, legacy.Up(ctx, db))
			kind := &addRUMSourceMapKind{sqlschema: s.schema}
			require.NoError(t, kind.Up(ctx, db))
			_, err = db.ExecContext(ctx, `INSERT INTO rum_source_map
				(id, org_id, application_id, release_name, path, kind, size, created_at, updated_at)
				VALUES ('map', ?, ?, 'v1', '/app.js.map', 'source-map', 17, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
				       ('mapping', ?, ?, 'v1', '/mapping.txt', 'r8-mapping', 23, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
				org, app, org, app)
			require.NoError(t, err)

			migration := &addNativeArtifactCandidates{sqlschema: s.schema}
			require.NoError(t, migration.Up(ctx, db))
			require.NoError(t, migration.Up(ctx, db))

			store := nativeartifact.NewStore(s.store)
			key := nativeartifact.BinaryKey{Kind: nativeartifact.KindDebugInfo, Identity: "aaff", Architecture: "arm64"}
			firstDigest, secondDigest := strings.Repeat("1", 64), strings.Repeat("2", 64)
			firstUploader := nativeartifact.UploadContext{Uploader: "key:first", ApplicationID: app, Release: "v1"}
			secondUploader := nativeartifact.UploadContext{Uploader: "key:second", ApplicationID: app, Release: "v2"}

			first, err := store.Record(ctx, org, key, firstDigest, 10, firstUploader)
			require.NoError(t, err)
			duplicate, err := store.Record(ctx, org, key, firstDigest, 10, firstUploader)
			require.NoError(t, err)
			assert.Equal(t, first.ID, duplicate.ID)

			shared, err := store.Record(ctx, org, key, firstDigest, 10, secondUploader)
			require.NoError(t, err)
			assert.Equal(t, first.ID, shared.ID)

			otherContent, err := store.Record(ctx, org, key, secondDigest, 11, secondUploader)
			require.NoError(t, err)
			assert.NotEqual(t, first.ID, otherContent.ID)

			outsideOrg, err := store.Record(ctx, anotherOrg, key, firstDigest, 10, nativeartifact.UploadContext{Uploader: "key:other"})
			require.NoError(t, err)
			assert.NotEqual(t, first.ID, outsideOrg.ID)

			candidates, err := store.List(ctx, org, key)
			require.NoError(t, err)
			require.Len(t, candidates, 2)
			assert.Equal(t, firstDigest, candidates[0].Digest)
			assert.Equal(t, secondDigest, candidates[1].Digest)
			isolated, err := store.List(ctx, anotherOrg, key)
			require.NoError(t, err)
			require.Len(t, isolated, 1)
			assert.Equal(t, outsideOrg.ID, isolated[0].ID)

			uploads, err := store.ListUploads(ctx, org, first.ID)
			require.NoError(t, err)
			require.Len(t, uploads, 2)
			assert.Equal(t, firstUploader.Uploader, uploads[0].Uploader)
			assert.Equal(t, secondUploader.Release, uploads[1].Release)
			isolatedUploads, err := store.ListUploads(ctx, anotherOrg, first.ID)
			require.NoError(t, err)
			assert.Empty(t, isolatedUploads)

			_, err = store.Record(ctx, org, key, strings.Repeat("3", 64), 11, nativeartifact.UploadContext{
				Uploader: "key:cross-org", ApplicationID: anotherApp,
			})
			require.Error(t, err)
			_, err = store.Record(ctx, org, key, firstDigest, 11, firstUploader)
			require.Error(t, err)
			candidates, err = store.List(ctx, org, key)
			require.NoError(t, err)
			require.Len(t, candidates, 2, "a failed upload must not leave metadata behind")

			dsym := nativeartifact.BinaryKey{Kind: nativeartifact.KindDSYM, Identity: strings.Repeat("a", 32), Architecture: "arm64"}
			start := make(chan struct{})
			type uploadResult struct {
				candidate *nativeartifact.Candidate
				err       error
			}
			results := make(chan uploadResult, 2)
			for _, uploader := range []nativeartifact.UploadContext{firstUploader, secondUploader} {
				go func() {
					<-start
					candidate, err := store.Record(ctx, org, dsym, firstDigest, 10, uploader)
					results <- uploadResult{candidate, err}
				}()
			}
			close(start)
			left, right := <-results, <-results
			require.NoError(t, left.err)
			require.NoError(t, right.err)
			assert.Equal(t, left.candidate.ID, right.candidate.ID)
			uploads, err = store.ListUploads(ctx, org, left.candidate.ID)
			require.NoError(t, err)
			require.Len(t, uploads, 2)

			otherArch := dsym
			otherArch.Architecture = "x86_64"
			archCandidate, err := store.Record(ctx, org, otherArch, firstDigest, 10, firstUploader)
			require.NoError(t, err)
			assert.NotEqual(t, left.candidate.ID, archCandidate.ID)
			invalid := dsym
			invalid.Identity = "1234"
			_, err = store.Record(ctx, org, invalid, firstDigest, 10, firstUploader)
			require.Error(t, err)

			var legacyRows []struct {
				Kind string
				Size int
			}
			require.NoError(t, db.NewRaw(`SELECT kind, size FROM rum_source_map ORDER BY id`).Scan(ctx, &legacyRows))
			require.Len(t, legacyRows, 2)
			assert.Equal(t, "source-map", legacyRows[0].Kind)
			assert.Equal(t, 17, legacyRows[0].Size)
			assert.Equal(t, "r8-mapping", legacyRows[1].Kind)
			assert.Equal(t, 23, legacyRows[1].Size)
		})
	}
}
