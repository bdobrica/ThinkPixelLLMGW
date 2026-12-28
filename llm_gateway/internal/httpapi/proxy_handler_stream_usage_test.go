package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/billing"
	"llm_gateway/internal/metrics"
	"llm_gateway/internal/middleware"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/storage"
)

func TestEnsureStreamUsageInPayload(t *testing.T) {
	payload := map[string]any{
		"stream": true,
		"stream_options": map[string]any{
			"include_obfuscation": false,
		},
	}

	ensureStreamUsageInPayload(payload)

	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("expected stream_options map")
	}
	if includeUsage, ok := streamOptions["include_usage"].(bool); !ok || !includeUsage {
		t.Fatalf("expected include_usage=true, got %v", streamOptions["include_usage"])
	}
	if includeObfuscation, ok := streamOptions["include_obfuscation"].(bool); !ok || includeObfuscation {
		t.Fatalf("compatible stream option was overwritten: %v", streamOptions)
	}
}

func TestExtractStreamUsageFromEvent_OpenAIFields(t *testing.T) {
	event := []byte(`{"usage":{"prompt_tokens":120,"completion_tokens":45,"prompt_tokens_details":{"cached_tokens":20},"completion_tokens_details":{"reasoning_tokens":5}}}`)

	usage, ok := extractStreamUsageFromEvent(event)
	if !ok {
		t.Fatalf("expected usage to be extracted")
	}

	if usage.InputTokens != 120 {
		t.Fatalf("expected input tokens 120, got %d", usage.InputTokens)
	}
	if usage.OutputTokens != 45 {
		t.Fatalf("expected output tokens 45, got %d", usage.OutputTokens)
	}
	if usage.CachedTokens != 20 {
		t.Fatalf("expected cached tokens 20, got %d", usage.CachedTokens)
	}
	if usage.ReasoningTokens != 5 {
		t.Fatalf("expected reasoning tokens 5, got %d", usage.ReasoningTokens)
	}
}

func TestExtractStreamUsageFromEvent_InputOutputFields(t *testing.T) {
	event := []byte(`{"usage":{"input_tokens":100,"output_tokens":40,"input_tokens_details":{"cached_tokens":10},"output_tokens_details":{"reasoning_tokens":3}}}`)

	usage, ok := extractStreamUsageFromEvent(event)
	if !ok {
		t.Fatalf("expected usage to be extracted")
	}

	if usage.InputTokens != 100 {
		t.Fatalf("expected input tokens 100, got %d", usage.InputTokens)
	}
	if usage.OutputTokens != 40 {
		t.Fatalf("expected output tokens 40, got %d", usage.OutputTokens)
	}
	if usage.CachedTokens != 10 {
		t.Fatalf("expected cached tokens 10, got %d", usage.CachedTokens)
	}
	if usage.ReasoningTokens != 3 {
		t.Fatalf("expected reasoning tokens 3, got %d", usage.ReasoningTokens)
	}
}

func TestExtractStreamUsageFromEvent_NoUsage(t *testing.T) {
	event := []byte(`{"id":"abc","choices":[{"delta":{"content":"hello"}}]}`)

	_, ok := extractStreamUsageFromEvent(event)
	if ok {
		t.Fatalf("expected no usage extraction")
	}
}

func TestParseUsageRecordIDs_Valid(t *testing.T) {
	apiKeyID := uuid.New().String()
	requestID := uuid.New().String()

	apiKeyUUID, requestUUID, err := parseUsageRecordIDs(apiKeyID, requestID)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if apiKeyUUID.String() != apiKeyID {
		t.Fatalf("expected api key UUID %s, got %s", apiKeyID, apiKeyUUID.String())
	}
	if requestUUID.String() != requestID {
		t.Fatalf("expected request UUID %s, got %s", requestID, requestUUID.String())
	}
}

func TestParseUsageRecordIDs_Invalid(t *testing.T) {
	_, _, err := parseUsageRecordIDs("not-a-uuid", uuid.New().String())
	if err == nil {
		t.Fatal("expected error for invalid api key UUID")
	}

	_, _, err = parseUsageRecordIDs(uuid.New().String(), "not-a-uuid")
	if err == nil {
		t.Fatal("expected error for invalid request UUID")
	}
}

