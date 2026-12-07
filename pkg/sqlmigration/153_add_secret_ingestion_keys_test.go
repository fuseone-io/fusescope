package sqlmigration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fuseone-io/fusescope/pkg/factory/factorytest"
	"github.com/fuseone-io/fusescope/pkg/gateway"
	"github.com/fuseone-io/fusescope/pkg/gateway/keygateway"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/types/authtypes"
	"github.com/fuseone-io/fusescope/pkg/types/gatewaytypes"
	"github.com/fuseone-io/fusescope/pkg/types/ingesttypes"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretIngestionKeys(t *testing.T) {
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
			require.NoError(t, (&addIngestPolicyRevision{sqlschema: s.schema}).Up(ctx, db))
			migration := &addSecretIngestionKeys{sqlschema: s.schema}
			require.NoError(t, migration.Up(ctx, db))
			require.NoError(t, migration.Up(ctx, db))

			keys := ingestionkeys.NewStore(s.store)
			provider, err := keygateway.NewProviderFactory(keys).New(ctx, factorytest.NewSettings(), gateway.Config{})
			require.NoError(t, err)
			handler := gateway.NewHandler(provider)
			call := func(method, path, body string, workspace valuer.UUID, handle http.HandlerFunc, keyID string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(method, path, strings.NewReader(body))
				request = request.WithContext(authtypes.NewContextWithClaims(request.Context(), authtypes.Claims{OrgID: workspace.StringValue()}))
				if keyID != "" {
					request = mux.SetURLVars(request, map[string]string{"keyId": keyID})
				}
				response := httptest.NewRecorder()
				handle(response, request)
				return response
			}
			const basePath = "/api/v2/gateway/ingestion_keys"
			response := call(http.MethodPost, basePath, `{"name":"ci-symbols","signals":["artifacts"],"tags":["ci"]}`, org, handler.CreateIngestionKey, "")
			require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
			var issued struct {
				Data gatewaytypes.GettableCreatedIngestionKey
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &issued))
			created := ingestionkeys.CreatedKey{ID: valuer.MustNewUUID(issued.Data.ID), Value: issued.Data.Value}
			assert.Regexp(t, `^fs_ing_[a-z2-7]{32}$`, created.Value)
			var row ingestionkeys.Key
			require.NoError(t, db.NewSelect().Model(&row).Where("id = ?", created.ID).Scan(ctx))
			assert.Len(t, row.Hash, 64)
			assert.NotEqual(t, created.Value, row.Hash)
			encoded, err := json.Marshal(row)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), row.Hash)

			response = call(http.MethodGet, basePath, "", org, handler.GetIngestionKeys, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			assert.NotContains(t, response.Body.String(), created.Value)
			assert.NotContains(t, response.Body.String(), row.Hash)
			assert.Contains(t, response.Body.String(), "artifacts")
			response = call(http.MethodGet, basePath, "", otherOrg, handler.GetIngestionKeys, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			assert.NotContains(t, response.Body.String(), "ci-symbols")

			active, err := keys.Authenticate(ctx, created.Value, "artifacts")
			require.NoError(t, err)
			assert.Equal(t, org, active.OrgID)
			_, err = keys.Authenticate(ctx, created.Value, "traces")
			require.Error(t, err)
			_, err = keys.Authenticate(ctx, "rum_pub_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "artifacts")
			require.Error(t, err)
			_, err = keys.Rotate(ctx, otherOrg, created.ID, time.Hour)
			require.Error(t, err)
			require.Error(t, keys.Revoke(ctx, otherOrg, created.ID))

			var start ingesttypes.StorableRevision
			require.NoError(t, db.NewSelect().Model(&start).Where("id = ?", ingesttypes.RevisionID).Scan(ctx))
			assert.EqualValues(t, 1, start.Generation)
			response = call(http.MethodPost, basePath+"/"+issued.Data.ID+"/rotate", `{"overlap":"1h"}`, org, handler.RotateIngestionKey, issued.Data.ID)
			require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &issued))
			next := ingestionkeys.CreatedKey{ID: valuer.MustNewUUID(issued.Data.ID), Value: issued.Data.Value}
			require.NotEqual(t, next.ID, created.ID)
			_, err = keys.Rotate(ctx, org, created.ID, time.Hour)
			require.Error(t, err)

			now, err := ingesttypes.DatabaseNow(ctx, db)
			require.NoError(t, err)
			snapshot, err := keys.PolicyKeys(ctx, now)
			require.NoError(t, err)
			require.Len(t, snapshot, 2)
			assert.Equal(t, org.StringValue(), snapshot[0].OrgID)
			assert.Equal(t, []string{"artifacts"}, snapshot[0].Signals)
			assert.NotNil(t, snapshot[0].ExpiresAt)
			assert.Nil(t, snapshot[1].ExpiresAt)
			later, err := keys.PolicyKeys(ctx, now.Add(2*time.Hour))
			require.NoError(t, err)
			require.Len(t, later, 1)
			assert.Equal(t, next.ID.StringValue(), later[0].ID)

			response = call(http.MethodDelete, basePath+"/"+issued.Data.ID, "", org, handler.DeleteIngestionKey, issued.Data.ID)
			require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
			require.NoError(t, keys.Revoke(ctx, org, next.ID))
			_, err = keys.Authenticate(ctx, next.Value, "artifacts")
			require.Error(t, err)
			_, err = keys.Authenticate(ctx, created.Value, "artifacts")
			require.NoError(t, err, "the previous key has its own revocation and overlap")
			var end ingesttypes.StorableRevision
			require.NoError(t, db.NewSelect().Model(&end).Where("id = ?", ingesttypes.RevisionID).Scan(ctx))
			assert.EqualValues(t, 3, end.Generation, "rejected writes and repeat revocation do not change policy")
		})
	}
}
