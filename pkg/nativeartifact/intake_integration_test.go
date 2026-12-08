package nativeartifact

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/factory/factorytest"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/modules/rumapplication/implrumapplication"
	"github.com/fuseone-io/fusescope/pkg/sqlmigration"
	"github.com/fuseone-io/fusescope/pkg/sqlschema"
	"github.com/fuseone-io/fusescope/pkg/sqlschema/sqlitesqlschema"
	"github.com/fuseone-io/fusescope/pkg/sqlstore"
	"github.com/fuseone-io/fusescope/pkg/sqlstore/sqlitesqlstore"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func TestIntakeStoresNativeBinaryAndIndex(t *testing.T) {
	group := os.Getenv("FUSESCOPE_TEST_NATIVE_CGROUP")
	if runtime.GOOS != "linux" || group == "" {
		t.Skip("requires a delegated Linux cgroup for the real parser")
	}
	ctx := t.Context()
	settings := factorytest.NewSettings()
	db, err := sqlitesqlstore.New(ctx, settings, sqlstore.Config{
		Connection: sqlstore.ConnectionConfig{MaxOpenConns: 1},
		Sqlite: sqlstore.SqliteConfig{
			Path: filepath.Join(t.TempDir(), "intake.db"), Mode: "wal", BusyTimeout: time.Second, TransactionMode: "deferred",
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.SQLDB().Close()) })
	_, err = db.BunDB().ExecContext(ctx, "CREATE TABLE organizations (id TEXT PRIMARY KEY)")
	require.NoError(t, err)
	org := valuer.GenerateUUID()
	_, err = db.BunDB().ExecContext(ctx, "INSERT INTO organizations VALUES (?)", org)
	require.NoError(t, err)

	schema, err := sqlitesqlschema.New(ctx, settings, sqlschema.Config{}, db)
	require.NoError(t, err)
	for _, migration := range []factory.ProviderFactory[sqlmigration.SQLMigration, sqlmigration.Config]{
		sqlmigration.NewAddIngestPolicyRevisionFactory(schema),
		sqlmigration.NewAddNativeArtifactCandidatesFactory(schema),
		sqlmigration.NewAddNativeArtifactStorageFactory(schema),
		sqlmigration.NewAddSecretIngestionKeysFactory(schema),
	} {
		provider, err := migration.New(ctx, settings, sqlmigration.Config{})
		require.NoError(t, err)
		require.NoError(t, provider.(interface {
			Up(context.Context, *bun.DB) error
		}).Up(ctx, db.BunDB()))
	}

	keys := ingestionkeys.NewStore(db)
	issued, err := keys.Create(ctx, org, ingestionkeys.Params{Name: "ci", Signals: []string{"artifacts"}})
	require.NoError(t, err)
	store := NewStore(db)
	archive := NewArchive(store, implrumapplication.NewStagedFileArtifactStorage(t.TempDir()))
	authority := testAuthority(49)
	credential, err := authority.Issue(valuer.GenerateUUID().StringValue(), time.Now())
	require.NoError(t, err)
	handler := NewIntakeHandler(slog.New(slog.DiscardHandler), authority, keys, archive, IntakeConfig{CgroupRoot: group, QuotaBytes: 64 << 20})

	content, binary, _ := nativeFixture(t, "linux")
	send := func(identity string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "https://backend"+IntakePath, bytes.NewReader(content))
		r.Header.Set("Authorization", "Bearer "+credential.Token)
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set(intakeHeader+"Key", issued.Value)
		r.Header.Set(intakeHeader+"Organization", org.StringValue())
		r.Header.Set(intakeHeader+"Kind", binary.Kind)
		r.Header.Set(intakeHeader+"Architecture", binary.Architecture)
		r.Header.Set(intakeHeader+"Identity", identity)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response
	}

	mismatch := send("cafe")
	require.Equal(t, http.StatusUnprocessableEntity, mismatch.Code, mismatch.Body.String())
	candidates, err := store.List(ctx, org, binary)
	require.NoError(t, err)
	require.Empty(t, candidates)

	response := send(binary.Identity)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	var receipt struct{ ID, Digest string }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &receipt))
	id := valuer.MustNewUUID(receipt.ID)
	file, err := archive.OpenBinary(ctx, org, id)
	require.NoError(t, err)
	got, err := io.ReadAll(file)
	require.NoError(t, file.Close())
	require.NoError(t, err)
	assert.Equal(t, content, got)

	indexFile, err := archive.OpenIndex(ctx, org, id, nativeIndexVersion)
	require.NoError(t, err)
	var index symbolIndex
	err = json.NewDecoder(indexFile).Decode(&index)
	require.NoError(t, indexFile.Close())
	require.NoError(t, err)
	assert.Contains(t, index.Names, "main.probe")
	assert.NotEmpty(t, index.Lines)

	retry := send(binary.Identity)
	require.Equal(t, http.StatusCreated, retry.Code)
	assert.Equal(t, response.Body.String(), retry.Body.String())
	require.NoError(t, keys.Revoke(ctx, org, issued.ID))
	assert.Equal(t, http.StatusForbidden, send(binary.Identity).Code)
}
