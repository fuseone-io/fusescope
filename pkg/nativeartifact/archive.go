package nativeartifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	stderrors "errors"
	"io"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/modules/rumapplication"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/uptrace/bun"
)

const (
	binaryVersion  int64 = 0
	maxBinaryBytes       = 16 << 20
	maxIndexBytes        = 16 << 20
)

var (
	errQuotaExceeded = errors.MustNewCode("native_artifact_quota_exceeded")
	errBlobNotFound  = errors.MustNewCode("native_artifact_blob_not_found")
)

type artifactBlob struct {
	bun.BaseModel `bun:"table:native_artifact_blob"`

	ID          valuer.UUID `bun:"id,pk"`
	OrgID       valuer.UUID
	CandidateID *valuer.UUID
	Version     int64
	Digest      string
	Size        int64
	DetachedAt  *time.Time
}

func (blob artifactBlob) storageKey() string {
	return "native/" + blob.OrgID.StringValue() + "/" + blob.ID.StringValue()
}

type archiveFile struct {
	version int64
	digest  string
	content []byte
}

func newArchiveFile(version int64, content []byte) archiveFile {
	sum := sha256.Sum256(content)
	return archiveFile{version: version, digest: hex.EncodeToString(sum[:]), content: content}
}

// Admission contains the identity and derived index validated by the native
// artifact intake. Index versions are immutable for a given candidate.
type Admission struct {
	Key          BinaryKey
	Binary       []byte
	Index        []byte
	IndexVersion int64
	Origin       UploadContext
}

// Archive stores binaries and derived indexes under organization-level quotas.
type Archive struct {
	store *Store
	files rumapplication.SourceMapStorage
}

// NewArchive takes a storage backend whose Delete removes any incomplete write
// for its key. Each key is assigned to a single write by the archive.
func NewArchive(store *Store, files rumapplication.SourceMapStorage) *Archive {
	return &Archive{store: store, files: files}
}

