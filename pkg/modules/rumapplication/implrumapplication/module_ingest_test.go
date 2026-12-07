package implrumapplication

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fuseone-io/fusescope-collector-server/components/pkg/ingestpolicy"
	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/query-service/app/opamp/ingest"
	"github.com/fuseone-io/fusescope/pkg/types/ingesttypes"
	"github.com/fuseone-io/fusescope/pkg/types/rumtypes"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModuleIngestPolicyContent(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	otherOrg := valuer.GenerateUUID()

	web, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"shop-web","platform":"web","environment":"production","allowedOrigins":["https://shop.example.com","https://*.cdn.example.com"],"piiPolicy":{"dropQuery":true,"queryAllowlist":["page"],"urlAllowlist":[]}}`))
	require.NoError(t, err)
	android, err := module.Create(ctx, otherOrg, "admin@example.com", newTestPostable(t, `{"name":"shop-android","platform":"android","environment":"staging","allowedPackageNames":["com.example.shop"]}`))
	require.NoError(t, err)

	rotated, err := module.RotateKey(ctx, orgID, web.ID, web.Key.ID, rumtypes.KeyOverlapOneHour)
	require.NoError(t, err)
	require.NoError(t, module.RevokeKey(ctx, otherOrg, android.ID, android.Key.ID))
	replacement, err := module.CreateKey(ctx, otherOrg, android.ID)
	require.NoError(t, err)

	content, err := module.IngestPolicyContent(ctx, time.Now())
	require.NoError(t, err)

	apps := map[string]ingestpolicy.RUMApplication{}
	for _, app := range content.Applications {
		apps[app.ID] = app
	}
	require.Len(t, apps, 2)
	assert.Zero(t, content.Skipped)

	assert.Equal(t, ingestpolicy.RUMApplication{
		ID: web.ID.StringValue(), OrgID: orgID.StringValue(), Name: "shop-web", Environment: "production", Platform: ingestpolicy.PlatformWeb,
		AllowedOrigins: []string{"https://shop.example.com", "https://*.cdn.example.com"}, AllowedPackageNames: []string{},
		PIIPolicy: ingestpolicy.PIIPolicy{DropQuery: true, QueryAllowlist: []string{"page"}, URLAllowlist: []string{}},
	}, apps[web.ID.StringValue()])
	assert.Equal(t, ingestpolicy.PlatformAndroid, apps[android.ID.StringValue()].Platform)
	assert.Equal(t, []string{"com.example.shop"}, apps[android.ID.StringValue()].AllowedPackageNames)

	keys := map[string]ingestpolicy.Key{}
	for _, key := range content.Keys {
		keys[key.ID] = key
	}
	require.Len(t, keys, 3, "usable keys only: the rotated pair and the android replacement")
	assert.NotContains(t, keys, android.Key.ID.StringValue(), "a revoked key is never published")
	old := keys[web.Key.ID.StringValue()]
	require.NotNil(t, old.ExpiresAt, "the rotated key carries the end of its overlap")
	_, err = time.Parse(time.RFC3339, *old.ExpiresAt)
	require.NoError(t, err)
	assert.Nil(t, keys[rotated.ID.StringValue()].ExpiresAt)
	fresh := keys[replacement.ID.StringValue()]
	androidID := android.ID.StringValue()
	assert.Equal(t, ingestpolicy.Key{
		ID: replacement.ID.StringValue(), SHA256: rumtypes.HashKey(replacement.Key), OrgID: otherOrg.StringValue(),
		Kind: ingestpolicy.KindPublic, Signals: []string{"traces", "logs"}, ApplicationID: &androidID,
	}, fresh)

	for i := 1; i < len(content.Applications); i++ {
		assert.Less(t, content.Applications[i-1].ID, content.Applications[i].ID, "ordered, so equal content encodes equally")
	}
	for i := 1; i < len(content.Keys); i++ {
		assert.Less(t, content.Keys[i-1].ID, content.Keys[i].ID)
	}

	policy := &ingestpolicy.Policy{SchemaVersion: 1, Version: 1, IssuedAt: "2026-11-03T12:00:00Z", Keys: content.Keys, RUMApplications: content.Applications}
	data, err := json.Marshal(policy)
	require.NoError(t, err)
	_, err = ingestpolicy.Parse(data)
	require.NoError(t, err, "the collector accepts it")
	require.NoError(t, ingestpolicy.Validate(policy))
	assert.NotContains(t, string(data), web.Key.Key, "verifiers only, never a key")
	assert.NotContains(t, string(data), replacement.Key)
}

func TestPublishSecretAndRUMKeys(t *testing.T) {
	ctx := t.Context()
	module, orgID := newTestModule(t)
	sqlStore := module.store.(*store).sqlstore
	_, err := sqlStore.BunDB().NewCreateTable().Model((*ingestionkeys.Key)(nil)).Exec(ctx)
	require.NoError(t, err)
	module.secretKeys = ingestionkeys.NewStore(sqlStore)
	keys := module.secretKeys.WithPolicyCheck(module.CheckIngestKeyBudget)
	public, err := module.Create(ctx, orgID, "editor@example.com", newTestPostable(t, `{"name":"app","platform":"android","environment":"test"}`))
	require.NoError(t, err)

	publisher := ingest.NewPublisher(sqlStore, module, slog.New(slog.DiscardHandler))
	changed, err := publisher.Revise(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	first := publisher.Current().Version

	params := ingestionkeys.Params{Name: "symbol upload", Signals: []string{"artifacts"}}
	secret, err := keys.Create(ctx, orgID, params)
	require.NoError(t, err)
	changed, err = publisher.Revise(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Greater(t, publisher.Current().Version, first)
	policy, err := ingestpolicy.Parse(publisher.Current().Data)
	require.NoError(t, err)
	require.NoError(t, ingestpolicy.Validate(policy))
	require.Len(t, policy.Keys, 2)
	assert.Equal(t, ingestpolicy.KindPublic, policy.Keys[0].Kind)
	assert.Equal(t, public.Key.ID.StringValue(), policy.Keys[0].ID)
	assert.Equal(t, ingestpolicy.KindSecret, policy.Keys[1].Kind)
	assert.Equal(t, secret.ID.StringValue(), policy.Keys[1].ID)
	assert.Equal(t, []string{"artifacts"}, policy.Keys[1].Signals)
	assert.NotContains(t, string(publisher.Current().Data), secret.Value)

	module.ingestMaxSize = ingestEnvelope
	_, err = keys.Create(ctx, orgID, params)
	require.Error(t, err, "a key that would exceed the combined budget rolls back")
	changed, err = publisher.Revise(ctx)
	require.NoError(t, err)
	require.False(t, changed)

	require.NoError(t, keys.Revoke(ctx, orgID, secret.ID), "revocation still works when the budget is full")
	changed, err = publisher.Revise(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	policy, err = ingestpolicy.Parse(publisher.Current().Data)
	require.NoError(t, err)
	require.Len(t, policy.Keys, 1)
	assert.Equal(t, public.Key.ID.StringValue(), policy.Keys[0].ID)
}

// An application the collector would reject is left out with its keys, so
// it cannot hold back every other change, a revocation included.
func TestModuleIngestPolicyContentSkipsInvalid(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	good, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"good","platform":"web","environment":"production","allowedOrigins":["https://good.example.com"]}`))
	require.NoError(t, err)
	bad, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"bad","platform":"web","environment":"production"}`))
	require.NoError(t, err)

	storable, err := module.store.GetApplication(ctx, orgID, bad.ID)
	require.NoError(t, err)
	storable.Environment = strings.Repeat("e", 65) // over the collector's 64 bytes
	require.NoError(t, module.store.UpdateApplication(ctx, storable))

	content, err := module.IngestPolicyContent(ctx, time.Now())
	require.NoError(t, err)
	require.Len(t, content.Applications, 1)
	assert.Equal(t, good.ID.StringValue(), content.Applications[0].ID)
	require.Len(t, content.Keys, 1)
	assert.Equal(t, good.Key.ID.StringValue(), content.Keys[0].ID)
	assert.Equal(t, 1, content.Skipped)
}

func TestModuleOnChange(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	calls := 0
	module.OnChange(func() { calls++ })

	created, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"shop","platform":"web","environment":"production"}`))
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	require.NoError(t, module.RevokeKey(ctx, orgID, created.ID, created.Key.ID))
	assert.Equal(t, 2, calls, "a revocation reaches the publisher at once")
}

