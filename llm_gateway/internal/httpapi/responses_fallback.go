package httpapi

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/storage"
)

var errPinnedRoute = errors.New("pinned Responses route unavailable")

// resolveBudgetFallback uses exact catalog IDs. A disabled primary can be
// bypassed before any inference. A lookup or provider transport error cannot
// establish that a previous billable effect did not happen.
func (d *Dependencies) resolveBudgetFallback(ctx context.Context, budget *models.ResponsesBudget) (providers.Provider, string, *storage.ModelWithDetails, bool, error) {
	if d.DB == nil || budget.Fallback == nil {
		return nil, "", nil, false, errPinnedRoute
	}
	primary, err := d.pinnedResponsesModel(ctx, budget.ProviderID, budget.ModelID, budget.ProviderModel)
	if err != nil {
		return nil, "", nil, false, err
	}
	if _, ok := primary.ReserveResponsesCost(budget.MaxOutputTokens); !ok {
		return nil, "", nil, false, errPinnedRoute
	}
	repo := storage.NewProviderRepository(d.DB)
	record, err := repo.GetByID(ctx, budget.ProviderID)
	if err != nil || record.ProviderType != "openai" {
		return nil, "", nil, false, errPinnedRoute
	}
	model := primary
	providerID := budget.ProviderID
	fallback := !record.Enabled
	if fallback {
		backup := budget.Fallback
		model, err = d.pinnedResponsesModel(ctx, backup.ProviderID, backup.ModelID, backup.ProviderModel)
		if err != nil {
			return nil, "", nil, false, err
		}
		providerID = backup.ProviderID
		record, err = repo.GetByID(ctx, providerID)
		if err != nil || !record.Enabled || record.ProviderType != "openai" {
			return nil, "", nil, false, errPinnedRoute
		}
	}
	provider, err := d.Providers.GetProvider(ctx, providerID.String())
	if err != nil || provider.Type() != "openai" || provider.ID() != providerID.String() {
		return nil, "", nil, false, errPinnedRoute
	}
	return provider, model.ModelName, &storage.ModelWithDetails{Model: model, PricingComponents: model.PricingComponents}, fallback, nil
}

func (d *Dependencies) pinnedResponsesModel(ctx context.Context, providerID, modelID uuid.UUID, name string) (*models.Model, error) {
	model, err := storage.NewModelRepository(d.DB).GetByID(ctx, modelID)
	if err != nil || model.ProviderID != providerID.String() || model.ModelName != name || model.IsDeprecated {
		return nil, errPinnedRoute
	}
	return model, nil
}
