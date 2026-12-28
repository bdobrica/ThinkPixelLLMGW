package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/billing"
	"llm_gateway/internal/logging"
	"llm_gateway/internal/middleware"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/storage"
	"llm_gateway/internal/utils"
)

var proxyLogger = utils.NewLogger("proxy-handler", utils.Info)

type billingUpdateEnqueuer interface {
	Enqueue(ctx context.Context, update *billing.BillingUpdate) error
}

type usageRecordEnqueuer interface {
	Enqueue(ctx context.Context, record *models.UsageRecord) error
}

var reportAsyncEnqueueFailure = func(target, requestID, apiKeyID string, err error, keyvals ...any) {
	args := []any{"error", err, "request_id", requestID, "api_key_id", apiKeyID}
	args = append(args, keyvals...)
	proxyLogger.Warn(fmt.Sprintf("failed to enqueue %s", target), args...)
}

// handleChat is the entry point for OpenAI-compatible chat completions.
// This handler is protected by APIKeyMiddleware, so the API key has already been validated.
//
// Flow:
//  1. Validate method
//  2. Get authenticated API key from context (set by middleware)
//  3. Decode JSON body
//  4. Resolve model/alias → provider + actual model name + model details
//  5. Check key permissions (against resolved model name)
//  6. Rate limit
//  7. Budget check
//  8. Call provider
//  9. Log + update billing
//
// 10. Return provider response
func (d *Dependencies) handleChat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := newRequestID()

	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	ctx := r.Context()

	// 1. Get API key record from context (set by APIKeyMiddleware)
	apiKeyRecord, ok := middleware.GetAPIKeyRecord(ctx)
	if !ok {
		// This should never happen if middleware is properly applied
		writeJSONError(w, http.StatusInternalServerError, "internal error: missing API key context")
		return
	}

	// 2. Decode request body as generic JSON (OpenAI-style payload).
	var payload map[string]any
	if err := decodeJSONBodyLimited(w, r, &payload); err != nil {
		if isRequestBodyTooLarge(err) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// 3. Extract model name.
	modelName, _ := payload["model"].(string)
	if modelName == "" {
		writeJSONError(w, http.StatusBadRequest, "missing 'model' field")
		return
	}

	// Check if streaming is requested
	isStreaming, _ := payload["stream"].(bool)

	// 4. Resolve model → provider + providerModel + model details (with pricing)
	// This also resolves aliases to actual model names
	provider, providerModel, modelDetails, err := d.Providers.ResolveModelWithDetails(ctx, modelName)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown model: %s", modelName))
		return
	}

	// 5. Check if key is allowed to call this model (use the resolved model name)
	if !apiKeyRecord.AllowsModel(providerModel) {
		writeJSONError(w, http.StatusForbidden, "API key not allowed to use this model")
		return
	}

	// 6. Rate limit check with detailed information
	allowed, remaining, resetAt, err := d.RateLimit.AllowWithDetails(ctx, apiKeyRecord.ID, apiKeyRecord.RateLimitPerMinute)
	if err != nil {
		// Log the error but don't fail the request - fallback to allowing
		// TODO: Add proper error logging
		writeJSONError(w, http.StatusInternalServerError, "rate limit check error")
		return
	}

	// Set rate limit headers
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", apiKeyRecord.RateLimitPerMinute))
	if apiKeyRecord.RateLimitPerMinute > 0 {
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", resetAt.Unix()))
	}

	if !allowed {
		// Add Retry-After header (seconds until reset)
		retryAfter := int(time.Until(resetAt).Seconds())
		if retryAfter < 0 {
			retryAfter = 60 // Default to 60 seconds
		}
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
		writeJSONError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	// 6. Budget check
	withinBudget := d.Billing.WithinBudget(ctx, apiKeyRecord.ID)
	if !withinBudget {
		writeJSONError(w, http.StatusPaymentRequired, "monthly budget exceeded")
		return
	}

	// 7. Call provider
	if isStreaming && (provider.Type() == "openai" || provider.Type() == "vertexai") {
		ensureStreamUsageInPayload(payload)
	}

	pReq := providers.ChatRequest{
		Model:   providerModel,
		Payload: payload,
		Stream:  isStreaming,
	}

	pStart := time.Now()
	pResp, err := provider.Chat(ctx, pReq)
	providerLatency := time.Since(pStart)

	if err != nil {
		// Log error
		logRec := &logging.LogRecord{
			Timestamp:      time.Now(),
			RequestID:      reqID,
			APIKeyID:       apiKeyRecord.ID,
			APIKeyName:     apiKeyRecord.Name,
			Provider:       provider.Type(),
			Model:          providerModel,
			Alias:          modelName,
			ProviderMs:     providerLatency.Milliseconds(),
			GatewayMs:      time.Since(start).Milliseconds(),
			Error:          err.Error(),
			RequestPayload: payload,
		}
		d.enqueueLogRecord(logRec)

		writeJSONError(w, http.StatusBadGateway, "provider error")
		return
	}

	// 10. Handle response based on streaming or non-streaming
	if isStreaming && pResp.Stream != nil {
		// Stream response to client
		d.handleStreamingResponse(w, r, pResp, apiKeyRecord, reqID, modelName, providerModel, provider, payload, start, providerLatency, modelDetails)
	} else {
		// Non-streaming response
		d.handleNonStreamingResponse(w, pResp, apiKeyRecord, reqID, modelName, providerModel, provider, payload, start, providerLatency, modelDetails)
	}
}

