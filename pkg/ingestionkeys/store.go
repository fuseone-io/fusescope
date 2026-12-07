// Package ingestionkeys manages organization-scoped secret ingestion keys.
package ingestionkeys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/fuseone-io/fusescope-collector-server/components/pkg/ingestpolicy"
	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/sqlstore"
	"github.com/fuseone-io/fusescope/pkg/types/ingesttypes"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/uptrace/bun"
)

const (
	SecretPrefix = "fs_ing_"
	secretBytes  = 20
	secretLength = len(SecretPrefix) + 32
)

var (
	secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)
	errInvalidKey  = errors.MustNewCode("invalid_ingestion_key")
	errKeyNotFound = errors.MustNewCode("ingestion_key_not_found")
	errKeyRotation = errors.MustNewCode("ingestion_key_rotation_conflict")
)

type Key struct {
	bun.BaseModel `bun:"table:ingestion_key"`

	ID         valuer.UUID `bun:"id,pk"`
	OrgID      valuer.UUID
	Name       string
	Hash       string `bun:"key_hash" json:"-"`
	Kind       string
	Signals    []string `bun:"type:text"`
	Tags       []string `bun:"type:text"`
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	RotationID *valuer.UUID
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type Params struct {
	Name      string
	Signals   []string
	Tags      []string
	ExpiresAt *time.Time
}

type CreatedKey struct {
	ID    valuer.UUID
	Value string
}

type Store struct {
	db          sqlstore.SQLStore
	checkPolicy func(context.Context) error
}

func NewStore(db sqlstore.SQLStore) *Store {
	return &Store{db: db}
}

// WithPolicyCheck validates a proposed change against the combined snapshot
// before the revision and key commit. The check reads the caller's transaction.
func (store *Store) WithPolicyCheck(check func(context.Context) error) *Store {
	return &Store{db: store.db, checkPolicy: check}
}

// Create returns the plaintext once, after the key and policy change commit.
func (store *Store) Create(ctx context.Context, orgID valuer.UUID, params Params) (*CreatedKey, error) {
	var created *CreatedKey
	err := store.write(ctx, true, func(ctx context.Context, db bun.IDB, now time.Time) (bool, error) {
		key, value, err := newKey(orgID, params, now)
		if err != nil {
			return false, err
		}
		if _, err := db.NewInsert().Model(key).Exec(ctx); err != nil {
			return false, err
		}
		created = &CreatedKey{ID: key.ID, Value: value}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// Rotate creates a replacement and shortens the previous key's lifetime to
// the overlap, preserving any earlier expiry. A concurrent retry cannot
// mint another replacement for the same key.
func (store *Store) Rotate(ctx context.Context, orgID, id valuer.UUID, overlap time.Duration) (*CreatedKey, error) {
	if overlap != time.Hour && overlap != 24*time.Hour && overlap != 7*24*time.Hour {
		return nil, errors.NewInvalidInputf(errInvalidKey, "ingestion key rotation overlap must be 1h, 24h or 7d")
	}
	var created *CreatedKey
	err := store.write(ctx, true, func(ctx context.Context, db bun.IDB, now time.Time) (bool, error) {
		previous, err := store.get(ctx, db, orgID, id)
		if err != nil {
			return false, err
		}
		if !previous.usableAt(now) || previous.RotationID != nil {
			return false, errors.Newf(errors.TypeAlreadyExists, errKeyRotation, "ingestion key is revoked, expired or already rotated")
		}
		pending, err := db.NewSelect().Model((*Key)(nil)).
			Where("org_id = ?", orgID).Where("rotation_id = ?", id).
			Where("revoked_at IS NULL").Where("expires_at > ?", now).Exists(ctx)
		if err != nil {
			return false, err
		}
		if pending {
			return false, errors.Newf(errors.TypeAlreadyExists, errKeyRotation, "ingestion key already has a previous key in its overlap")
		}
		next, value, err := newKey(orgID, Params{Name: previous.Name, Signals: previous.Signals, Tags: previous.Tags, ExpiresAt: previous.ExpiresAt}, now)
		if err != nil {
			return false, err
		}
		if _, err := db.NewInsert().Model(next).Exec(ctx); err != nil {
			return false, err
		}
		expires := now.Add(overlap).Truncate(time.Second)
		if previous.ExpiresAt != nil && previous.ExpiresAt.Before(expires) {
			expires = *previous.ExpiresAt
		}
		_, err = db.NewUpdate().Model(previous).WherePK().
			Set("rotation_id = ?", next.ID).Set("expires_at = ?", expires).Set("updated_at = ?", now).Exec(ctx)
		if err != nil {
			return false, err
		}
		created = &CreatedKey{ID: next.ID, Value: value}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (store *Store) Revoke(ctx context.Context, orgID, id valuer.UUID) error {
	return store.write(ctx, false, func(ctx context.Context, db bun.IDB, now time.Time) (bool, error) {
		key, err := store.get(ctx, db, orgID, id)
		if err != nil || key.RevokedAt != nil {
			return false, err
		}
		_, err = db.NewUpdate().Model(key).WherePK().
			Set("revoked_at = ?", now).Set("updated_at = ?", now).Exec(ctx)
		return err == nil, err
	})
}

func (store *Store) Update(ctx context.Context, orgID, id valuer.UUID, params Params) error {
	return store.write(ctx, true, func(ctx context.Context, db bun.IDB, now time.Time) (bool, error) {
		key, err := store.get(ctx, db, orgID, id)
		if err != nil {
			return false, err
		}
		if !key.usableAt(now) {
			return false, errors.NewNotFoundf(errKeyNotFound, "usable ingestion key not found")
		}
		if key.RotationID != nil {
			return false, errors.Newf(errors.TypeAlreadyExists, errKeyRotation, "the previous key is in rotation")
		}
		if params.Signals == nil {
			params.Signals = key.Signals
		}
		key.Name, key.Signals, key.Tags, key.ExpiresAt = params.Name, params.Signals, params.Tags, params.ExpiresAt
		if err := validateKey(key, now); err != nil {
			return false, err
		}
		key.UpdatedAt = now
		_, err = db.NewUpdate().Model(key).WherePK().
			Column("name", "signals", "tags", "expires_at", "updated_at").Exec(ctx)
		return err == nil, err
	})
}

func (store *Store) Get(ctx context.Context, orgID, id valuer.UUID) (*Key, error) {
	key, err := store.get(ctx, store.db.BunDBCtx(ctx), orgID, id)
	if err != nil {
		return nil, err
	}
	if key.RevokedAt != nil {
		return nil, errors.NewNotFoundf(errKeyNotFound, "ingestion key not found")
	}
	return key, nil
}

func (store *Store) List(ctx context.Context, orgID valuer.UUID, search string, page, perPage int) ([]Key, int, error) {
	if page < 1 || perPage < 1 || perPage > 1000 || page-1 > math.MaxInt/perPage {
		return nil, 0, errors.NewInvalidInputf(errInvalidKey, "invalid ingestion key pagination")
	}
	var keys []Key
	query := store.db.BunDBCtx(ctx).NewSelect().Model(&keys).
		Where("org_id = ?", orgID).Where("revoked_at IS NULL")
	if search != "" {
		pattern := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(search))
		query = query.Where("LOWER(name) LIKE ? ESCAPE '!'", "%"+pattern+"%")
	}
	count, err := query.Order("id DESC").Limit(int64(perPage)).Offset(int64((page - 1) * perPage)).ScanAndCount(ctx)
	return keys, int(count), err
}

func (store *Store) get(ctx context.Context, db bun.IDB, orgID, id valuer.UUID) (*Key, error) {
	var key Key
	err := db.NewSelect().Model(&key).Where("org_id = ?", orgID).Where("id = ?", id).Scan(ctx)
	if err != nil {
		return nil, store.db.WrapNotFoundErrf(err, errKeyNotFound, "ingestion key not found")
	}
	return &key, nil
}

// Authenticate rechecks the key against the database's current state for
// the requested signal and gives the caller the authoritative organization.
func (store *Store) Authenticate(ctx context.Context, secret, signal string) (*Key, error) {
	denied := errors.Newf(errors.TypeUnauthenticated, errors.CodeUnauthenticated, "ingestion key not authorized")
	if len(secret) != secretLength || !strings.HasPrefix(secret, SecretPrefix) {
		return nil, denied
	}
	db := store.db.BunDBCtx(ctx)
	now, err := ingesttypes.DatabaseNow(ctx, db)
	if err != nil {
		return nil, err
	}
	var key Key
	err = db.NewSelect().Model(&key).
		Where("key_hash = ?", hashSecret(secret)).
		Where("kind = ?", ingestpolicy.KindSecret).
		Where("revoked_at IS NULL").Where("(expires_at IS NULL OR expires_at > ?)", now).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	if !slices.Contains(key.Signals, signal) {
		return nil, denied
	}
	return &key, nil
}

func (store *Store) PolicyKeys(ctx context.Context, now time.Time) ([]ingestpolicy.Key, error) {
	var keys []Key
	err := store.db.BunDBCtx(ctx).NewSelect().Model(&keys).
		Where("kind = ?", ingestpolicy.KindSecret).
		Where("revoked_at IS NULL").Where("(expires_at IS NULL OR expires_at > ?)", now.UTC()).
		Order("id ASC").Limit(ingestpolicy.MaxKeys + 1).Scan(ctx)
	if err != nil {
		return nil, err
	}
	policy := make([]ingestpolicy.Key, 0, len(keys))
	for _, key := range keys {
		policy = append(policy, key.policyKey())
	}
	return policy, nil
}

func (store *Store) write(ctx context.Context, checkPolicy bool, change func(context.Context, bun.IDB, time.Time) (bool, error)) error {
	return store.db.RunInTxCtx(ctx, nil, func(ctx context.Context) error {
		db := store.db.BunDBCtx(ctx)
		if _, err := ingesttypes.LockRevision(ctx, db); err != nil {
			return err
		}
		now, err := ingesttypes.DatabaseNow(ctx, db)
		if err != nil {
			return err
		}
		changed, err := change(ctx, db, now)
		if err != nil || !changed {
			return err
		}
		if checkPolicy && store.checkPolicy != nil {
			if err := store.checkPolicy(ctx); err != nil {
				return err
			}
		}
		return ingesttypes.Touch(ctx, db, now)
	})
}

func newKey(orgID valuer.UUID, params Params, now time.Time) (*Key, string, error) {
	var random [secretBytes]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, "", errors.WrapInternalf(err, errors.CodeInternal, "cannot generate ingestion key")
	}
	secret := SecretPrefix + strings.ToLower(secretEncoding.EncodeToString(random[:]))
	key := &Key{
		ID: valuer.GenerateUUID(), OrgID: orgID, Hash: hashSecret(secret), Kind: ingestpolicy.KindSecret,
		Name: params.Name, Signals: params.Signals, Tags: params.Tags, ExpiresAt: params.ExpiresAt,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := validateKey(key, now); err != nil {
		return nil, "", err
	}
	return key, secret, nil
}

func validateKey(key *Key, now time.Time) error {
	key.Name = strings.TrimSpace(key.Name)
	if key.OrgID.IsZero() || len(key.Name) == 0 || len(key.Name) > ingestpolicy.MaxNameLength || strings.ContainsRune(key.Name, 0) {
		return errors.NewInvalidInputf(errInvalidKey, "invalid ingestion key organization or name")
	}
	if len(key.Signals) == 0 || len(key.Signals) > 5 || len(key.Tags) > 64 {
		return errors.NewInvalidInputf(errInvalidKey, "invalid ingestion key signals or tags")
	}
	for _, tag := range key.Tags {
		if len(tag) > ingestpolicy.MaxNameLength || strings.ContainsRune(tag, 0) {
			return errors.NewInvalidInputf(errInvalidKey, "invalid ingestion key tag")
		}
	}
	key.Tags = append([]string{}, key.Tags...)
	key.Signals = slices.Clone(key.Signals)
	slices.Sort(key.Signals)
	if key.ExpiresAt != nil {
		expires := key.ExpiresAt.UTC().Truncate(time.Second)
		if !expires.After(now) {
			return errors.NewInvalidInputf(errInvalidKey, "ingestion key expiry must be in the future")
		}
		key.ExpiresAt = &expires
	}
	if err := ingestpolicy.Validate(&ingestpolicy.Policy{
		Version: 1, IssuedAt: now.Format(time.RFC3339), Keys: []ingestpolicy.Key{key.policyKey()},
	}); err != nil {
		return errors.NewInvalidInputf(errInvalidKey, "invalid ingestion key signals or expiry")
	}
	return nil
}

func (key Key) usableAt(now time.Time) bool {
	return key.RevokedAt == nil && (key.ExpiresAt == nil || now.Before(*key.ExpiresAt))
}

func (key Key) policyKey() ingestpolicy.Key {
	var expires *string
	if key.ExpiresAt != nil {
		formatted := key.ExpiresAt.UTC().Format(time.RFC3339)
		expires = &formatted
	}
	return ingestpolicy.Key{
		ID: key.ID.StringValue(), SHA256: key.Hash, OrgID: key.OrgID.StringValue(), Kind: key.Kind,
		Signals: key.Signals, ExpiresAt: expires,
	}
}

func hashSecret(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}