func generation(t *testing.T, module *module) int64 {
	t.Helper()
	row := new(ingesttypes.StorableRevision)
	err := module.store.(*store).sqlstore.BunDB().NewSelect().Model(row).Where("id = ?", ingesttypes.RevisionID).Scan(context.Background())
	if err != nil {
		return 0
	}
	return row.Generation
}

// Every change of the content is recorded in its own transaction, so a
// replica that stops after the commit cannot lose it.
func TestModuleRecordsIngestPolicyChanges(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)

	created, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"shop","platform":"web","environment":"production"}`))
	require.NoError(t, err)
	assert.Equal(t, int64(1), generation(t, module))

	_, err = module.Update(ctx, orgID, created.ID, &rumtypes.UpdatableApplication{Name: "shop", Environment: "staging", AllowedOrigins: []string{}, AllowedPackageNames: []string{}, TracePropagationURLs: []string{}, SampleRate: 1, PIIPolicy: rumtypes.NewDefaultPIIPolicy()})
	require.NoError(t, err)
	assert.Equal(t, int64(2), generation(t, module))

	_, err = module.CreateKey(ctx, orgID, created.ID)
	require.Error(t, err, "a usable key exists")
	assert.Equal(t, int64(2), generation(t, module), "a failed change records nothing")

	rotated, err := module.RotateKey(ctx, orgID, created.ID, created.Key.ID, rumtypes.KeyOverlapOneHour)
	require.NoError(t, err)
	assert.Equal(t, int64(3), generation(t, module))
	require.NoError(t, module.RevokeKey(ctx, orgID, created.ID, rotated.ID))
	assert.Equal(t, int64(4), generation(t, module))
	require.NoError(t, module.Delete(ctx, orgID, created.ID))
	assert.Equal(t, int64(5), generation(t, module))
}

// A deployment holds at most MaxApplications applications, so the policy at
// capacity still publishes and the next creation is refused instead.
func TestModuleApplicationLimit(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	db := module.store.(*store).sqlstore.BunDB()

	now := time.Now()
	applications := make([]*rumtypes.StorableApplication, 0, ingestpolicy.MaxApplications)
	keys := make([]*rumtypes.ApplicationKey, 0, ingestpolicy.MaxApplications)
	for i := range ingestpolicy.MaxApplications {
		application := rumtypes.NewApplication(orgID, "admin@example.com", newTestPostable(t, fmt.Sprintf(`{"name":"app-%d","platform":"web","environment":"production","allowedOrigins":["https://app-%d.example.com"]}`, i, i)))
		storable, err := rumtypes.NewStorableApplication(application)
		require.NoError(t, err)
		applications = append(applications, storable)
		key, _, err := rumtypes.NewApplicationKey(orgID, application.ID, now)
		require.NoError(t, err)
		keys = append(keys, key)
	}
	_, err := db.NewInsert().Model(&applications).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&keys).Exec(ctx)
	require.NoError(t, err)

	_, err = module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"one-too-many","platform":"web","environment":"production"}`))
	require.Error(t, err)
	assert.True(t, errors.Asc(err, rumtypes.ErrCodeApplicationLimit), "application 10 001 is refused: %v", err)

	content, err := module.IngestPolicyContent(ctx, now)
	require.NoError(t, err)
	require.Len(t, content.Applications, ingestpolicy.MaxApplications)
	policy := &ingestpolicy.Policy{SchemaVersion: 1, Version: 1, IssuedAt: "2026-11-03T12:00:00Z", Keys: content.Keys, RUMApplications: content.Applications}
	require.NoError(t, ingestpolicy.Validate(policy), "the policy at capacity is still publishable")

	require.NoError(t, module.Delete(ctx, orgID, applications[0].ID))
	_, err = module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"fits-again","platform":"web","environment":"production"}`))
	require.NoError(t, err)
}

func TestValidateForIngest(t *testing.T) {
	application := rumtypes.NewApplication(valuer.GenerateUUID(), "admin@example.com", newTestPostable(t, `{"name":"shop","platform":"web","environment":"production"}`))
	require.NoError(t, validateForIngest(application))
	application.Environment = strings.Repeat("e", 65)
	err := validateForIngest(application)
	require.Error(t, err)
	assert.True(t, errors.Ast(err, errors.TypeInvalidInput))
}

// Keys past their overlap are not loaded at all, so rotations that pile up
// expired keys do not grow what a revision reads.
func TestModuleIngestPolicyContentAt(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	created, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"shop","platform":"web","environment":"production"}`))
	require.NoError(t, err)
	rotated, err := module.RotateKey(ctx, orgID, created.ID, created.Key.ID, rumtypes.KeyOverlapOneHour)
	require.NoError(t, err)

	content, err := module.IngestPolicyContent(ctx, time.Now())
	require.NoError(t, err)
	assert.Len(t, content.Keys, 2)
	content, err = module.IngestPolicyContent(ctx, time.Now().Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, content.Keys, 1, "the expired key is left out at a later time")
	assert.Equal(t, rotated.ID.StringValue(), content.Keys[0].ID)
}

