// Package nativeartifact stores metadata shared by crash symbolication and profiling.
package nativeartifact

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/sqlstore"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/uptrace/bun"
)

const (
	KindDebugInfo = "debuginfo"
	KindDSYM      = "dsym"

	// Bound the composite provenance key by bytes on both metastore engines.
	maxUploadContextFieldBytes = 512
)

var errInvalidCandidate = errors.MustNewCode("invalid_native_artifact_candidate")

// BinaryKey identifies the binary independently of any uploaded contents.
type BinaryKey struct {
	Kind         string
	Identity     string
	Architecture string
}

type Candidate struct {
	bun.BaseModel `bun:"table:native_artifact_candidate"`

	ID    valuer.UUID `bun:"id,pk"`
	OrgID valuer.UUID `bun:"org_id"`
	BinaryKey
	Digest    string
	Size      int64
	CreatedAt time.Time
}

// UploadContext describes the authenticated uploader and optional release
// context. An application identifies provenance for an organization-owned file.
type UploadContext struct {
	Uploader      string
	ApplicationID valuer.UUID
	Release       string
	Service       string
}

type Upload struct {
	bun.BaseModel `bun:"table:native_artifact_upload"`

	CandidateID   valuer.UUID
	Uploader      string
	ApplicationID string
	Release       string `bun:"release_name"`
	Service       string `bun:"service_name"`
	UploadedAt    time.Time
}

type Store struct {
	sqlstore sqlstore.SQLStore
}

func NewStore(store sqlstore.SQLStore) *Store {
	return &Store{sqlstore: store}
}

// Record stores metadata for a file whose identity and digest were already
// validated by intake. A repeated digest reuses the candidate and each
// distinct uploader/context retains its first upload time.
func (store *Store) Record(ctx context.Context, orgID valuer.UUID, key BinaryKey, digest string, size int64, origin UploadContext) (*Candidate, error) {
	if err := validateCandidate(orgID, key, digest, size, origin); err != nil {
		return nil, err
	}
	var candidate *Candidate
	err := store.sqlstore.RunInTxCtx(ctx, nil, func(ctx context.Context) error {
		var err error
		candidate, err = recordCandidate(ctx, store.sqlstore.BunDBCtx(ctx), orgID, key, digest, size, origin)
		return err
	})
	if err != nil {
		return nil, err
	}
	return candidate, nil
}

func validateCandidate(orgID valuer.UUID, key BinaryKey, digest string, size int64, origin UploadContext) error {
	if orgID.IsZero() || !validKey(key) || len(digest) != 64 || !canonicalHex(digest) || size <= 0 {
		return errors.NewInvalidInputf(errInvalidCandidate, "invalid native artifact metadata")
	}
	if strings.TrimSpace(origin.Uploader) == "" || len(origin.Uploader) > maxUploadContextFieldBytes ||
		len(origin.Release) > maxUploadContextFieldBytes || len(origin.Service) > maxUploadContextFieldBytes {
		return errors.NewInvalidInputf(errInvalidCandidate, "invalid native artifact upload context")
	}

	return nil
}

func recordCandidate(ctx context.Context, db bun.IDB, orgID valuer.UUID, key BinaryKey, digest string, size int64, origin UploadContext) (*Candidate, error) {
	now := time.Now().UTC()
	candidate := &Candidate{
		ID:        valuer.GenerateUUID(),
		OrgID:     orgID,
		BinaryKey: key,
		Digest:    digest,
		Size:      size,
		CreatedAt: now,
	}
	_, err := db.NewInsert().Model(candidate).
		On("CONFLICT (org_id, kind, identity, architecture, digest) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to record native artifact candidate")
	}

	err = candidatesFor(db, candidate, orgID, key).Where("digest = ?", digest).Scan(ctx)
	if err != nil {
		return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to read native artifact candidate")
	}
	if candidate.Size != size {
		return nil, errors.NewInvalidInputf(errInvalidCandidate, "size differs from existing native artifact digest")
	}

	upload := &Upload{
		CandidateID: candidate.ID,
		Uploader:    origin.Uploader,
		Release:     origin.Release,
		Service:     origin.Service,
		UploadedAt:  now,
	}
	if !origin.ApplicationID.IsZero() {
		owned, err := db.NewSelect().Table("rum_application").
			Where("org_id = ?", orgID).Where("id = ?", origin.ApplicationID).Exists(ctx)
		if err != nil {
			return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to verify native artifact application")
		}
		if !owned {
			return nil, errors.NewInvalidInputf(errInvalidCandidate, "native artifact application is outside the organization")
		}
		upload.ApplicationID = origin.ApplicationID.StringValue()
	}

	_, err = db.NewInsert().Model(upload).
		On("CONFLICT (candidate_id, uploader, application_id, release_name, service_name) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to record native artifact upload provenance")
	}
	return candidate, nil
}

// List returns every candidate for the organization's binary. Selection and
// verification are separate from metadata lookup.
func (store *Store) List(ctx context.Context, orgID valuer.UUID, key BinaryKey) ([]Candidate, error) {
	var candidates []Candidate
	if err := candidatesFor(store.sqlstore.BunDBCtx(ctx), &candidates, orgID, key).Order("digest ASC").Scan(ctx); err != nil {
		return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to list native artifact candidates")
	}
	return candidates, nil
}

func (store *Store) ListUploads(ctx context.Context, orgID valuer.UUID, candidateID valuer.UUID) ([]Upload, error) {
	var uploads []Upload
	db := store.sqlstore.BunDBCtx(ctx)
	candidate := db.NewSelect().Model((*Candidate)(nil)).Column("id").
		Where("org_id = ?", orgID).Where("id = ?", candidateID)
	if err := db.NewSelect().Model(&uploads).Where("candidate_id IN (?)", candidate).
		Order("uploaded_at ASC", "uploader ASC", "application_id ASC", "release_name ASC", "service_name ASC").Scan(ctx); err != nil {
		return nil, errors.WrapInternalf(err, errors.CodeInternal, "failed to list native artifact upload provenance")
	}
	return uploads, nil
}

func candidatesFor(db bun.IDB, model any, orgID valuer.UUID, key BinaryKey) *bun.SelectQuery {
	return db.NewSelect().Model(model).
		Where("org_id = ?", orgID).
		Where("kind = ?", key.Kind).
		Where("identity = ?", key.Identity).
		Where("architecture = ?", key.Architecture)
}

func validKey(key BinaryKey) bool {
	switch key.Kind {
	case KindDebugInfo:
		if len(key.Identity) > 128 {
			return false
		}
		switch key.Architecture {
		case "arm", "arm64", "x86", "x86_64":
			return canonicalHex(key.Identity)
		}
	case KindDSYM:
		return len(key.Identity) == 32 && canonicalHex(key.Identity) &&
			(key.Architecture == "arm64" || key.Architecture == "x86_64")
	}
	return false
}

func canonicalHex(value string) bool {
	if value == "" || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