// Admit reserves quota before writing any bytes and publishes the metadata
// and both references in a single transaction.
func (archive *Archive) Admit(ctx context.Context, orgID valuer.UUID, quotaBytes int64, input Admission) (*Candidate, error) {
	if quotaBytes < 0 || input.IndexVersion <= binaryVersion ||
		len(input.Binary) == 0 || len(input.Binary) > maxBinaryBytes ||
		len(input.Index) == 0 || len(input.Index) > maxIndexBytes {
		return nil, errors.NewInvalidInputf(errInvalidCandidate, "invalid native artifact size, index version, or quota")
	}
	binary := newArchiveFile(binaryVersion, input.Binary)
	if err := validateCandidate(orgID, input.Key, binary.digest, int64(len(binary.content)), input.Origin); err != nil {
		return nil, err
	}
	files := []archiveFile{binary, newArchiveFile(input.IndexVersion, input.Index)}
	reservations, err := archive.reserve(ctx, orgID, quotaBytes, input.Key, files)
	if err != nil {
		return nil, err
	}

	var candidate *Candidate
	err = archive.withOrgLock(ctx, orgID, func(ctx context.Context, tx bun.Tx) error {
		var err error
		candidate, err = recordCandidate(ctx, tx, orgID, input.Key, binary.digest, int64(len(binary.content)), input.Origin)
		if err != nil {
			return err
		}
		for _, file := range files {
			if err := archive.publish(ctx, tx, *candidate, file, reservations[file.version]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if len(reservations) > 0 {
			if cleanupErr := archive.discard(context.WithoutCancel(ctx), orgID, reservations); cleanupErr != nil {
				err = stderrors.Join(err, cleanupErr)
			}
		}
		return nil, err
	}
	return candidate, nil
}

func (archive *Archive) reserve(ctx context.Context, orgID valuer.UUID, quotaBytes int64, key BinaryKey, files []archiveFile) (map[int64]valuer.UUID, error) {
	reservations := make(map[int64]valuer.UUID, len(files))
	err := archive.withOrgLock(ctx, orgID, func(ctx context.Context, tx bun.Tx) error {
		var candidate Candidate
		err := candidatesFor(tx, &candidate, orgID, key).Where("digest = ?", files[0].digest).Scan(ctx)
		if err != nil && !stderrors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := time.Now().UTC()
		var pending []artifactBlob
		var reservedBytes int64
		for _, file := range files {
			if !candidate.ID.IsZero() {
				existing, err := matchingBlob(ctx, tx, orgID, candidate.ID, file)
				if err != nil {
					return err
				}
				if existing {
					continue
				}
			}
			blob := artifactBlob{
				ID: valuer.GenerateUUID(), OrgID: orgID, Version: file.version,
				Digest: file.digest, Size: int64(len(file.content)), DetachedAt: &now,
			}
			pending = append(pending, blob)
			reservations[file.version] = blob.ID
			reservedBytes += blob.Size
		}
		if len(pending) == 0 {
			return nil
		}

		var usedBytes int64
		err = tx.NewSelect().Model((*artifactBlob)(nil)).ColumnExpr("COALESCE(SUM(size), 0)").
			Where("org_id = ?", orgID).Scan(ctx, &usedBytes)
		if err != nil {
			return err
		}
		if reservedBytes > quotaBytes-usedBytes {
			return errors.NewInvalidInputf(errQuotaExceeded, "native artifact quota exceeded")
		}
		_, err = tx.NewInsert().Model(&pending).Exec(ctx)
		return err
	})
	return reservations, err
}

func (archive *Archive) publish(ctx context.Context, tx bun.Tx, candidate Candidate, file archiveFile, reservationID valuer.UUID) error {
	existing, err := matchingBlob(ctx, tx, candidate.OrgID, candidate.ID, file)
	if err != nil {
		return err
	}
	if existing {
		if reservationID.IsZero() {
			return nil
		}
		// A concurrent admission published the same content after this attempt reserved space.
		_, err = tx.NewDelete().Model((*artifactBlob)(nil)).
			Where("org_id = ?", candidate.OrgID).Where("id = ?", reservationID).
			Where("candidate_id IS NULL").Exec(ctx)
		return err
	}
	var reservation artifactBlob
	err = tx.NewSelect().Model(&reservation).
		Where("org_id = ?", candidate.OrgID).Where("id = ?", reservationID).
		Where("candidate_id IS NULL").Scan(ctx)
	if stderrors.Is(err, sql.ErrNoRows) {
		return errors.NewInternalf(errors.CodeInternal, "native artifact reservation is no longer available")
	}
	if err != nil {
		return err
	}
	if err := archive.files.Put(ctx, reservation.storageKey(), bytes.NewReader(file.content)); err != nil {
		return err
	}
	_, err = tx.NewUpdate().Model(&reservation).
		Set("candidate_id = ?", candidate.ID).Set("detached_at = NULL").WherePK().Exec(ctx)
	return err
}

func matchingBlob(ctx context.Context, db bun.IDB, orgID, candidateID valuer.UUID, file archiveFile) (bool, error) {
	blob, err := findBlob(ctx, db, orgID, candidateID, file.version)
	if stderrors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if blob.Digest != file.digest || blob.Size != int64(len(file.content)) {
		return false, errors.NewInvalidInputf(errInvalidCandidate, "native artifact version %d already has different content", file.version)
	}
	return true, nil
}

func findBlob(ctx context.Context, db bun.IDB, orgID, candidateID valuer.UUID, version int64) (artifactBlob, error) {
	var blob artifactBlob
	err := db.NewSelect().Model(&blob).Where("org_id = ?", orgID).
		Where("candidate_id = ?", candidateID).Where("version = ?", version).Scan(ctx)
	return blob, err
}

func (archive *Archive) OpenBinary(ctx context.Context, orgID, candidateID valuer.UUID) (io.ReadCloser, error) {
	return archive.open(ctx, orgID, candidateID, binaryVersion)
}

func (archive *Archive) OpenIndex(ctx context.Context, orgID, candidateID valuer.UUID, version int64) (io.ReadCloser, error) {
	if version <= binaryVersion {
		return nil, errors.NewInvalidInputf(errInvalidCandidate, "invalid native artifact index version")
	}
	return archive.open(ctx, orgID, candidateID, version)
}

func (archive *Archive) open(ctx context.Context, orgID, candidateID valuer.UUID, version int64) (io.ReadCloser, error) {
	blob, err := findBlob(ctx, archive.store.sqlstore.BunDBCtx(ctx), orgID, candidateID, version)
	if err != nil {
		return nil, archive.store.sqlstore.WrapNotFoundErrf(err, errBlobNotFound, "native artifact content not found")
	}
	return archive.files.Open(ctx, blob.storageKey())
}

// Delete retires a candidate and all its index versions. Management callers
// are responsible for authorization and auditing.
func (archive *Archive) Delete(ctx context.Context, orgID, candidateID valuer.UUID) error {
	return archive.retire(ctx, orgID, "id = ?", candidateID)
}

// Expire retires candidates created before cutoff. Their files still count
// against quota until Collect removes them.
func (archive *Archive) Expire(ctx context.Context, orgID valuer.UUID, cutoff time.Time) error {
	return archive.retire(ctx, orgID, "created_at < ?", cutoff.UTC())
}

func (archive *Archive) retire(ctx context.Context, orgID valuer.UUID, match string, value any) error {
	return archive.withOrgLock(ctx, orgID, func(ctx context.Context, tx bun.Tx) error {
		candidates := tx.NewSelect().Model((*Candidate)(nil)).Column("id").
			Where("org_id = ?", orgID).Where(match, value)
		_, err := tx.NewUpdate().Model((*artifactBlob)(nil)).
			Set("candidate_id = NULL").Set("detached_at = ?", time.Now().UTC()).
			Where("org_id = ?", orgID).Where("candidate_id IN (?)", candidates).Exec(ctx)
		if err != nil {
			return err
		}
		_, err = tx.NewDelete().Model((*Upload)(nil)).Where("candidate_id IN (?)", candidates).Exec(ctx)
		if err != nil {
			return err
		}
		_, err = tx.NewDelete().Model((*Candidate)(nil)).Where("id IN (?)", candidates).Exec(ctx)
		return err
	})
}

// Collect removes files detached or reserved before cutoff. Callers choose
// a grace period by supplying a cutoff in the past.
func (archive *Archive) Collect(ctx context.Context, orgID valuer.UUID, cutoff time.Time) error {
	return archive.withOrgLock(ctx, orgID, func(ctx context.Context, tx bun.Tx) error {
		var blobs []artifactBlob
		err := detachedBlobs(tx, orgID, &blobs).Where("detached_at <= ?", cutoff.UTC()).Scan(ctx)
		if err != nil {
			return err
		}
		return archive.deleteDetached(ctx, tx, blobs)
	})
}

func (archive *Archive) discard(ctx context.Context, orgID valuer.UUID, reservations map[int64]valuer.UUID) error {
	ids := make([]valuer.UUID, 0, len(reservations))
	for _, id := range reservations {
		ids = append(ids, id)
	}
	return archive.withOrgLock(ctx, orgID, func(ctx context.Context, tx bun.Tx) error {
		var blobs []artifactBlob
		err := detachedBlobs(tx, orgID, &blobs).Where("id IN (?)", bun.In(ids)).Scan(ctx)
		if err != nil {
			return err
		}
		return archive.deleteDetached(ctx, tx, blobs)
	})
}

func detachedBlobs(tx bun.Tx, orgID valuer.UUID, blobs *[]artifactBlob) *bun.SelectQuery {
	return tx.NewSelect().Model(blobs).Where("org_id = ?", orgID).Where("candidate_id IS NULL")
}

func (archive *Archive) deleteDetached(ctx context.Context, tx bun.Tx, blobs []artifactBlob) error {
	for _, blob := range blobs {
		if err := archive.files.Delete(ctx, blob.storageKey()); err != nil {
			return err
		}
		if _, err := tx.NewDelete().Model(&blob).WherePK().Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (archive *Archive) withOrgLock(ctx context.Context, orgID valuer.UUID, run func(context.Context, bun.Tx) error) error {
	return archive.store.sqlstore.BunDB().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The write starts before reading quota or references. PostgreSQL locks
		// this organization's row and SQLite serializes the write transaction.
		_, err := tx.ExecContext(ctx, "INSERT INTO native_artifact_lock (org_id) VALUES (?) ON CONFLICT (org_id) DO UPDATE SET org_id = EXCLUDED.org_id", orgID)
		if err != nil {
			return err
		}
		return run(ctx, tx)
	})
}