// handleNonStreamingResponse handles regular (non-streaming) provider responses
func (d *Dependencies) handleNonStreamingResponse(
	w http.ResponseWriter,
	pResp *providers.ChatResponse,
	apiKeyRecord *auth.APIKeyRecord,
	reqID string,
	modelName string,
	providerModel string,
	provider providers.Provider,
	payload map[string]any,
	start time.Time,
	providerLatency time.Duration,
	modelDetails interface{},
) {
	// Parse response to extract usage and cost
	var responseBody map[string]any
	if err := json.Unmarshal(pResp.Body, &responseBody); err == nil {
		// Successfully parsed response
	}

	// Calculate accurate cost using model pricing components
	actualCost := pResp.CostUSD // Use provider's fallback calculation
	if modelDetails != nil {
		// Type assert to get the actual model with pricing components
		if details, ok := modelDetails.(*storage.ModelWithDetails); ok && details.Model != nil {
			usageRecord := billableUsageRecord(provider.Type(), pResp.InputTokens, pResp.OutputTokens, pResp.CachedTokens, pResp.ReasoningTokens)
			actualCost = details.Model.CalculateCost(usageRecord)
		}
	}

	// Create log record
	logRec := &logging.LogRecord{
		Timestamp:       time.Now(),
		RequestID:       reqID,
		APIKeyID:        apiKeyRecord.ID,
		APIKeyName:      apiKeyRecord.Name,
		Provider:        provider.Type(),
		Model:           providerModel,
		Alias:           modelName,
		ProviderMs:      providerLatency.Milliseconds(),
		GatewayMs:       time.Since(start).Milliseconds(),
		CostUSD:         actualCost,
		RequestPayload:  payload,
		ResponsePayload: json.RawMessage(pResp.Body),
	}

	// Enqueue log (best-effort)
	d.enqueueLogRecord(logRec)

	// Queue billing update asynchronously
	if actualCost > 0 && d.BillingWorker != nil {
		billingUpdate := &billing.BillingUpdate{
			APIKeyID:  apiKeyRecord.ID,
			CostUSD:   actualCost,
			Timestamp: time.Now(),
		}
		d.enqueueBillingUpdate(reqID, billingUpdate)
	}

	// Queue usage record asynchronously
	if d.UsageWorker != nil {
		apiKeyUUID, requestUUID, err := parseUsageRecordIDs(apiKeyRecord.ID, reqID)
		if err != nil {
			proxyLogger.Warn("skipping usage record enqueue due to invalid IDs", "error", err, "api_key_id", apiKeyRecord.ID, "request_id", reqID)
		} else {
			modelID, providerID := usageRecordEntityIDs(provider, modelDetails)
			usageRecord := &models.UsageRecord{
				ID:              uuid.New(),
				APIKeyID:        apiKeyUUID,
				ModelID:         modelID,
				ProviderID:      providerID,
				RequestID:       requestUUID,
				ModelName:       modelName,
				Endpoint:        "/v1/chat/completions",
				InputTokens:     pResp.InputTokens,
				OutputTokens:    pResp.OutputTokens,
				CachedTokens:    pResp.CachedTokens,
				ReasoningTokens: pResp.ReasoningTokens,
				ResponseTimeMS:  int(providerLatency.Milliseconds()),
				StatusCode:      pResp.StatusCode,
			}
			d.enqueueUsageRecord(reqID, usageRecord)
		}
	}

	// Record metrics
	d.Metrics.RecordRequest(
		apiKeyRecord.ID,
		apiKeyRecord.Name,
		apiKeyRecord.Tags,
		pResp.InputTokens,
		pResp.CachedTokens,
		pResp.OutputTokens,
		actualCost,
		time.Since(start),
	)

	// Return provider response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(pResp.StatusCode)
	_, _ = w.Write(pResp.Body)
}

