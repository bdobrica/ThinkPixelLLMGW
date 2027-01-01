package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/billing"
	"llm_gateway/internal/logging"
	"llm_gateway/internal/middleware"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/responses"
	"llm_gateway/internal/storage"
	"llm_gateway/internal/utils"
)

var responsesLogger = utils.NewLogger("responses-handler", utils.Info)

type nativeResponsesTransport struct {
	provider     providers.ResponsesProvider
	noRedirects  bool
	reserveRetry func(context.Context) error
}

func (t nativeResponsesTransport) CreateResponse(ctx context.Context, payload []byte, stream bool) (*responses.TransportResponse, error) {
	request := providers.ResponsesRequest{Payload: payload, Stream: stream, NoRedirects: t.noRedirects}
	result, err := t.provider.CreateResponse(ctx, request)
	if err == nil && result.StatusCode == http.StatusServiceUnavailable && t.reserveRetry != nil {
		if result.Stream != nil {
			_ = result.Stream.Close()
		}
		if err := t.reserveRetry(ctx); err != nil {
			return nil, err
		}
		result, err = t.provider.CreateResponse(ctx, request)
	}
	if err != nil {
		return nil, err
	}
	return &responses.TransportResponse{StatusCode: result.StatusCode, Body: result.Body, Stream: result.Stream}, nil
}

type translatedResponsesTransport struct {
	provider providers.Provider
	model    string
}

func (t translatedResponsesTransport) CreateChatCompletion(ctx context.Context, payload map[string]any, stream bool) (*responses.TransportResponse, error) {
	result, err := t.provider.Chat(ctx, providers.ChatRequest{Model: t.model, Payload: payload, Stream: stream})
	if err != nil {
		return nil, err
	}
	return &responses.TransportResponse{StatusCode: result.StatusCode, Body: result.Body, Stream: result.Stream}, nil
}

func resolveMaxContextTokens(details *storage.ModelWithDetails) int {
	if details == nil || details.Model == nil {
		return 0
	}
	if details.MaxContextWindowTokens > 0 {
		return details.MaxContextWindowTokens
	}
	if details.MaxInputTokens > 0 {
		return details.MaxInputTokens
	}
	return details.MaxTokens
}

func (d *Dependencies) handleResponseResource(w http.ResponseWriter, r *http.Request) {
	apiKey, ok := middleware.GetAPIKeyRecord(r.Context())
	if !ok {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "missing API key context")
		return
	}
	owner, err := uuid.Parse(apiKey.ID)
	if err != nil {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "invalid API key identity")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
	if id == "" || strings.Contains(id, "/") || !strings.HasPrefix(id, "resp_") {
		writeResponsesError(w, http.StatusNotFound, nil, "not_found", "response not found")
		return
	}
	if d.Responses == nil {
		writeResponsesError(w, http.StatusServiceUnavailable, nil, "server_error", "Responses service unavailable")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if len(r.URL.Query()) != 0 {
			param := "include"
			writeResponsesError(w, http.StatusBadRequest, &param, "unsupported_parameter", "response retrieval options are not enabled")
			return
		}
		result, err := d.Responses.Retrieve(r.Context(), owner, id)
		if err != nil {
			writeResponseResourceError(w, err)
			return
		}
		writeResponsesJSON(w, http.StatusOK, result)
	case http.MethodDelete:
		result, err := d.Responses.Delete(r.Context(), owner, id)
		if err != nil {
			writeResponseResourceError(w, err)
			return
		}
		writeResponsesJSON(w, http.StatusOK, result)
	default:
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodDelete)
		writeResponsesError(w, http.StatusMethodNotAllowed, nil, "method_not_allowed", "method not allowed")
	}
}

func writeResponseResourceError(w http.ResponseWriter, err error) {
	if errors.Is(err, responses.ErrNotFound) {
		writeResponsesError(w, http.StatusNotFound, nil, "not_found", "response not found")
		return
	}
	responsesLogger.Error("responses state operation failed", "error", err)
	writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "response state unavailable")
}

func writeResponsesJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (d *Dependencies) handleResponses(w http.ResponseWriter, r *http.Request) {
	start, requestID := time.Now(), newRequestID()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeResponsesError(w, http.StatusMethodNotAllowed, nil, "method_not_allowed", "method not allowed")
		return
	}
	apiKey, ok := middleware.GetAPIKeyRecord(r.Context())
	if !ok {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "missing API key context")
		return
	}
	var raw json.RawMessage
	if d.modelGate != nil && !governedModelKey(apiKey) {
		writeResponsesError(w, http.StatusForbidden, nil, "permission_denied", "governed model key required")
		return
	}
	if err := decodeJSONBodyLimited(w, r, &raw); err != nil {
		status := http.StatusBadRequest
		if isRequestBodyTooLarge(err) {
			status = http.StatusRequestEntityTooLarge
		}
		writeResponsesError(w, status, nil, "invalid_json", "invalid Responses request")
		return
	}
	request, err := responses.DecodeCreateRequest(raw)
	if err != nil {
		writeResponsesValidationError(w, err)
		return
	}
	var (
		provider      providers.Provider
		providerModel string
		details       *storage.ModelWithDetails
		fallback      bool
	)
	if budget := apiKey.ResponsesBudget; budget != nil && budget.Fallback != nil {
		if request.Model != budget.ProviderModel || !apiKey.AllowsModel(request.Model) ||
			request.PreviousResponseID != "" || d.modelGate != nil {
			writeResponsesError(w, http.StatusForbidden, nil, "permission_denied", "pinned fallback requires an initial request on the approved model")
			return
		}
		provider, providerModel, details, fallback, err = d.resolveBudgetFallback(r.Context(), budget)
		if err != nil {
			writeResponsesError(w, http.StatusServiceUnavailable, nil, "pinned_route_unavailable", errPinnedRoute.Error())
			return
		}
	} else {
		var detailsValue any
		provider, providerModel, detailsValue, err = d.Providers.ResolveModelWithDetails(r.Context(), request.Model)
		if err != nil {
			param := "model"
			writeResponsesError(w, http.StatusBadRequest, &param, "model_not_found", "unknown model: "+request.Model)
			return
		}
		if !apiKey.AllowsModel(providerModel) {
			writeResponsesError(w, http.StatusForbidden, nil, "permission_denied", "API key not allowed to use this model")
			return
		}
		details, _ = detailsValue.(*storage.ModelWithDetails)
	}
	providerCaps, ok := responses.ProviderCapabilities(provider.Type())
	if !ok {
		writeResponsesUnsupported(w, "model", "selected provider does not support Responses")
		return
	}
	if details == nil || details.Model == nil {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "model details unavailable")
		return
	}
	modelCaps := responses.ResolveModelCapabilities(providerCaps, details.SupportsReasoning, details.SupportsFunctionCalling,
		details.SupportsParallelFunctionCalling, details.SupportsNativeStreaming || details.SupportsStreamingOutput, details.SupportsWebSearch)
	if err := responses.ValidateCapabilities(*request, modelCaps); err != nil {
		writeResponsesValidationError(w, err)
		return
	}
	var (
		nativeProvider providers.ResponsesProvider
		isTranslated   bool
	)
	switch providerCaps.ResponsesTransport {
	case responses.SupportNative:
		var nativeOK bool
		nativeProvider, nativeOK = providers.AsResponsesProvider(provider)
		if !nativeOK {
			writeResponsesUnsupported(w, "model", "selected provider does not implement native Responses transport")
			return
		}
	case responses.SupportTranslated:
		isTranslated = true
	default:
		writeResponsesUnsupported(w, "model", "item-aware translation is not enabled for the selected provider")
		return
	}
	if d.Responses == nil {
		writeResponsesError(w, http.StatusServiceUnavailable, nil, "server_error", "Responses service unavailable")
		return
	}
	allowed, remaining, resetAt, err := d.RateLimit.AllowWithDetails(r.Context(), apiKey.ID, apiKey.RateLimitPerMinute)
	if err != nil {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "rate limit check error")
		return
	}
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", apiKey.RateLimitPerMinute))
	if apiKey.RateLimitPerMinute > 0 {
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", resetAt.Unix()))
	}
	if !allowed {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", max(0, int(time.Until(resetAt).Seconds()))))
		writeResponsesError(w, http.StatusTooManyRequests, nil, "rate_limit_exceeded", "rate limit exceeded")
		return
	}
	if !d.Billing.WithinBudget(r.Context(), apiKey.ID) {
		writeResponsesError(w, http.StatusPaymentRequired, nil, "budget_exceeded", "monthly budget exceeded")
		return
	}
	owner, err := uuid.Parse(apiKey.ID)
	if err != nil {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "invalid API key identity")
		return
	}
	var measureCost func(*responses.Usage)
	var reserveRetry func(context.Context) error
	if apiKey.ResponsesBudget != nil {
		dispatchID, err := uuid.Parse(requestID)
		if err != nil {
			writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "invalid gateway request identity")
			return
		}
		if !d.reserveResponsesBudget(w, r, owner, dispatchID, apiKey, request, provider, providerModel, details, isTranslated, fallback) {
			return
		}
		measureCost = func(usage *responses.Usage) {
			d.measureResponsesCost(r.Context(), owner, dispatchID, *request, details.Model, usage)
		}
		if d.modelGate != nil && d.modelGate.retryUnavailable {
			reserveRetry = func(ctx context.Context) error {
				if !d.Billing.WithinBudget(ctx, apiKey.ID) {
					return &modelDispatchFailure{http.StatusPaymentRequired, "budget_exceeded", "monthly budget exceeded"}
				}
				retryID := uuid.New()
				if err := d.reserveModelDispatch(ctx, owner, retryID, apiKey, details, *request.MaxOutputTokens, false); err != nil {
					return err
				}
				dispatchID = retryID
				return nil
			}
		}
	}
	options := responses.CreateOptions{
		Owner:            owner,
		ProviderModel:    providerModel,
		ProviderType:     provider.Type(),
		Capabilities:     providerCaps,
		MaxContextTokens: resolveMaxContextTokens(details),
	}
	if isTranslated {
		options.TranslatedTransport = translatedResponsesTransport{provider: provider, model: providerModel}
	} else {
		options.Transport = nativeResponsesTransport{provider: nativeProvider, noRedirects: d.modelGate != nil ||
			apiKey.ResponsesBudget != nil && apiKey.ResponsesBudget.Fallback != nil, reserveRetry: reserveRetry}
	}
	if request.Stream {
		d.handleResponsesStream(w, r, start, requestID, apiKey.ID, apiKey.Name, apiKey.Tags, provider, providerModel, *request, details, options, isTranslated, measureCost)
		return
	}
	var (
		result *responses.Response
		status int
	)
	if isTranslated {
		result, status, err = d.Responses.CreateTranslated(r.Context(), *request, options)
	} else {
		result, status, err = d.Responses.CreateNative(r.Context(), *request, options)
	}
	if err != nil {
		d.enqueueLogRecord(&logging.LogRecord{Timestamp: time.Now(), RequestID: requestID, APIKeyID: apiKey.ID, APIKeyName: apiKey.Name,
			Provider: provider.Type(), Model: providerModel, Alias: request.Model, ProviderMs: time.Since(start).Milliseconds(),
			GatewayMs: time.Since(start).Milliseconds(), Error: err.Error(), RequestPayload: map[string]any{"model": request.Model}})
		writeResponsesCreateError(w, err)
		return
	}
	usage := result.Usage
	if measureCost != nil {
		measureCost(usage)
	}
	actualCost := 0.0
	if usage != nil {
		actualCost = details.CalculateCost(billableUsageRecord(provider.Type(), usage.InputTokens, usage.OutputTokens,
			usage.InputTokensDetails.CachedTokens, usage.OutputTokensDetails.ReasoningTokens))
	}
	d.enqueueLogRecord(&logging.LogRecord{Timestamp: time.Now(), RequestID: requestID, APIKeyID: apiKey.ID, APIKeyName: apiKey.Name,
		Provider: provider.Type(), Model: providerModel, Alias: request.Model, ProviderMs: time.Since(start).Milliseconds(),
		GatewayMs: time.Since(start).Milliseconds(), CostUSD: actualCost, RequestPayload: map[string]any{"model": request.Model, "response_id": result.ID}})
	if actualCost > 0 && d.BillingWorker != nil {
		d.enqueueBillingUpdate(requestID, &billing.BillingUpdate{APIKeyID: apiKey.ID, CostUSD: actualCost, Timestamp: time.Now()})
	}
	if usage != nil {
		if d.UsageWorker != nil {
			apiKeyID, requestUUID, parseErr := parseUsageRecordIDs(apiKey.ID, requestID)
			if parseErr == nil {
				modelID, providerID := usageRecordEntityIDs(provider, details)
				d.enqueueUsageRecord(requestID, &models.UsageRecord{ID: uuid.New(), APIKeyID: apiKeyID, ModelID: modelID, ProviderID: providerID, RequestID: requestUUID,
					ModelName: request.Model, Endpoint: "/v1/responses", InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
					CachedTokens: usage.InputTokensDetails.CachedTokens, ReasoningTokens: usage.OutputTokensDetails.ReasoningTokens,
					ResponseTimeMS: int(time.Since(start).Milliseconds()), StatusCode: status})
			}
		}
		if d.Metrics != nil {
			d.Metrics.RecordRequest(apiKey.ID, apiKey.Name, apiKey.Tags, usage.InputTokens, usage.InputTokensDetails.CachedTokens,
				usage.OutputTokens, actualCost, time.Since(start))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(result)
}

func (d *Dependencies) handleResponsesStream(
	w http.ResponseWriter,
	r *http.Request,
	start time.Time,
	requestID string,
	apiKeyID string,
	apiKeyName string,
	apiKeyTags map[string]string,
	provider providers.Provider,
	providerModel string,
	request responses.CreateRequest,
	details *storage.ModelWithDetails,
	options responses.CreateOptions,
	translated bool,
	measureCost func(*responses.Usage),
) {
	providerType := provider.Type()
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeResponsesError(w, http.StatusInternalServerError, nil, "server_error", "streaming not supported")
		return
	}

	openWriter := func(statusCode int) (*responses.SSEWriter, error) {
		responseController := http.NewResponseController(w)
		if err := responseController.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil, fmt.Errorf("failed to initialize streaming response: %w", err)
		}
		responses.SetSSEHeaders(w.Header())
		w.WriteHeader(statusCode)
		flusher.Flush()
		return responses.NewSSEWriter(w), nil
	}

	var (
		summary *responses.StreamSummary
		status  int
		err     error
	)
	if translated {
		summary, status, err = d.Responses.CreateTranslatedStream(r.Context(), request, options, openWriter)
	} else {
		summary, status, err = d.Responses.CreateNativeStream(r.Context(), request, options, openWriter)
	}
	if err != nil {
		d.enqueueLogRecord(&logging.LogRecord{Timestamp: time.Now(), RequestID: requestID, APIKeyID: apiKeyID, APIKeyName: apiKeyName,
			Provider: providerType, Model: providerModel, Alias: request.Model, ProviderMs: time.Since(start).Milliseconds(),
			GatewayMs: time.Since(start).Milliseconds(), Error: err.Error(), RequestPayload: map[string]any{"model": request.Model, "stream": true}})
		writeResponsesCreateError(w, err)
		return
	}

	inputTokens, outputTokens, cachedTokens, reasoningTokens := 0, 0, 0, 0
	actualCost := 0.0
	if summary.UsageReported && summary.Usage != nil {
		if measureCost != nil && summary.Completed {
			measureCost(summary.Usage)
		}
		inputTokens = summary.Usage.InputTokens
		outputTokens = summary.Usage.OutputTokens
		cachedTokens = summary.Usage.InputTokensDetails.CachedTokens
		reasoningTokens = summary.Usage.OutputTokensDetails.ReasoningTokens
		actualCost = details.CalculateCost(billableUsageRecord(providerType, inputTokens, outputTokens, cachedTokens, reasoningTokens))
	}

	accountingStatus := "reported"
	if !summary.UsageReported {
		accountingStatus = "unknown"
		reason := summary.MissingReason
		if reason == "" {
			reason = "provider_missing"
		}
		if d.Metrics != nil {
			d.Metrics.RecordStreamUsageMissing(providerType, providerModel, reason)
		}
		proxyLogger.Warn("responses stream usage unavailable", "request_id", requestID, "api_key_id", apiKeyID,
			"provider", providerType, "model", providerModel, "response_id", summary.ResponseID, "reason", reason)
	}

	elapsed := time.Since(start)
	d.enqueueLogRecord(&logging.LogRecord{
		Timestamp:      time.Now(),
		RequestID:      requestID,
		APIKeyID:       apiKeyID,
		APIKeyName:     apiKeyName,
		Provider:       providerType,
		Model:          providerModel,
		Alias:          request.Model,
		ProviderMs:     elapsed.Milliseconds(),
		GatewayMs:      elapsed.Milliseconds(),
		CostUSD:        actualCost,
		Error:          summary.ErrorText,
		RequestPayload: map[string]any{"model": request.Model, "response_id": summary.ResponseID, "stream": true},
		ResponsePayload: map[string]any{
			"stream":            true,
			"response_id":       summary.ResponseID,
			"status":            summary.Status,
			"completed":         summary.Completed,
			"events":            summary.EventCount,
			"input_tokens":      inputTokens,
			"output_tokens":     outputTokens,
			"cached_tokens":     cachedTokens,
			"reasoning_tokens":  reasoningTokens,
			"usage_reported":    summary.UsageReported,
			"accounting_status": accountingStatus,
		},
	})
	if actualCost > 0 && d.BillingWorker != nil {
		d.enqueueBillingUpdate(requestID, &billing.BillingUpdate{APIKeyID: apiKeyID, CostUSD: actualCost, Timestamp: time.Now()})
	}
	if d.UsageWorker != nil {
		apiKeyUUID, requestUUID, parseErr := parseUsageRecordIDs(apiKeyID, requestID)
		if parseErr == nil {
			modelID, providerID := usageRecordEntityIDs(provider, details)
			d.enqueueUsageRecord(requestID, &models.UsageRecord{
				ID:              uuid.New(),
				APIKeyID:        apiKeyUUID,
				ModelID:         modelID,
				ProviderID:      providerID,
				RequestID:       requestUUID,
				ModelName:       request.Model,
				Endpoint:        "/v1/responses",
				InputTokens:     inputTokens,
				OutputTokens:    outputTokens,
				CachedTokens:    cachedTokens,
				ReasoningTokens: reasoningTokens,
				ResponseTimeMS:  int(elapsed.Milliseconds()),
				StatusCode:      status,
				ErrorMessage:    summary.ErrorText,
			})
		}
	}
	if d.Metrics != nil {
		d.Metrics.RecordRequest(apiKeyID, apiKeyName, apiKeyTags, inputTokens, cachedTokens, outputTokens, actualCost, elapsed)
	}
}

