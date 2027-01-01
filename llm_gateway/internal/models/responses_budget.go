package models

import (
	"math"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// ResponsesBudget is an opt-in lifetime budget for exact native model routes.
type ResponsesBudget struct {
	SchemaVersion   string                  `json:"schema_version"`
	ProviderID      uuid.UUID               `json:"provider_id"`
	ModelID         uuid.UUID               `json:"model_id"`
	ProviderModel   string                  `json:"provider_model"`
	LimitNanoUSD    NanoUSD                 `json:"limit_nano_usd"`
	DisableTools    bool                    `json:"disable_tools,omitempty"`
	MaxOutputTokens int                     `json:"max_output_tokens"`
	ToolNamespace   string                  `json:"tool_namespace,omitempty"`
	ToolName        string                  `json:"tool_name,omitempty"`
	Fallback        *ResponsesFallbackRoute `json:"fallback,omitempty"`
}

type ResponsesFallbackRoute struct {
	ProviderID    uuid.UUID `json:"provider_id"`
	ModelID       uuid.UUID `json:"model_id"`
	ProviderModel string    `json:"provider_model"`
}

const (
	ResponsesBudgetVersion         = "1.0.0"
	ResponsesToolBudgetVersion     = "1.1.0"
	ResponsesFallbackBudgetVersion = "1.2.0"
	ResponsesBudgetKeyPrefix       = "sk-budget-"
)

// BoundedKeyHash keeps these credentials unavailable to gateways that do not
// implement budgeted keys. The R marker cannot be produced by hex SHA-256.
func BoundedKeyHash(digest string) string { return "R" + digest[:63] }

var budgetToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var fallbackModelName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (b ResponsesBudget) Valid() bool {
	if b.ProviderID == uuid.Nil || b.ModelID == uuid.Nil || b.ProviderModel == "" ||
		strings.TrimSpace(b.ProviderModel) != b.ProviderModel || len(b.ProviderModel) > 128 ||
		b.LimitNanoUSD < 0 || b.LimitNanoUSD > 9_007_199_254_740_991 || b.MaxOutputTokens <= 0 ||
		b.MaxOutputTokens > math.MaxInt32 {
		return false
	}
	switch b.SchemaVersion {
	case ResponsesBudgetVersion:
		return b.Fallback == nil && b.ToolName == "" && b.ToolNamespace == ""
	case ResponsesToolBudgetVersion:
		return b.Fallback == nil && !b.DisableTools && budgetToolName.MatchString(b.ToolName) &&
			(b.ToolNamespace == "" || budgetToolName.MatchString(b.ToolNamespace))
	case ResponsesFallbackBudgetVersion:
		f := b.Fallback
		return b.DisableTools && b.ToolName == "" && b.ToolNamespace == "" && f != nil &&
			f.ProviderID != uuid.Nil && f.ProviderID != b.ProviderID && f.ModelID != uuid.Nil && f.ModelID != b.ModelID &&
			fallbackModelName.MatchString(b.ProviderModel) && fallbackModelName.MatchString(f.ProviderModel) && f.ProviderModel != b.ProviderModel
	default:
		return false
	}
}

// ReserveResponsesCost uses the qualified provider context ceiling for input
// (including history), the enforced output bound, and the highest relevant
// default token rates. Integer rounding is conservative.
func (m *Model) ReserveResponsesCost(outputTokens int) (NanoUSD, bool) {
	if m.Currency != "USD" || !m.SupportsTextInput || !m.SupportsTextOutput ||
		m.Metadata["responses_budget_profile"] != "native-openai-text/v1" || m.Version == "" ||
		m.MaxContextWindowTokens <= 0 || m.MaxContextWindowTokens > math.MaxInt32 || outputTokens <= 0 {
		return 0, false
	}
	var inputRate, outputRate NanoUSD
	var hasInput, hasOutput bool
	for _, component := range m.PricingComponents {
		if component.Modality != PricingModalityText ||
			component.Tier != nil && *component.Tier != string(PricingTierDefault) ||
			component.PriceNanoUSD < 0 ||
			component.PriceNanoUSD > NanoUSD((math.MaxInt64-500)/int64(max(m.MaxContextWindowTokens, outputTokens))) ||
			component.Price != 0 && component.PriceNanoUSD == 0 {
			return 0, false
		}
		rate := component.PriceNanoUSD
		switch component.Unit {
		case PricingUnitToken:
		case PricingUnit1KTokens:
			rate = rate/1000 + (rate%1000+999)/1000
		default:
			return 0, false
		}
		switch component.Direction {
		case PricingDirectionInput:
			hasInput = true
			inputRate = max(inputRate, rate)
		case PricingDirectionCache:
			inputRate = max(inputRate, rate)
		case PricingDirectionOutput:
			hasOutput = true
			outputRate = max(outputRate, rate)
		default:
			return 0, false
		}
	}
	in, out := NanoUSD(m.MaxContextWindowTokens), NanoUSD(outputTokens)
	if !hasInput || !hasOutput || inputRate > math.MaxInt64/in || outputRate > math.MaxInt64/out {
		return 0, false
	}
	inputCost, outputCost := inputRate*in, outputRate*out
	if inputCost > math.MaxInt64-outputCost {
		return 0, false
	}
	return inputCost + outputCost, true
}