// handleStreamingResponse handles Server-Sent Events streaming from provider
func (d *Dependencies) handleStreamingResponse(
	w http.ResponseWriter,
	r *http.Request,
	pResp *providers.ChatResponse,
	apiKeyRecord *auth.APIKeyRecord,
	reqID string,
	modelName string,
	providerModel string,
	provider providers.Provider,
	payload map[string]any,
	start time.Time,
	providerLatency time.Duration,
	modelDetails interface{},
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	// Keep long-lived SSE responses open beyond the server's global write timeout.
	responseController := http.NewResponseController(w)
	if err := responseController.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeJSONError(w, http.StatusInternalServerError, "failed to initialize streaming response")
		return
	}

	// Set headers for SSE streaming
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(pResp.StatusCode)

	defer pResp.Stream.Close()

	// Stream events to client
	reader := providers.NewStreamReader(pResp.Stream)
	defer reader.Close()

	totalCost := 0.0
	inputTokens := 0
	outputTokens := 0
	cachedTokens := 0
	reasoningTokens := 0
	usageReported := false
	eventCount := 0
	providerStreamCompleted := false
	streamErrText := ""

	for {
		event, err := reader.Read()
		if err == io.EOF || (event != nil && event.Done) {
			providerStreamCompleted = true
			break
		}
		if err != nil {
			streamErrText = fmt.Sprintf("stream read failed: %v", err)
			break
		}

		// Forward event to client
		if event.Data != nil {
			if usage, ok := extractStreamUsageFromEvent(event.Data); ok {
				usageReported = true
				inputTokens = usage.InputTokens
				outputTokens = usage.OutputTokens
				cachedTokens = usage.CachedTokens
				reasoningTokens = usage.ReasoningTokens
			}

			_, writeErr := w.Write([]byte("data: "))
			if writeErr != nil {
				streamErrText = fmt.Sprintf("stream write failed: %v", writeErr)
				break
			}
			_, writeErr = w.Write(event.Data)
			if writeErr != nil {
				streamErrText = fmt.Sprintf("stream write failed: %v", writeErr)
				break
			}
			_, writeErr = w.Write([]byte("\n\n"))
			if writeErr != nil {
				streamErrText = fmt.Sprintf("stream write failed: %v", writeErr)
				break
			}
			flusher.Flush()
			eventCount++
		}
	}

	streamCompleted := false
	if streamErrText == "" && providerStreamCompleted {
		if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
			streamErrText = fmt.Sprintf("stream finalization failed: %v", err)
		} else {
			flusher.Flush()
			streamCompleted = true
		}
	}

	if streamErrText != "" {
		proxyLogger.Warn("stream interrupted", "request_id", reqID, "api_key_id", apiKeyRecord.ID, "model", providerModel, "error", streamErrText)
	}

	accountingStatus := "reported"
	if !usageReported {
		reason := "provider_missing"
		if streamErrText != "" {
			reason = "interrupted"
		} else {
			streamErrText = "provider completed stream without terminal usage; cost is unknown"
		}
		accountingStatus = "unknown"
		d.Metrics.RecordStreamUsageMissing(provider.Type(), providerModel, reason)
		proxyLogger.Warn("stream usage unavailable", "request_id", reqID, "api_key_id", apiKeyRecord.ID, "provider", provider.Type(), "model", providerModel, "reason", reason)
	}

	if modelDetails != nil {
		if details, ok := modelDetails.(*storage.ModelWithDetails); ok && details.Model != nil {
			usageRecord := billableUsageRecord(provider.Type(), inputTokens, outputTokens, cachedTokens, reasoningTokens)
			totalCost = details.Model.CalculateCost(usageRecord)
		}
	}

	// Log the streaming request
	// Note: For streaming, cost calculation is more complex
	// We'd need to parse all chunks to get token counts
	logRec := &logging.LogRecord{
		Timestamp:      time.Now(),
		RequestID:      reqID,
		APIKeyID:       apiKeyRecord.ID,
		APIKeyName:     apiKeyRecord.Name,
		Provider:       provider.Type(),
		Model:          providerModel,
		Alias:          modelName,
		ProviderMs:     providerLatency.Milliseconds(),
		GatewayMs:      time.Since(start).Milliseconds(),
		CostUSD:        totalCost,
		Error:          streamErrText,
		RequestPayload: payload,
		ResponsePayload: map[string]any{
			"stream":            true,
			"completed":         streamCompleted,
			"provider_complete": providerStreamCompleted,
			"events":            eventCount,
			"input_tokens":      inputTokens,
			"output_tokens":     outputTokens,
			"cached_tokens":     cachedTokens,
			"reasoning_tokens":  reasoningTokens,
			"usage_reported":    usageReported,
			"accounting_status": accountingStatus,
		},
	}

	d.enqueueLogRecord(logRec)

	// Queue billing update asynchronously
	if totalCost > 0 && d.BillingWorker != nil {
		billingUpdate := &billing.BillingUpdate{
			APIKeyID:  apiKeyRecord.ID,
			CostUSD:   totalCost,
			Timestamp: time.Now(),
		}
		d.enqueueBillingUpdate(reqID, billingUpdate)
	}

	if d.UsageWorker != nil {
		apiKeyUUID, requestUUID, err := parseUsageRecordIDs(apiKeyRecord.ID, reqID)
		if err != nil {
			proxyLogger.Warn("skipping streaming usage record enqueue due to invalid IDs", "error", err, "api_key_id", apiKeyRecord.ID, "request_id", reqID)
		} else {
			modelID, providerID := usageRecordEntityIDs(provider, modelDetails)
			usageRecord := &models.UsageRecord{
				ID:              uuid.New(),
				APIKeyID:        apiKeyUUID,
				ModelID:         modelID,
				ProviderID:      providerID,
				RequestID:       requestUUID,
				ModelName:       modelName,
				Endpoint:        "/v1/chat/completions",
				InputTokens:     inputTokens,
				OutputTokens:    outputTokens,
				CachedTokens:    cachedTokens,
				ReasoningTokens: reasoningTokens,
				ResponseTimeMS:  int(providerLatency.Milliseconds()),
				StatusCode:      pResp.StatusCode,
				ErrorMessage:    streamErrText,
			}
			d.enqueueUsageRecord(reqID, usageRecord)
		}
	}

	// Record metrics with extracted token usage when available.
	d.Metrics.RecordRequest(
		apiKeyRecord.ID,
		apiKeyRecord.Name,
		apiKeyRecord.Tags,
		inputTokens,
		cachedTokens,
		outputTokens,
		totalCost,
		time.Since(start),
	)
}

