package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/billing"
	"llm_gateway/internal/logging"
	"llm_gateway/internal/metrics"
	"llm_gateway/internal/middleware"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/responses"
	"llm_gateway/internal/storage"
)

type wrappedTestProvider struct {
	providers.Provider
}

func (w *wrappedTestProvider) Unwrap() providers.Provider { return w.Provider }

type staticResponsesRegistry struct {
	provider      providers.Provider
	providerModel string
	details       *storage.ModelWithDetails
}

func (r *staticResponsesRegistry) ResolveModel(context.Context, string) (providers.Provider, string, error) {
	return r.provider, r.providerModel, nil
}
func (r *staticResponsesRegistry) ResolveModelWithDetails(context.Context, string) (providers.Provider, string, interface{}, error) {
	return r.provider, r.providerModel, r.details, nil
}
func (r *staticResponsesRegistry) GetProvider(context.Context, string) (providers.Provider, error) {
	return r.provider, nil
}
func (r *staticResponsesRegistry) ListProviders(context.Context) ([]providers.Provider, error) {
	return []providers.Provider{r.provider}, nil
}
func (r *staticResponsesRegistry) Reload(context.Context) error { return nil }
func (r *staticResponsesRegistry) Close() error                 { return nil }

type allowAllLimiter struct{}

func (allowAllLimiter) Allow(context.Context, string) bool { return true }
func (allowAllLimiter) AllowWithDetails(context.Context, string, int) (bool, int, time.Time, error) {
	return true, 59, time.Now().Add(time.Minute), nil
}

type captureLogSink struct {
	records []*logging.LogRecord
}

func (c *captureLogSink) Enqueue(rec *logging.LogRecord) error {
	c.records = append(c.records, rec)
	return nil
}
func (c *captureLogSink) Shutdown(context.Context) error { return nil }

type captureBillingQueue struct {
	updates []*billing.BillingUpdate
}

func (c *captureBillingQueue) Enqueue(_ context.Context, update *billing.BillingUpdate) error {
	c.updates = append(c.updates, update)
	return nil
}

type captureUsageQueue struct {
	records []*models.UsageRecord
}

func (c *captureUsageQueue) Enqueue(_ context.Context, record *models.UsageRecord) error {
	c.records = append(c.records, record)
	return nil
}

type captureMetrics struct {
	metrics.NoopMetrics
	recordedRequests int
	missingUsage     []string
}

func (c *captureMetrics) RecordRequest(string, string, map[string]string, int, int, int, float64, time.Duration) {
	c.recordedRequests++
}
func (c *captureMetrics) RecordStreamUsageMissing(provider, model, reason string) {
	c.missingUsage = append(c.missingUsage, provider+":"+model+":"+reason)
}

type memoryResponsesStore struct {
	records     map[string]*responses.Record
	items       map[string][]responses.Item
	correlation map[string]string
}

func newMemoryResponsesStore() *memoryResponsesStore {
	return &memoryResponsesStore{
		records:     make(map[string]*responses.Record),
		items:       make(map[string][]responses.Item),
		correlation: make(map[string]string),
	}
}

