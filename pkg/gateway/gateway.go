package gateway

import (
	"context"
	"net/http"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/types/gatewaytypes"
	"github.com/fuseone-io/fusescope/pkg/types/rumtypes"
	"github.com/fuseone-io/fusescope/pkg/valuer"
)

var (
	ErrCodeGatewayUnsupported   = errors.MustNewCode("gateway_unsupported")
	ErrCodeInvalidGatewayConfig = errors.MustNewCode("invalid_gateway_config")
)

type Gateway interface {
	// Get Ingestions Keys (this is supposed to be for the current user but for now in gateway code this is ignoring the consumer user)
	GetIngestionKeys(ctx context.Context, orgID valuer.UUID, page, perPage int) (*gatewaytypes.GettableIngestionKeys, error)

	// Search Ingestion Keys by Name (this is supposed to be for the current user but for now in gateway code this is ignoring the consumer user)
	SearchIngestionKeysByName(ctx context.Context, orgID valuer.UUID, name string, page, perPage int) (*gatewaytypes.GettableIngestionKeys, error)

	// Get Ingestion Key
	GetIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string) (*gatewaytypes.IngestionKey, error)

	// Create Ingestion Key
	CreateIngestionKey(ctx context.Context, orgID valuer.UUID, params gatewaytypes.PostableIngestionKey) (*gatewaytypes.GettableCreatedIngestionKey, error)

	// Update Ingestion Key
	UpdateIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string, params gatewaytypes.PostableIngestionKey) error

	// Rotate Ingestion Key
	RotateIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string, overlap rumtypes.KeyOverlap) (*gatewaytypes.GettableCreatedIngestionKey, error)

	// Delete Ingestion Key
	DeleteIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string) error

	// Create Ingestion Key Limit
	CreateIngestionKeyLimit(ctx context.Context, orgID valuer.UUID, keyID string, signal string, limitConfig gatewaytypes.LimitConfig, tags []string) (*gatewaytypes.GettableCreatedIngestionKeyLimit, error)

	// Get Ingestion Key Limit
	GetIngestionKeyLimit(ctx context.Context, orgID valuer.UUID, limitID string) (*gatewaytypes.Limit, error)

	// Get Ingestion Key Limits
	GetIngestionKeyLimits(ctx context.Context, orgID valuer.UUID, keyID string) ([]gatewaytypes.Limit, error)

	// Update Ingestion Key Limit
	UpdateIngestionKeyLimit(ctx context.Context, orgID valuer.UUID, limitID string, limitConfig gatewaytypes.LimitConfig, tags []string) error

	// Delete Ingestion Key Limit
	DeleteIngestionKeyLimit(ctx context.Context, orgID valuer.UUID, limitID string) error
}

type Handler interface {
	GetIngestionKeys(http.ResponseWriter, *http.Request)

	SearchIngestionKeys(http.ResponseWriter, *http.Request)

	GetIngestionKey(http.ResponseWriter, *http.Request)

	CreateIngestionKey(http.ResponseWriter, *http.Request)

	UpdateIngestionKey(http.ResponseWriter, *http.Request)

	RotateIngestionKey(http.ResponseWriter, *http.Request)

	DeleteIngestionKey(http.ResponseWriter, *http.Request)

	CreateIngestionKeyLimit(http.ResponseWriter, *http.Request)

	GetIngestionKeyLimit(http.ResponseWriter, *http.Request)

	GetIngestionKeyLimits(http.ResponseWriter, *http.Request)

	UpdateIngestionKeyLimit(http.ResponseWriter, *http.Request)

	DeleteIngestionKeyLimit(http.ResponseWriter, *http.Request)

	DeprecatedCreateIngestionKeyLimit(http.ResponseWriter, *http.Request)
}