// billableUsageRecord converts provider-reported usage counters into disjoint
// billable buckets expected by Model.CalculateCostNanoUSD. OpenAI and Vertex AI
// report cached_tokens as a subset of input/prompt tokens and reasoning_tokens
// as a subset of output/completion tokens, whereas Bedrock Converse reports
// cache-read input tokens separately from input tokens.
func billableUsageRecord(providerType string, inputTokens, outputTokens, cachedTokens, reasoningTokens int) models.UsageRecord {
	uncachedInput := inputTokens
	nonReasoningOutput := outputTokens
	if providerType != "bedrock" {
		uncachedInput = max(0, inputTokens-cachedTokens)
		nonReasoningOutput = max(0, outputTokens-reasoningTokens)
	}
	return models.UsageRecord{
		InputTokens:     uncachedInput,
		OutputTokens:    nonReasoningOutput,
		CachedTokens:    cachedTokens,
		ReasoningTokens: reasoningTokens,
	}
}

// ensureStreamUsageInPayload requests usage in final streaming chunk for OpenAI-compatible APIs.
func ensureStreamUsageInPayload(payload map[string]any) {
	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok || streamOptions == nil {
		streamOptions = map[string]any{}
	}
	streamOptions["include_usage"] = true
	payload["stream_options"] = streamOptions
}

