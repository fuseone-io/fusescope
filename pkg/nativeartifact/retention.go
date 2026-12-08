package nativeartifact

import (
	"context"
	"sync"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/valuer"
)

const detachedGracePeriod = time.Hour

type Config struct {
	// Maximum age of native candidates in the pilot. Zero keeps live candidates
	// until an organization retention policy is available.
	Retention time.Duration `mapstructure:"retention"`

	// How often to retire expired candidates and recycle detached files.
	CleanupInterval time.Duration `mapstructure:"cleanup_interval"`
	Intake          IntakeConfig  `mapstructure:"intake"`
}

func NewConfigFactory() factory.ConfigFactory {
	return factory.NewConfigFactory(factory.MustNewName("nativeartifacts"), func() factory.Config {
		return &Config{CleanupInterval: time.Hour}
	})
}

func (config Config) Validate() error {
	if config.Retention < 0 || config.CleanupInterval <= 0 {
		return errors.NewInvalidInputf(errors.CodeInvalidInput, "nativeartifacts.retention must be nonnegative and cleanup_interval positive")
	}
	return config.Intake.validate()
}

// Sweep runs retention and cleanup only for organizations with eligible
// candidates or detached files. Detached files get a grace period after
// expiry, and a failed cleanup leaves its reservation in place for retry.
func (archive *Archive) Sweep(ctx context.Context, now time.Time, retention time.Duration) error {
	expiry := now.Add(-retention).UTC()
	collection := now.Add(-detachedGracePeriod).UTC()
	var organizations []struct{ OrgID valuer.UUID }
	err := archive.store.sqlstore.BunDBCtx(ctx).NewRaw(`
		SELECT org_id FROM native_artifact_blob
		WHERE candidate_id IS NULL AND detached_at <= ?
		UNION
		SELECT org_id FROM native_artifact_candidate
		WHERE ? AND created_at < ?
	`, collection, retention > 0, expiry).Scan(ctx, &organizations)
	if err != nil {
		return err
	}

	var failures []error
	for _, organization := range organizations {
		orgID := organization.OrgID
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if retention > 0 {
			if err := archive.Expire(ctx, orgID, expiry); err != nil {
				failures = append(failures, errors.WrapInternalf(err, errors.CodeInternal, "failed to expire native artifacts for organization %s", orgID))
			}
		}
		if err := archive.Collect(ctx, orgID, collection); err != nil {
			failures = append(failures, errors.WrapInternalf(err, errors.CodeInternal, "failed to collect native artifacts for organization %s", orgID))
		}
	}
	return errors.Join(failures...)
}

type retentionService struct {
	settings factory.ScopedProviderSettings
	archive  *Archive
	config   Config
	stop     chan struct{}
	stopOnce sync.Once
}

func NewRetentionService(settings factory.ProviderSettings, archive *Archive, config Config) factory.Service {
	return &retentionService{
		settings: factory.NewScopedProviderSettings(settings, "github.com/fuseone-io/fusescope/pkg/nativeartifact"),
		archive:  archive,
		config:   config,
		stop:     make(chan struct{}),
	}
}

func (service *retentionService) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-service.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	ticker := time.NewTicker(service.config.CleanupInterval)
	defer ticker.Stop()
	for {
		if err := service.archive.Sweep(ctx, time.Now(), service.config.Retention); err != nil && ctx.Err() == nil {
			service.settings.Logger().WarnContext(ctx, "native artifact maintenance failed, retrying at the next interval", errors.Attr(err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (service *retentionService) Stop(context.Context) error {
	service.stopOnce.Do(func() { close(service.stop) })
	return nil
}