func writeResponsesCreateError(w http.ResponseWriter, err error) {
	var admission *modelDispatchFailure
	if errors.As(err, &admission) {
		writeResponsesError(w, admission.status, nil, admission.code, admission.message)
		return
	}
	var upstream *responses.UpstreamError
	if errors.As(err, &upstream) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(upstream.StatusCode)
		_, _ = w.Write(upstream.Body)
		return
	}
	if errors.Is(err, responses.ErrNotFound) {
		writeResponsesError(w, http.StatusNotFound, nil, "not_found", "response not found")
		return
	}
	if errors.Is(err, responses.ErrContextLengthExceeded) {
		param := "input"
		writeResponsesError(w, http.StatusBadRequest, &param, "context_length_exceeded", err.Error())
		return
	}
	if errors.Is(err, responses.ErrTraversalLimit) {
		param := "previous_response_id"
		writeResponsesError(w, http.StatusBadRequest, &param, "invalid_value", err.Error())
		return
	}
	var validation *responses.ValidationError
	if errors.As(err, &validation) {
		writeResponsesValidationError(w, err)
		return
	}
	writeResponsesError(w, http.StatusBadGateway, nil, "provider_error", "provider error")
}

func writeResponsesValidationError(w http.ResponseWriter, err error) {
	var validation *responses.ValidationError
	if errors.As(err, &validation) {
		param := validation.Param
		writeResponsesError(w, http.StatusBadRequest, &param, validation.Code, validation.Message)
		return
	}
	writeResponsesError(w, http.StatusBadRequest, nil, "invalid_request", err.Error())
}
func writeResponsesUnsupported(w http.ResponseWriter, param, message string) {
	writeResponsesError(w, http.StatusBadRequest, &param, "unsupported_endpoint", message)
}
func writeResponsesError(w http.ResponseWriter, status int, param *string, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(responses.ErrorEnvelope{Error: responses.APIError{Message: message, Type: "invalid_request_error", Param: param, Code: code}})
}