func (s *memoryResponsesStore) Create(_ context.Context, record responses.CreateRecord, items []responses.Item) error {
	now := time.Now().UTC()
	s.records[record.ID] = &responses.Record{
		ID:                 record.ID,
		APIKeyID:           record.APIKeyID,
		PreviousResponseID: record.PreviousResponseID,
		Status:             responses.StatusQueued,
		Stored:             record.Stored,
		Model:              record.Model,
		Request:            record.Request,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.items[record.ID] = append([]responses.Item(nil), items...)
	return nil
}
func (s *memoryResponsesStore) Get(_ context.Context, owner uuid.UUID, id string) (*responses.Record, error) {
	rec, ok := s.records[id]
	if !ok || rec.APIKeyID != owner {
		return nil, responses.ErrNotFound
	}
	return rec, nil
}
func (s *memoryResponsesStore) GetItems(_ context.Context, _ uuid.UUID, id string) ([]responses.Item, error) {
	return s.items[id], nil
}
func (s *memoryResponsesStore) Delete(_ context.Context, owner uuid.UUID, id string) error {
	rec, ok := s.records[id]
	if !ok || rec.APIKeyID != owner {
		return responses.ErrNotFound
	}
	delete(s.records, id)
	return nil
}
func (s *memoryResponsesStore) LoadChain(_ context.Context, owner uuid.UUID, id string) ([]responses.Record, []responses.Item, error) {
	rec, err := s.Get(context.Background(), owner, id)
	if err != nil {
		return nil, nil, err
	}
	return []responses.Record{*rec}, s.items[id], nil
}
func (s *memoryResponsesStore) MarkInProgress(_ context.Context, _ uuid.UUID, id string) error {
	if rec, ok := s.records[id]; ok {
		rec.Status = responses.StatusInProgress
	}
	return nil
}
func (s *memoryResponsesStore) SetProviderCorrelationID(_ context.Context, _ uuid.UUID, id, corr string) error {
	s.correlation[id] = corr
	if rec, ok := s.records[id]; ok {
		c := corr
		rec.ProviderCorrelationID = &c
	}
	return nil
}
func (s *memoryResponsesStore) Complete(_ context.Context, _ uuid.UUID, id string, update responses.TerminalUpdate) error {
	if rec, ok := s.records[id]; ok {
		rec.Status = update.Status
		rec.Usage = update.Usage
		rec.Error = update.Error
		rec.IncompleteDetails = update.IncompleteDetails
		s.items[id] = append(s.items[id], update.Items...)
	}
	return nil
}
func (s *memoryResponsesStore) EncryptOpaquePayload(value []byte) (*string, error) {
	sealed := "sealed:" + string(value)
	return &sealed, nil
}
func (s *memoryResponsesStore) DecryptOpaquePayload(value string) ([]byte, error) {
	return []byte(strings.TrimPrefix(value, "sealed:")), nil
}

func newResponsesTestDeps(t *testing.T, upstream *httptest.Server, supportsStreaming bool) (*Dependencies, *captureLogSink, *captureBillingQueue, *captureUsageQueue, *captureMetrics, *memoryResponsesStore) {
	t.Helper()
	openAI, err := providers.NewOpenAIProvider(providers.ProviderConfig{
		ID:          "prov-1",
		Name:        "OpenAI",
		Type:        "openai",
		Credentials: map[string]string{"api_key": "test-upstream-key"},
		Config:      map[string]any{"base_url": upstream.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &models.Model{
		ID:                      uuid.New(),
		ModelName:               "gpt-5.1",
		ProviderID:              "openai",
		SupportsNativeStreaming: supportsStreaming,
		SupportsFunctionCalling: true,
		SupportsReasoning:       true,
		PricingComponents: []models.PricingComponent{
			{Direction: models.PricingDirectionInput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.002},
			{Direction: models.PricingDirectionOutput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.008},
		},
	}
	logSink := &captureLogSink{}
	billingQ := &captureBillingQueue{}
	usageQ := &captureUsageQueue{}
	metricCapture := &captureMetrics{}
	store := newMemoryResponsesStore()
	deps := &Dependencies{
		// Wrap OpenAIProvider to verify registry wrapper unwrapping works end-to-end.
		Providers: &staticResponsesRegistry{
			provider:      &wrappedTestProvider{Provider: openAI},
			providerModel: "gpt-5.1",
			details:       &storage.ModelWithDetails{Model: model, PricingComponents: model.PricingComponents},
		},
		RateLimit:     allowAllLimiter{},
		Billing:       billing.NewNoopService(),
		Logger:        logSink,
		BillingWorker: billingQ,
		UsageWorker:   usageQ,
		Metrics:       metricCapture,
		Responses:     &responses.Orchestrator{Store: store},
	}
	return deps, logSink, billingQ, usageQ, metricCapture, store
}

func withAPIKeyContext(req *http.Request, keyID string) *http.Request {
	record := &auth.APIKeyRecord{
		ID:                 keyID,
		Name:               "test-key",
		RateLimitPerMinute: 60,
		Tags:               map[string]string{"env": "test"},
	}
	return req.WithContext(context.WithValue(req.Context(), middleware.APIKeyRecordKey, record))
}

func TestHandleResponsesStreamingEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("unexpected upstream request: %s accept=%q", r.URL.Path, r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_up_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"in_progress\",\"error\":null,\"incomplete_details\":null,\"model\":\"gpt-5.1\",\"previous_response_id\":null,\"output\":[],\"tools\":[],\"tool_choice\":\"auto\",\"parallel_tool_calls\":true,\"truncation\":\"disabled\",\"usage\":null,\"metadata\":{},\"store\":true,\"background\":false,\"max_output_tokens\":null}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"id\":\"msg_up_1\",\"type\":\"message\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
			"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_up_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"msg_up_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"Hi\"}\n\n",
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"sequence_number\":4,\"item_id\":\"msg_up_1\",\"output_index\":0,\"content_index\":0,\"text\":\"Hi\"}\n\n",
			"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"sequence_number\":5,\"item_id\":\"msg_up_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":6,\"output_index\":0,\"item\":{\"id\":\"msg_up_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":7,\"response\":{\"id\":\"resp_up_1\",\"object\":\"response\",\"created_at\":1,\"completed_at\":2,\"status\":\"completed\",\"error\":null,\"incomplete_details\":null,\"model\":\"gpt-5.1\",\"previous_response_id\":null,\"output\":[{\"id\":\"msg_up_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hi\",\"annotations\":[]}]}],\"tools\":[],\"tool_choice\":\"auto\",\"parallel_tool_calls\":true,\"truncation\":\"disabled\",\"usage\":{\"input_tokens\":1000,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":500,\"output_tokens_details\":{\"reasoning_tokens\":0},\"total_tokens\":1500},\"metadata\":{},\"store\":true,\"background\":false,\"max_output_tokens\":null}}\n\n",
		}
		for _, frame := range frames {
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()

	deps, logSink, billingQ, usageQ, metricCapture, _ := newResponsesTestDeps(t, upstream, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","input":"hello","stream":true}`))
	req = withAPIKeyContext(req, uuid.New().String())
	rec := httptest.NewRecorder()

	deps.handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("X-Accel-Buffering = %q", rec.Header().Get("X-Accel-Buffering"))
	}
	body := rec.Body.String()
	if strings.Contains(body, "resp_up_1") || strings.Contains(body, "msg_up_1") || strings.Contains(body, "[DONE]") {
		t.Fatalf("upstream IDs or [DONE] leaked into response:\n%s", body)
	}
	if !strings.Contains(body, "event: response.completed\n") {
		t.Fatalf("missing terminal event in response:\n%s", body)
	}
	if len(billingQ.updates) != 1 || billingQ.updates[0].CostUSD <= 0 {
		t.Fatalf("expected positive billing update, got %#v", billingQ.updates)
	}
	if len(usageQ.records) != 1 || usageQ.records[0].Endpoint != "/v1/responses" || usageQ.records[0].InputTokens != 1000 || usageQ.records[0].OutputTokens != 500 {
		t.Fatalf("unexpected usage records: %#v", usageQ.records)
	}
	if len(logSink.records) != 1 || metricCapture.recordedRequests != 1 || len(metricCapture.missingUsage) != 0 {
		t.Fatalf("unexpected logs/metrics: logs=%d reqs=%d missing=%v", len(logSink.records), metricCapture.recordedRequests, metricCapture.missingUsage)
	}
}

func TestHandleResponsesStreamingRecordsMissingUsageOnInterruption(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_up_2\",\"object\":\"response\",\"created_at\":1,\"status\":\"in_progress\",\"error\":null,\"incomplete_details\":null,\"model\":\"gpt-5.1\",\"previous_response_id\":null,\"output\":[],\"tools\":[],\"tool_choice\":\"auto\",\"parallel_tool_calls\":true,\"truncation\":\"disabled\",\"usage\":null,\"metadata\":{},\"store\":true,\"background\":false,\"max_output_tokens\":null}}\n\n"))
	}))
	defer upstream.Close()

	deps, logSink, billingQ, usageQ, metricCapture, _ := newResponsesTestDeps(t, upstream, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","input":"hello","stream":true}`))
	req = withAPIKeyContext(req, uuid.New().String())
	rec := httptest.NewRecorder()

	deps.handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(billingQ.updates) != 0 {
		t.Fatalf("interrupted stream must not claim billing cost: %#v", billingQ.updates)
	}
	if len(metricCapture.missingUsage) != 1 || metricCapture.missingUsage[0] != "openai:gpt-5.1:interrupted" {
		t.Fatalf("missing usage metric = %v", metricCapture.missingUsage)
	}
	if len(usageQ.records) != 1 || usageQ.records[0].ErrorMessage == "" {
		t.Fatalf("expected error message on interrupted usage record: %#v", usageQ.records)
	}
	if len(logSink.records) != 1 {
		t.Fatalf("expected log record")
	}
	payload, _ := logSink.records[0].ResponsePayload.(map[string]any)
	if payload["accounting_status"] != "unknown" || payload["usage_reported"] != false {
		t.Fatalf("unexpected stream log payload: %#v", payload)
	}
}