func TestBillableUsageRecord_AvoidsDoubleCountingOpenAIAndPreservesBedrock(t *testing.T) {
	model := &models.Model{
		PricingComponents: []models.PricingComponent{
			{Direction: models.PricingDirectionInput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.002},
			{Direction: models.PricingDirectionCache, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.0005},
			{Direction: models.PricingDirectionOutput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.01},
		},
	}

	// OpenAI: 1000 input (800 cached, 200 uncached) + 200 output (150 reasoning, 50 text).
	// Expected: 200/1000*0.002 + 800/1000*0.0005 + 200/1000*0.01 = 0.0004 + 0.0004 + 0.002 = 0.0028.
	openAIRec := billableUsageRecord("openai", 1000, 200, 800, 150)
	if got := model.CalculateCostNanoUSD(openAIRec); got != models.MustNanoUSD(0.0028) {
		t.Fatalf("OpenAI cost = %d nano-USD, want %d", got, models.MustNanoUSD(0.0028))
	}

	// Without a cache pricing component, cached tokens fall back to input rate (1000/1000*0.002 + 200/1000*0.01 = 0.004).
	noCacheModel := &models.Model{
		PricingComponents: []models.PricingComponent{
			{Direction: models.PricingDirectionInput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.002},
			{Direction: models.PricingDirectionOutput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.01},
		},
	}
	if got := noCacheModel.CalculateCostNanoUSD(openAIRec); got != models.MustNanoUSD(0.004) {
		t.Fatalf("OpenAI no-cache fallback cost = %d nano-USD, want %d", got, models.MustNanoUSD(0.004))
	}

	// Bedrock: 1000 uncached input + 800 separate cache-read tokens + 200 output.
	// Expected: 1000/1000*0.002 + 800/1000*0.0005 + 200/1000*0.01 = 0.002 + 0.0004 + 0.002 = 0.0044.
	bedrockRec := billableUsageRecord("bedrock", 1000, 200, 800, 0)
	if got := model.CalculateCostNanoUSD(bedrockRec); got != models.MustNanoUSD(0.0044) {
		t.Fatalf("Bedrock cost = %d nano-USD, want %d", got, models.MustNanoUSD(0.0044))
	}
}

type vertexStreamCaptureProvider struct {
	id              string
	capturedPayload map[string]any
}

func (p *vertexStreamCaptureProvider) ID() string   { return p.id }
func (p *vertexStreamCaptureProvider) Name() string { return "Vertex" }
func (p *vertexStreamCaptureProvider) Type() string { return "vertexai" }
func (p *vertexStreamCaptureProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	p.capturedPayload = req.Payload
	return &providers.ChatResponse{
		StatusCode: http.StatusOK,
		Stream: io.NopCloser(bytes.NewBufferString(
			"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
		)),
	}, nil
}
func (p *vertexStreamCaptureProvider) ValidateCredentials(ctx context.Context) error { return nil }
func (p *vertexStreamCaptureProvider) Close() error                                  { return nil }

type staticResolveRegistry struct {
	provider providers.Provider
	model    string
	details  *storage.ModelWithDetails
}

func (r *staticResolveRegistry) ResolveModel(ctx context.Context, modelNameOrAlias string) (providers.Provider, string, error) {
	return r.provider, r.model, nil
}
func (r *staticResolveRegistry) ResolveModelWithDetails(ctx context.Context, modelNameOrAlias string) (providers.Provider, string, interface{}, error) {
	return r.provider, r.model, r.details, nil
}
func (r *staticResolveRegistry) GetProvider(ctx context.Context, providerID string) (providers.Provider, error) {
	return r.provider, nil
}
func (r *staticResolveRegistry) ListProviders(ctx context.Context) ([]providers.Provider, error) {
	return []providers.Provider{r.provider}, nil
}
func (r *staticResolveRegistry) Reload(ctx context.Context) error { return nil }
func (r *staticResolveRegistry) Close() error                     { return nil }

func TestHandleChat_VertexStreamRequestsUsageAndPopulatesUsageRecordEntityIDs(t *testing.T) {
	providerID := uuid.New()
	modelID := uuid.New()
	apiKeyID := uuid.New()

	provider := &vertexStreamCaptureProvider{id: providerID.String()}
	usageSink := &capturingUsageEnqueuer{}
	deps := &Dependencies{
		Providers: &staticResolveRegistry{
			provider: provider,
			model:    "google/gemini-2.5-flash",
			details:  &storage.ModelWithDetails{Model: &models.Model{ID: modelID, ModelName: "google/gemini-2.5-flash"}},
		},
		RateLimit:   allowAllLimiter{},
		Billing:     billing.NewNoopService(),
		UsageWorker: usageSink,
		Metrics:     metrics.NewNoopMetrics(),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"gemini-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req = req.WithContext(context.WithValue(req.Context(), middleware.APIKeyRecordKey, &auth.APIKeyRecord{
		ID:            apiKeyID.String(),
		Name:          "Test Key",
		AllowedModels: []string{"google/gemini-2.5-flash"},
	}))
	rec := httptest.NewRecorder()
	deps.handleChat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	streamOpts, ok := provider.capturedPayload["stream_options"].(map[string]any)
	if !ok || streamOpts["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true for vertexai, got %#v", provider.capturedPayload["stream_options"])
	}
	if len(usageSink.records) != 1 {
		t.Fatalf("expected 1 usage record, got %d", len(usageSink.records))
	}
	if usageSink.records[0].ModelID != modelID {
		t.Fatalf("UsageRecord.ModelID = %s, want %s", usageSink.records[0].ModelID, modelID)
	}
	if usageSink.records[0].ProviderID != providerID {
		t.Fatalf("UsageRecord.ProviderID = %s, want %s", usageSink.records[0].ProviderID, providerID)
	}
}