// extractStreamUsageFromEvent extracts usage info from one SSE data chunk.
func extractStreamUsageFromEvent(data []byte) (providers.UsageInfo, bool) {
	type usageFields struct {
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		PromptDetails    struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		InputDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		CompletionDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		OutputDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}

	var chunk struct {
		Usage *usageFields `json:"usage"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil || chunk.Usage == nil {
		return providers.UsageInfo{}, false
	}

	usage := providers.UsageInfo{
		InputTokens:     chunk.Usage.InputTokens,
		OutputTokens:    chunk.Usage.OutputTokens,
		CachedTokens:    chunk.Usage.InputDetails.CachedTokens,
		ReasoningTokens: chunk.Usage.OutputDetails.ReasoningTokens,
	}

	if usage.InputTokens == 0 {
		usage.InputTokens = chunk.Usage.PromptTokens
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = chunk.Usage.CompletionTokens
	}
	if usage.CachedTokens == 0 {
		usage.CachedTokens = chunk.Usage.PromptDetails.CachedTokens
	}
	if usage.ReasoningTokens == 0 {
		usage.ReasoningTokens = chunk.Usage.CompletionDetails.ReasoningTokens
	}

	if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CachedTokens == 0 && usage.ReasoningTokens == 0 {
		return providers.UsageInfo{}, false
	}

	return usage, true
}

func parseUsageRecordIDs(apiKeyID, requestID string) (uuid.UUID, uuid.UUID, error) {
	apiKeyUUID, err := uuid.Parse(apiKeyID)
	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("invalid API key UUID %q: %w", apiKeyID, err)
	}

	requestUUID, err := uuid.Parse(requestID)
	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("invalid request UUID %q: %w", requestID, err)
	}

	return apiKeyUUID, requestUUID, nil
}

func usageRecordEntityIDs(provider providers.Provider, modelDetails interface{}) (uuid.UUID, uuid.UUID) {
	var modelID, providerID uuid.UUID
	if details, ok := modelDetails.(*storage.ModelWithDetails); ok && details != nil && details.Model != nil {
		modelID = details.Model.ID
	}
	if provider != nil {
		if parsed, err := uuid.Parse(provider.ID()); err == nil {
			providerID = parsed
		}
	}
	return modelID, providerID
}

func (d *Dependencies) enqueueLogRecord(logRec *logging.LogRecord) {
	if d.Logger == nil || logRec == nil {
		return
	}
	if err := d.Logger.Enqueue(logRec); err != nil {
		reportAsyncEnqueueFailure("request log", logRec.RequestID, logRec.APIKeyID, err)
	}
}

func (d *Dependencies) enqueueBillingUpdate(requestID string, update *billing.BillingUpdate) {
	if d.BillingWorker == nil || update == nil {
		return
	}
	if err := d.BillingWorker.Enqueue(context.Background(), update); err != nil {
		reportAsyncEnqueueFailure("billing update", requestID, update.APIKeyID, err, "cost_usd", update.CostUSD)
	}
}

func (d *Dependencies) enqueueUsageRecord(requestID string, record *models.UsageRecord) {
	if d.UsageWorker == nil || record == nil {
		return
	}
	if err := d.UsageWorker.Enqueue(context.Background(), record); err != nil {
		reportAsyncEnqueueFailure("usage record", requestID, record.APIKeyID.String(), err, "usage_record_id", record.ID.String())
	}
}

// newRequestID returns a UUID request ID for tracing
func newRequestID() string {
	return uuid.New().String()
}

// writeJSONError writes an OpenAI-compatible error response
func writeJSONError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	errorResp := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "invalid_request_error",
			"code":    statusCode,
		},
	}

	_ = json.NewEncoder(w).Encode(errorResp)
}