func TestHandleResponsesStreamingUpstreamErrorReturnsJSON(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid input","type":"invalid_request_error"}}`))
	}))
	defer upstream.Close()

	deps, _, _, _, _, _ := newResponsesTestDeps(t, upstream, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","input":"hello","stream":true}`))
	req = withAPIKeyContext(req, uuid.New().String())
	rec := httptest.NewRecorder()

	deps.handleResponses(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if !strings.Contains(rec.Body.String(), "invalid input") {
		t.Fatalf("unexpected error body: %s", rec.Body.String())
	}
}

func TestHandleResponsesRejectsStreamingWhenModelDisallowsIt(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	deps, _, _, _, _, _ := newResponsesTestDeps(t, upstream, false)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","input":"hello","stream":true}`))
	req = withAPIKeyContext(req, uuid.New().String())
	rec := httptest.NewRecorder()

	deps.handleResponses(rec, req)

	if called {
		t.Fatal("upstream must not be called when model catalog disables streaming")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleResponsesNonStreamingWorksThroughWrappedProvider(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp_up_sync","object":"response","created_at":1,"completed_at":2,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-5.1","previous_response_id":null,"output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":{"input_tokens":5,"input_tokens_details":{"cached_tokens":0},"output_tokens":3,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":8},"metadata":{},"store":true,"background":false,"max_output_tokens":null}`))
	}))
	defer upstream.Close()

	deps, _, _, _, _, _ := newResponsesTestDeps(t, upstream, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5.1","input":"hello"}`)))
	req = withAPIKeyContext(req, uuid.New().String())
	rec := httptest.NewRecorder()

	deps.handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp responses.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID == "resp_up_sync" || !strings.HasPrefix(resp.ID, "resp_") {
		t.Fatalf("unexpected gateway response ID: %q", resp.ID)
	}
}

func TestHandleResponsesTranslatedVertexAIStreamingAndContinuation(t *testing.T) {
	var seenPayloads []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected Vertex AI path: %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode upstream payload: %v", err)
		}
		seenPayloads = append(seenPayloads, body)

		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			chunks := []string{
				`data: {"id":"v-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}]}` + "\n\n",
				`data: {"id":"v-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Vertex!"},"finish_reason":null}]}` + "\n\n",
				`data: {"id":"v-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
				`data: {"id":"v-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}` + "\n\n",
				"data: [DONE]\n\n",
			}
			for _, chunk := range chunks {
				_, _ = w.Write([]byte(chunk))
				w.(http.Flusher).Flush()
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id":"v-2",
			"object":"chat.completion",
			"model":"google/gemini-2.5-pro",
			"choices":[{"index":0,"message":{"role":"assistant","content":"Follow-up answer"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":120,"completion_tokens":40,"total_tokens":160}
		}`))
	}))
	defer upstream.Close()

	vertexProvider, err := providers.NewVertexAIProvider(providers.ProviderConfig{
		ID:          "prov-vertex",
		Name:        "Vertex AI",
		Type:        "vertexai",
		Credentials: map[string]string{"access_token": "vertex-token"},
		Config:      map[string]any{"project_id": "proj-1", "location": "us-central1", "base_url": upstream.URL},
	})
	if err != nil {
		t.Fatalf("NewVertexAIProvider: %v", err)
	}
	model := &models.Model{
		ID:                              uuid.New(),
		ModelName:                       "google/gemini-2.5-pro",
		ProviderID:                      "vertexai",
		SupportsStreamingOutput:         true,
		SupportsFunctionCalling:         true,
		SupportsParallelFunctionCalling: true,
		MaxInputTokens:                  32000,
		PricingComponents: []models.PricingComponent{
			{Direction: models.PricingDirectionInput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.001},
			{Direction: models.PricingDirectionOutput, Modality: models.PricingModalityText, Unit: models.PricingUnit1KTokens, Price: 0.004},
		},
	}
	billingQ := &captureBillingQueue{}
	usageQ := &captureUsageQueue{}
	metricCapture := &captureMetrics{}
	store := newMemoryResponsesStore()
	deps := &Dependencies{
		Providers: &staticResponsesRegistry{
			provider:      &wrappedTestProvider{Provider: vertexProvider},
			providerModel: "google/gemini-2.5-pro",
			details:       &storage.ModelWithDetails{Model: model, PricingComponents: model.PricingComponents},
		},
		RateLimit:     allowAllLimiter{},
		Billing:       billing.NewNoopService(),
		Logger:        &captureLogSink{},
		BillingWorker: billingQ,
		UsageWorker:   usageQ,
		Metrics:       metricCapture,
		Responses:     &responses.Orchestrator{Store: store},
	}

	keyID := uuid.New().String()

	// 1. Streaming request to Vertex AI translated Responses route.
	streamReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gemini-2.5-pro","instructions":"Be brief.","input":"Say hi","stream":true}`))
	streamReq = withAPIKeyContext(streamReq, keyID)
	streamRec := httptest.NewRecorder()
	deps.handleResponses(streamRec, streamReq)

	if streamRec.Code != http.StatusOK {
		t.Fatalf("stream status = %d, body = %s", streamRec.Code, streamRec.Body.String())
	}
	sseText := streamRec.Body.String()
	if strings.Contains(sseText, "[DONE]") || !strings.Contains(sseText, "event: response.completed\n") || !strings.Contains(sseText, `"delta":"Hello "`) {
		t.Fatalf("unexpected translated SSE response:\n%s", sseText)
	}
	if len(billingQ.updates) != 1 || billingQ.updates[0].CostUSD <= 0 {
		t.Fatalf("expected billing update from Vertex stream, got %#v", billingQ.updates)
	}
	if len(usageQ.records) != 1 || usageQ.records[0].InputTokens != 100 || usageQ.records[0].OutputTokens != 50 {
		t.Fatalf("unexpected usage records: %#v", usageQ.records)
	}

	// Find persisted gateway response ID and continue conversation with non-streaming request.
	var firstRespID string
	for id := range store.records {
		firstRespID = id
	}
	if firstRespID == "" {
		t.Fatal("expected first response persisted in store")
	}

	// 2. Follow-up request referencing previous_response_id.
	followReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gemini-2.5-pro","previous_response_id":"`+firstRespID+`","input":"And now?"}`))
	followReq = withAPIKeyContext(followReq, keyID)
	followRec := httptest.NewRecorder()
	deps.handleResponses(followRec, followReq)

	if followRec.Code != http.StatusOK {
		t.Fatalf("follow-up status = %d, body = %s", followRec.Code, followRec.Body.String())
	}
	var followResp responses.Response
	if err := json.Unmarshal(followRec.Body.Bytes(), &followResp); err != nil {
		t.Fatal(err)
	}
	if followResp.PreviousResponseID == nil || *followResp.PreviousResponseID != firstRespID {
		t.Fatalf("unexpected previous_response_id: %v", followResp.PreviousResponseID)
	}
	if len(followResp.Output) != 1 || followResp.Output[0].Content[0].Text != "Follow-up answer" {
		t.Fatalf("unexpected follow-up output: %#v", followResp.Output)
	}
	if len(seenPayloads) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(seenPayloads))
	}
	// Verify second request replayed user + assistant history without inheriting old instructions.
	secondMsgs, _ := seenPayloads[1]["messages"].([]any)
	if len(secondMsgs) != 3 {
		t.Fatalf("expected 3 replayed messages (user, assistant, user), got %#v", secondMsgs)
	}
}

type fakeBedrockChatProvider struct {
	called bool
}

func (f *fakeBedrockChatProvider) ID() string   { return "prov-bedrock" }
func (f *fakeBedrockChatProvider) Name() string { return "Bedrock" }
func (f *fakeBedrockChatProvider) Type() string { return "bedrock" }
func (f *fakeBedrockChatProvider) ValidateCredentials(context.Context) error {
	return nil
}
func (f *fakeBedrockChatProvider) Close() error { return nil }
func (f *fakeBedrockChatProvider) Chat(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	f.called = true
	if req.Stream {
		body := strings.Join([]string{
			`data: {"id":"bedrock-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			``,
			`data: {"id":"bedrock-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"From Bedrock"},"finish_reason":null}]}`,
			``,
			`data: {"id":"bedrock-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			``,
			`data: {"id":"bedrock-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")
		return &providers.ChatResponse{StatusCode: http.StatusOK, Stream: io.NopCloser(strings.NewReader(body))}, nil
	}
	return &providers.ChatResponse{
		StatusCode: http.StatusOK,
		Body:       []byte(`{"id":"bedrock-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"From Bedrock"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`),
	}, nil
}

func TestHandleResponsesTranslatedBedrockStreamingAndToolGate(t *testing.T) {
	bedrock := &fakeBedrockChatProvider{}
	model := &models.Model{
		ID:                      uuid.New(),
		ModelName:               "anthropic.claude-3-5-sonnet",
		ProviderID:              "bedrock",
		SupportsStreamingOutput: true,
		SupportsFunctionCalling: true, // Provider capability must still block function tools on Bedrock!
		MaxInputTokens:          32000,
	}
	deps := &Dependencies{
		Providers: &staticResponsesRegistry{
			provider:      bedrock,
			providerModel: "anthropic.claude-3-5-sonnet",
			details:       &storage.ModelWithDetails{Model: model},
		},
		RateLimit: allowAllLimiter{},
		Billing:   billing.NewNoopService(),
		Logger:    &captureLogSink{},
		Metrics:   &captureMetrics{},
		Responses: &responses.Orchestrator{Store: newMemoryResponsesStore()},
	}

	keyID := uuid.New().String()

	// Function tools on Bedrock must fail closed BEFORE provider execution.
	toolReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude","input":"hi","tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]}`))
	toolReq = withAPIKeyContext(toolReq, keyID)
	toolRec := httptest.NewRecorder()
	deps.handleResponses(toolRec, toolReq)

	if toolRec.Code != http.StatusBadRequest || bedrock.called {
		t.Fatalf("Bedrock function tool should fail before provider call: status=%d called=%v body=%s", toolRec.Code, bedrock.called, toolRec.Body.String())
	}

	// Text streaming on Bedrock succeeds and emits Responses SSE events.
	streamReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"claude","input":"hi","stream":true}`))
	streamReq = withAPIKeyContext(streamReq, keyID)
	streamRec := httptest.NewRecorder()
	deps.handleResponses(streamRec, streamReq)

	if streamRec.Code != http.StatusOK || !bedrock.called {
		t.Fatalf("Bedrock stream failed: status=%d called=%v body=%s", streamRec.Code, bedrock.called, streamRec.Body.String())
	}
	if !strings.Contains(streamRec.Body.String(), "event: response.completed\n") || !strings.Contains(streamRec.Body.String(), `"delta":"From Bedrock"`) {
		t.Fatalf("unexpected Bedrock SSE output:\n%s", streamRec.Body.String())
	}
}
