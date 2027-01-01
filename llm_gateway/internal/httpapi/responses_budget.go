package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/responses"
	"llm_gateway/internal/storage"
)

// reserveResponsesBudget runs after route resolution and before any provider
// call. The saved debit is conservative even when delivery or usage is unknown.
func (d *Dependencies) reserveResponsesBudget(w http.ResponseWriter, r *http.Request, owner, requestID uuid.UUID,
	key *auth.APIKeyRecord, request *responses.CreateRequest, provider providers.Provider,
	providerModel string, details *storage.ModelWithDetails, translated, fallback bool) bool {
	budget := key.ResponsesBudget
	pinned := models.ResponsesFallbackRoute{ProviderID: budget.ProviderID, ModelID: budget.ModelID, ProviderModel: budget.ProviderModel}
	if fallback {
		if budget.Fallback == nil {
			writeResponsesError(w, http.StatusUnprocessableEntity, nil, "unsupported_budgeted_route", "fallback route must be pinned")
			return false
		}
		pinned = *budget.Fallback
	}
	if translated || provider.Type() != "openai" || provider.ID() != pinned.ProviderID.String() ||
		details.ID != pinned.ModelID || providerModel != pinned.ProviderModel ||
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
	if budget.DisableTools || budget.ToolName != "" {
		for _, item := range request.Input.Items {
			if item.Type == "additional_tools" {
				writeResponsesError(w, http.StatusUnprocessableEntity, nil, "unsupported_budgeted_request", "tool additions are outside the execution grant")
				return false
			}
		}
		request.Tools = filterBudgetedTools(request.Tools, budget.ToolNamespace, budget.ToolName)
		request.ToolChoice = json.RawMessage(`"none"`)
		if len(request.Tools) != 0 {
			request.ToolChoice = json.RawMessage(`"auto"`)
		}
		if budget.ToolName != "" {
			parallel := false
			request.ParallelToolCalls = &parallel
		}
	}
	if failure := d.reserveModelDispatch(r.Context(), owner, requestID, key, details, output, fallback); failure != nil {
		writeResponsesError(w, failure.status, nil, failure.code, failure.message)
		return false
	}
	return true
}

type modelDispatchFailure struct {
	status        int
	code, message string
}

func (e *modelDispatchFailure) Error() string { return e.message }

func (d *Dependencies) reserveModelDispatch(ctx context.Context, owner, requestID uuid.UUID,
	key *auth.APIKeyRecord, details *storage.ModelWithDetails, output int, fallback bool) *modelDispatchFailure {
	cost, ok := details.ReserveResponsesCost(output)
	if !ok {
		return &modelDispatchFailure{http.StatusUnprocessableEntity, "unsupported_budgeted_route", "route lacks qualified token pricing and limits"}
	}
	unavailable := &modelDispatchFailure{http.StatusServiceUnavailable, "budget_unavailable", "Responses budget unavailable"}
	if d.DB == nil {
		return unavailable
	}
	keys := storage.NewAPIKeyRepository(d.DB)
	reserve := keys.ReserveResponsesCost
	if fallback {
		reserve = keys.ReserveResponsesFallbackCost
	}
	reserved, err := reserve(ctx, owner, requestID, cost)
	if err != nil {
		return unavailable
	}
	if !reserved {
		return &modelDispatchFailure{http.StatusPaymentRequired, "execution_budget_exceeded", "Responses budget or key authority exhausted"}
	}
	if d.modelGate != nil && !d.modelGate.admit(ctx, key, requestID, cost, int64(details.MaxContextWindowTokens)+int64(output)) {
		// The lifetime debit stays conservative. This reservation has a known
		// zero measured cost because no provider transport was invoked.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.modelGate.client.Timeout)
		defer cancel()
		if err := keys.MeasureResponsesCost(ctx, owner, requestID, 0); err != nil {
			responsesLogger.Warn("denied model reservation measurement unavailable", "request_id", requestID.String())
		}
		if stored, err := keys.GetByID(ctx, owner); err != nil || keys.DisableResponsesBudget(ctx, stored) != nil {
			responsesLogger.Warn("denied model key retirement unavailable", "request_id", requestID.String())
		}
		responsesLogger.Info("model reservation denied", "request_id", requestID.String(), "execution_id", key.Tags["execution_id"])
		return &modelDispatchFailure{http.StatusPaymentRequired, "model_reservation_denied", "model dispatch withheld by execution gate"}
	}
	return nil
}

// Keep exactly the qualified client function. The caller still executes
// the tool and must independently enforce its Run's invocation budget.
func filterBudgetedTools(tools []responses.Tool, namespace, name string) []responses.Tool {
	if name == "" {
		return nil
	}
	for _, tool := range tools {
		if namespace == "" && tool.Type == "function" && tool.Name == name {
			return []responses.Tool{tool}
		}
		if namespace != "" && tool.Type == "namespace" && tool.Name == namespace {
			for _, child := range tool.Tools {
				if child.Type == "function" && child.Name == name {
					tool.Tools = []responses.Tool{child}
					return []responses.Tool{tool}
				}
			}
		}
	}
	return nil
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