func originsPostable(name string, n int) string {
	origins := make([]string, n)
	for i := range origins {
		origins[i] = fmt.Sprintf(`"https://%s-origin-%02d.a-rather-long-subdomain.example.com"`, name, i)
	}
	return fmt.Sprintf(`{"name":%q,"platform":"web","environment":"production","allowedOrigins":[%s]}`, name, strings.Join(origins, ","))
}

// Valid applications with 50 origins each fill the 24 MiB cap with far
// fewer than 10 000 of them. A change that would grow the policy past it
// is refused; one that shrinks it, a revocation or a deletion never is,
// and what is held still publishes.
func TestModuleIngestBudget(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	db := module.store.(*store).sqlstore.BunDB()

	big := func(name string) *rumtypes.Application {
		return rumtypes.NewApplication(orgID, "admin@example.com", newTestPostable(t, originsPostable(name, 50)))
	}
	size := ingestBudget(big("app-00000"), rumtypes.KeyCounts{Usable: 1})
	n := (ingestpolicy.MaxSize - ingestEnvelope) / size
	now := time.Now()
	applications := make([]*rumtypes.StorableApplication, 0, n)
	keys := make([]*rumtypes.ApplicationKey, 0, n)
	for i := range n {
		application := big(fmt.Sprintf("app-%05d", i))
		require.NoError(t, application.Validate())
		storable, err := rumtypes.NewStorableApplication(application)
		require.NoError(t, err)
		applications = append(applications, storable)
		key, _, err := rumtypes.NewApplicationKey(orgID, application.ID, now)
		require.NoError(t, err)
		keys = append(keys, key)
	}
	_, err := db.NewInsert().Model(&applications).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&keys).Exec(ctx)
	require.NoError(t, err)
	t.Logf("%d applications of %d bytes at most fill the cap", n, size)

	_, err = module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, originsPostable("one-more", 50)))
	require.Error(t, err)
	assert.True(t, errors.Asc(err, rumtypes.ErrCodeApplicationLimit), "%v", err)

	// With the cap at exactly what is held, any growth is refused.
	first, err := module.Get(ctx, orgID, applications[0].ID)
	require.NoError(t, err)
	module.ingestMaxSize = ingestEnvelope + n*size
	grow := &rumtypes.UpdatableApplication{Name: first.Name, Environment: "production-eu", AllowedOrigins: first.AllowedOrigins, AllowedPackageNames: []string{}, TracePropagationURLs: []string{}, SampleRate: 1, PIIPolicy: first.PIIPolicy}
	_, err = module.Update(ctx, orgID, first.ID, grow)
	require.Error(t, err, "growing past the cap is refused")
	assert.True(t, errors.Asc(err, rumtypes.ErrCodeApplicationLimit), "%v", err)

	shrink := &rumtypes.UpdatableApplication{Name: first.Name, Environment: "production", AllowedOrigins: []string{}, AllowedPackageNames: []string{}, TracePropagationURLs: []string{}, SampleRate: 1, PIIPolicy: rumtypes.NewDefaultPIIPolicy()}
	_, err = module.Update(ctx, orgID, first.ID, shrink)
	require.NoError(t, err, "shrinking is never refused")
	module.ingestMaxSize = ingestpolicy.MaxSize
	_, err = module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"small","platform":"web","environment":"production"}`))
	require.NoError(t, err, "the room freed is usable")

	require.NoError(t, module.RevokeKey(ctx, orgID, applications[1].ID, keys[1].ID), "a revocation is never refused")
	require.NoError(t, module.Delete(ctx, orgID, applications[2].ID), "a deletion is never refused")

	content, err := module.IngestPolicyContent(ctx, time.Now())
	require.NoError(t, err)
	data, err := json.Marshal(&ingestpolicy.Policy{SchemaVersion: 1, Version: 1, IssuedAt: "2026-11-03T12:00:00Z", Keys: content.Keys, RUMApplications: content.Applications})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(data), ingestpolicy.MaxSize, "what is held still publishes")
	_, err = ingestpolicy.Parse(data)
	require.NoError(t, err)
}

// budgetTotal is the policy's room as checkIngestBudget counts it.
func budgetTotal(t *testing.T, module *module) int {
	t.Helper()
	ctx := context.Background()
	storables, err := module.store.ListAllApplications(ctx, ingestpolicy.MaxApplications+1)
	require.NoError(t, err)
	counts, err := module.store.CountUsableKeys(ctx, time.Now())
	require.NoError(t, err)
	total := ingestEnvelope
	for _, storable := range storables {
		application, err := rumtypes.NewApplicationFromStorable(storable)
		require.NoError(t, err)
		total += ingestBudget(application, counts[storable.ID])
	}
	return total
}

func encodedPolicySize(t *testing.T, module *module) int {
	t.Helper()
	content, err := module.IngestPolicyContent(context.Background(), time.Now())
	require.NoError(t, err)
	data, err := json.Marshal(&ingestpolicy.Policy{SchemaVersion: 1, Version: 1, IssuedAt: "2026-11-03T12:00:00Z", Keys: content.Keys, RUMApplications: content.Applications})
	require.NoError(t, err)
	return len(data)
}

// An earlier release could leave two active keys on an application, which
// the two-key assumption would undercount: the budget counts the keys
// actually usable, so a rotation of that state is weighed, and the room it
// reserves is never below the policy's real size.
func TestModuleIngestBudgetCountsUsableKeys(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	created, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, originsPostable("legacy", 50)))
	require.NoError(t, err)
	extra, _, err := rumtypes.NewApplicationKey(orgID, created.ID, time.Now())
	require.NoError(t, err)
	_, err = module.store.(*store).sqlstore.BunDB().NewInsert().Model(extra).Exec(ctx)
	require.NoError(t, err, "two active keys, as concurrent CreateKey calls could leave")

	counts, err := module.store.CountUsableKeys(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, rumtypes.KeyCounts{Usable: 2}, counts[created.ID])
	assert.LessOrEqual(t, encodedPolicySize(t, module), budgetTotal(t, module))

	// The legacy state's room is over the cap: a rotation, which adds a
	// key, is refused even though that room already counts it.
	module.ingestMaxSize = budgetTotal(t, module) - 1
	_, err = module.RotateKey(ctx, orgID, created.ID, created.Key.ID, rumtypes.KeyOverlapOneDay)
	require.Error(t, err, "the rotation adds a key past the cap")
	assert.True(t, errors.Asc(err, rumtypes.ErrCodeApplicationLimit), "%v", err)

	module.ingestMaxSize = ingestpolicy.MaxSize
	_, err = module.RotateKey(ctx, orgID, created.ID, created.Key.ID, rumtypes.KeyOverlapOneDay)
	require.NoError(t, err)
	counts, err = module.store.CountUsableKeys(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, rumtypes.KeyCounts{Usable: 3, Expiring: 1}, counts[created.ID])
	assert.LessOrEqual(t, encodedPolicySize(t, module), budgetTotal(t, module), "the room covers the real size")

	// A revocation shrinks the room and is never weighed.
	module.ingestMaxSize = 0
	require.NoError(t, module.RevokeKey(ctx, orgID, created.ID, extra.ID))
}

// clockStore reports a database clock of its own and records the time the
// keys are counted at.
type clockStore struct {
	rumtypes.Store
	now       time.Time
	countedAt time.Time
}

func (s *clockStore) DatabaseNow(context.Context) (time.Time, error) { return s.now, nil }
func (s *clockStore) CountUsableKeys(ctx context.Context, at time.Time) (map[valuer.UUID]rumtypes.KeyCounts, error) {
	s.countedAt = at
	return s.Store.CountUsableKeys(ctx, at)
}

// The budget counts keys at the database's clock, which the revisions
// decide at too, not at this process's: a process clock ahead would drop
// keys the policy still holds and undercount it.
func TestModuleIngestBudgetAtDatabaseClock(t *testing.T) {
	ctx := context.Background()
	module, orgID := newTestModule(t)
	behind := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	clocked := &clockStore{Store: module.store, now: behind}
	module.store = clocked

	created, err := module.Create(ctx, orgID, "admin@example.com", newTestPostable(t, `{"name":"shop","platform":"web","environment":"production"}`))
	require.NoError(t, err)
	assert.Equal(t, behind, clocked.countedAt)

	// A key expired by this process's clock but not by the database's is
	// counted, as a revision at the database's clock would publish it.
	expired, _, err := rumtypes.NewApplicationKey(orgID, created.ID, behind)
	require.NoError(t, err)
	past := time.Now().Add(-time.Hour)
	expired.ExpiresAt = &past
	_, err = module.store.(*clockStore).Store.(*store).sqlstore.BunDB().NewInsert().Model(expired).Exec(ctx)
	require.NoError(t, err)
	counts, err := module.store.CountUsableKeys(ctx, clocked.now)
	require.NoError(t, err)
	assert.Equal(t, rumtypes.KeyCounts{Usable: 2, Expiring: 1}, counts[created.ID])
}
