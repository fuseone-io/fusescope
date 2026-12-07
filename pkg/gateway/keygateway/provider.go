package keygateway

import (
	"context"

	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/gateway"
	"github.com/fuseone-io/fusescope/pkg/gateway/noopgateway"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/types/gatewaytypes"
	"github.com/fuseone-io/fusescope/pkg/types/rumtypes"
	"github.com/fuseone-io/fusescope/pkg/valuer"
)

type provider struct {
	gateway.Gateway
	keys *ingestionkeys.Store
}

func NewProviderFactory(keys *ingestionkeys.Store) factory.ProviderFactory[gateway.Gateway, gateway.Config] {
	return factory.NewProviderFactory(factory.MustNewName("ingestionkeys"), func(ctx context.Context, settings factory.ProviderSettings, config gateway.Config) (gateway.Gateway, error) {
		limits, err := noopgateway.New(ctx, settings, config)
		if err != nil {
			return nil, err
		}
		return &provider{Gateway: limits, keys: keys}, nil
	})
}

func (p *provider) GetIngestionKeys(ctx context.Context, orgID valuer.UUID, page, perPage int) (*gatewaytypes.GettableIngestionKeys, error) {
	return p.SearchIngestionKeysByName(ctx, orgID, "", page, perPage)
}

func (p *provider) SearchIngestionKeysByName(ctx context.Context, orgID valuer.UUID, name string, page, perPage int) (*gatewaytypes.GettableIngestionKeys, error) {
	keys, total, err := p.keys.List(ctx, orgID, name, page, perPage)
	if err != nil {
		return nil, err
	}
	items := make([]gatewaytypes.IngestionKey, 0, len(keys))
	for _, key := range keys {
		items = append(items, result(key))
	}
	pages := total / perPage
	if total%perPage != 0 {
		pages++
	}
	return &gatewaytypes.GettableIngestionKeys{
		Keys: items, Pagination: gatewaytypes.Pagination{Page: page, PerPage: perPage, Pages: pages, Total: total},
	}, nil
}

func (p *provider) GetIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string) (*gatewaytypes.IngestionKey, error) {
	id, err := valuer.NewUUID(keyID)
	if err != nil {
		return nil, err
	}
	key, err := p.keys.Get(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	view := result(*key)
	return &view, nil
}

func (p *provider) CreateIngestionKey(ctx context.Context, orgID valuer.UUID, params gatewaytypes.PostableIngestionKey) (*gatewaytypes.GettableCreatedIngestionKey, error) {
	if params.Signals == nil {
		params.Signals = []string{"traces", "metrics", "logs"}
	}
	key, err := p.keys.Create(ctx, orgID, keyParams(params))
	if err != nil {
		return nil, err
	}
	return &gatewaytypes.GettableCreatedIngestionKey{ID: key.ID.StringValue(), Value: key.Value}, nil
}

func (p *provider) UpdateIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string, params gatewaytypes.PostableIngestionKey) error {
	id, err := valuer.NewUUID(keyID)
	if err != nil {
		return err
	}
	return p.keys.Update(ctx, orgID, id, keyParams(params))
}

func (p *provider) RotateIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string, overlap rumtypes.KeyOverlap) (*gatewaytypes.GettableCreatedIngestionKey, error) {
	id, err := valuer.NewUUID(keyID)
	if err != nil {
		return nil, err
	}
	key, err := p.keys.Rotate(ctx, orgID, id, overlap.Duration())
	if err != nil {
		return nil, err
	}
	return &gatewaytypes.GettableCreatedIngestionKey{ID: key.ID.StringValue(), Value: key.Value}, nil
}

func (p *provider) DeleteIngestionKey(ctx context.Context, orgID valuer.UUID, keyID string) error {
	id, err := valuer.NewUUID(keyID)
	if err != nil {
		return err
	}
	return p.keys.Revoke(ctx, orgID, id)
}

func keyParams(input gatewaytypes.PostableIngestionKey) ingestionkeys.Params {
	params := ingestionkeys.Params{Name: input.Name, Signals: input.Signals, Tags: input.Tags}
	if !input.ExpiresAt.IsZero() {
		params.ExpiresAt = &input.ExpiresAt
	}
	return params
}

func result(key ingestionkeys.Key) gatewaytypes.IngestionKey {
	view := gatewaytypes.IngestionKey{
		ID: key.ID.StringValue(), WorkspaceID: key.OrgID.StringValue(), Name: key.Name,
		Tags: key.Tags, Signals: key.Signals, Limits: []gatewaytypes.Limit{}, CreatedAt: key.CreatedAt, UpdatedAt: key.UpdatedAt,
	}
	if key.ExpiresAt != nil {
		view.ExpiresAt = *key.ExpiresAt
	}
	return view
}
