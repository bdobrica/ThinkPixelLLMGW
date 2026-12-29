package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/responses"
	"llm_gateway/internal/storage"
)

// reserveResponsesBudget runs after route resolution and before any provider
// call. The saved debit is conservative even when delivery or usage is unknown.
func (d *Dependencies) reserveResponsesBudget(w http.ResponseWriter, r *http.Request, owner, requestID uuid.UUID,
	budget *models.ResponsesBudget, request *responses.CreateRequest, provider providers.Provider,
	providerModel string, details *storage.ModelWithDetails, translated bool) bool {
	if translated || provider.Type() != "openai" || provider.ID() != budget.ProviderID.String() ||
		details.ID != budget.ModelID || providerModel != budget.ProviderModel ||
		!budgetedTextRequest(request) {
		writeResponsesError(w, http.StatusUnprocessableEntity, nil, "unsupported_budgeted_request", "request lacks a supported Responses cost bound")
		return false
	}
	output := budget.MaxOutputTokens
	if request.MaxOutputTokens != nil {
		output = min(output, *request.MaxOutputTokens)
	}
	request.MaxOutputTokens = &output
	request.ServiceTier = "default"
	if budget.DisableTools {
		request.Tools = nil
		request.ToolChoice = json.RawMessage(`"none"`)
		for _, item := range request.Input.Items {
			if item.Type == "additional_tools" {
				writeResponsesError(w, http.StatusUnprocessableEntity, nil, "unsupported_budgeted_request", "tool additions are outside the execution grant")
				return false
			}
		}
	}
	cost, ok := details.ReserveResponsesCost(output)
	if !ok {
		writeResponsesError(w, http.StatusUnprocessableEntity, nil, "unsupported_budgeted_route", "route lacks qualified token pricing and limits")
		return false
	}
	if d.DB == nil {
		writeResponsesError(w, http.StatusServiceUnavailable, nil, "budget_unavailable", "Responses budget unavailable")
		return false
	}
	reserved, err := storage.NewAPIKeyRepository(d.DB).ReserveResponsesCost(r.Context(), owner, requestID, cost)
	if err != nil {
		writeResponsesError(w, http.StatusServiceUnavailable, nil, "budget_unavailable", "Responses budget unavailable")
		return false
	}
	if !reserved {
		writeResponsesError(w, http.StatusPaymentRequired, nil, "execution_budget_exceeded", "Responses budget or key authority exhausted")
	}
	return reserved
}

func budgetedTextRequest(request *responses.CreateRequest) bool {
	if request.Background || request.Conversation != nil ||
		(request.PromptCacheRetention != "" && request.PromptCacheRetention != "in-memory") ||
		(request.ServiceTier != "" && request.ServiceTier != "default") ||
		!clientToolsOnly(request.Tools) {
		return false
	}
	for _, item := range request.Input.Items {
		switch item.Type {
		case "", "message":
			var text string
			if json.Unmarshal(item.Content, &text) == nil {
				continue
			}
			var parts []responses.InputContentPart
			if json.Unmarshal(item.Content, &parts) != nil {
				return false
			}
			for _, part := range parts {
				if part.Type != "input_text" && part.Type != "output_text" {
					return false
				}
			}
		case "function_call", "custom_tool_call", "reasoning":
			// Client-owned history and reasoning count toward the context bound.
		case "function_call_output", "custom_tool_call_output":
			var text string
			if json.Unmarshal(item.Output, &text) != nil {
				return false
			}
		case "additional_tools":
			if item.Tools == nil || !clientToolsOnly(*item.Tools) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func clientToolsOnly(tools []responses.Tool) bool {
	for _, tool := range tools {
		switch tool.Type {
		case "function", "custom":
		case "namespace":
			if !clientToolsOnly(tool.Tools) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (d *Dependencies) measureResponsesCost(ctx context.Context, owner, requestID uuid.UUID,
	request responses.CreateRequest, model *models.Model, usage *responses.Usage) {
	if usage == nil || usage.InputTokens < 0 || usage.InputTokens > model.MaxContextWindowTokens ||
		usage.OutputTokens < 0 || usage.OutputTokens > *request.MaxOutputTokens ||
		usage.InputTokensDetails.CachedTokens < 0 || usage.InputTokensDetails.CachedTokens > usage.InputTokens ||
		usage.OutputTokensDetails.ReasoningTokens < 0 || usage.OutputTokensDetails.ReasoningTokens > usage.OutputTokens ||
		usage.TotalTokens <= 0 || int64(usage.TotalTokens) != int64(usage.InputTokens)+int64(usage.OutputTokens) {
		return
	}
	cost := model.CalculateCostNanoUSD(billableUsageRecord("openai", usage.InputTokens, usage.OutputTokens,
		usage.InputTokensDetails.CachedTokens, usage.OutputTokensDetails.ReasoningTokens))
	if err := storage.NewAPIKeyRepository(d.DB).MeasureResponsesCost(ctx, owner, requestID, cost); err != nil {
		responsesLogger.Warn("Responses budget measurement unavailable", "request_id", requestID.String())
	}
}
