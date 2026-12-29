//go:build integration

package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/billing"
	"llm_gateway/internal/config"
	"llm_gateway/internal/metrics"
	"llm_gateway/internal/models"
	"llm_gateway/internal/providers"
	"llm_gateway/internal/responses"
	"llm_gateway/internal/storage"
)

func TestBudgetedResponsesRejectConcurrentOverCapDispatch(t *testing.T) {
	skipIfNoDatabase(t)
	db := setupTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	providerID, modelID := uuid.New(), uuid.New()
	var calls atomic.Int32
	reachedProvider, allowResponse := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(allowResponse) }) }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			http.Error(w, "unexpected second dispatch", http.StatusInternalServerError)
			return
		}
		var payload responses.CreateRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil ||
			payload.MaxOutputTokens == nil || *payload.MaxOutputTokens != 5 || payload.ServiceTier != "default" ||
			payload.ParallelToolCalls == nil || *payload.ParallelToolCalls ||
			len(payload.Tools) != 1 || payload.Tools[0].Name != "approved_tool" {
			t.Error("provider request did not enforce the pinned output, tier and client tool")
		}
		close(reachedProvider)
		select {
		case <-allowResponse:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp_bounded_up","object":"response","created_at":1,"completed_at":2,"status":"completed","model":"test-model-v1","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`)
	}))
	defer upstream.Close()
	defer release()
	provider, err := providers.NewOpenAIProvider(providers.ProviderConfig{
		ID: providerID.String(), Type: "openai", Name: "bounded",
		Credentials: map[string]string{"api_key": "temporary-test"},
		Config:      map[string]any{"base_url": upstream.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &models.Model{
		ID: modelID, ProviderID: providerID.String(), ModelName: "test-model-v1", Version: "v1",
		Currency: "USD", SupportsTextInput: true, SupportsTextOutput: true, SupportsFunctionCalling: true, SupportsParallelFunctionCalling: true, MaxContextWindowTokens: 10,
		Metadata: models.JSONB{"responses_budget_profile": "native-openai-text/v1"},
		PricingComponents: []models.PricingComponent{
			{Direction: models.PricingDirectionInput, Modality: models.PricingModalityText, Unit: models.PricingUnitToken, PriceNanoUSD: 2},
			{Direction: models.PricingDirectionOutput, Modality: models.PricingModalityText, Unit: models.PricingUnitToken, PriceNanoUSD: 3},
		},
	}
	store, err := responses.NewStore(db.SQLX(), setupTestEncryption(t), responses.StoreConfig{Retention: time.Hour, TransientRetention: time.Minute, OrphanedAfter: time.Minute, MaxChainDepth: 10, MaxChainItems: 50, MaxChainBytes: 65536, MaxChainTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	deps := &Dependencies{
		DB: db, APIKeys: NewDatabaseAPIKeyStore(storage.NewAPIKeyRepository(db)),
		Providers: &staticResponsesRegistry{provider: provider, providerModel: model.ModelName, details: &storage.ModelWithDetails{Model: model}},
		Metrics:   &metrics.NoopMetrics{}, RateLimit: allowAllLimiter{}, Billing: billing.NewNoopService(), Responses: &responses.Orchestrator{Store: store},
	}
	system := httptest.NewRecorder()
	requestBody, err := json.Marshal(CreateAPIKeyRequest{
		Name: "budget-test-" + uuid.NewString(), AllowedModels: []string{model.ModelName},
		ExpiresAt: new(time.Now().Add(time.Minute).UTC().Format(time.RFC3339)), ResponsesBudget: &models.ResponsesBudget{
			SchemaVersion: models.ResponsesToolBudgetVersion, ModelID: modelID, ProviderID: providerID,
			ProviderModel: model.ModelName, LimitNanoUSD: 35, MaxOutputTokens: 5, ToolName: "approved_tool",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	admin := NewAdminAPIKeysHandler(db)
	admin.Create(system, httptest.NewRequest(http.MethodPost, "/admin/keys", bytes.NewReader(requestBody)))
	var created APIKeyCreatedResponse
	var echoed models.ResponsesBudget
	if system.Code != http.StatusCreated || json.Unmarshal(system.Body.Bytes(), &created) != nil ||
		!strings.HasPrefix(created.Key, models.ResponsesBudgetKeyPrefix) || created.ResponsesReservedNanoUSD == nil ||
		json.Unmarshal(created.ResponsesBudget, &echoed) != nil || echoed.SchemaVersion != models.ResponsesToolBudgetVersion ||
		echoed.ToolName != "approved_tool" {
		t.Fatalf("budget key creation failed: HTTP %d", system.Code)
	}
	keyPath := "/admin/keys/" + created.ID
	t.Cleanup(func() {
		admin.Delete(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, keyPath, nil))
	})

	cfg := &config.Config{}
	cfg.Responses.Enabled = true
	mux := http.NewServeMux()
	registerRoutes(mux, deps, cfg)
	send := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+created.Key)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, r)
		return response
	}
	if bad := send("/v1/chat/completions", "{}"); bad.Code != http.StatusForbidden {
		t.Fatalf("restricted key reached Chat Completions: %d", bad.Code)
	}
	const sample = `{"model":"test-model-v1","input":"hello","max_output_tokens":30,"tools":[{"type":"function","name":"approved_tool","parameters":{"type":"object","properties":{}}},{"type":"function","name":"other_tool","parameters":{"type":"object","properties":{}}}],"parallel_tool_calls":true}`
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send("/v1/responses", sample) }()
	select {
	case <-reachedProvider:
	case got := <-done:
		t.Fatalf("first request failed before reaching provider: %d %s", got.Code, got.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("provider dispatch did not arrive")
	}

	if competing := send("/v1/responses", sample); competing.Code != http.StatusPaymentRequired {
		t.Fatalf("concurrent request escaped reservation: %d %s", competing.Code, competing.Body.String())
	}
	release()
	select {
	case got := <-done:
		if got.Code != 200 {
			t.Fatalf("first model request failed: %d %s", got.Code, got.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("model request did not complete")
	}
	cutoff := httptest.NewRecorder()
	admin.Update(cutoff, httptest.NewRequest(http.MethodPut, keyPath, strings.NewReader(`{"enabled":false}`)))
	if cutoff.Code != http.StatusOK {
		t.Fatalf("model key retirement failed: %d %s", cutoff.Code, cutoff.Body.String())
	}
	if after := send("/v1/responses", sample); after.Code != http.StatusUnauthorized || calls.Load() != 1 {
		t.Fatalf("disabled key reached the provider: %d %d", after.Code, calls.Load())
	}
	status := httptest.NewRecorder()
	admin.GetByID(status, httptest.NewRequest(http.MethodGet, keyPath, nil))
	var detail APIKeyDetailResponse
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &detail) != nil || detail.Enabled ||
		detail.ResponsesReservedNanoUSD == nil || *detail.ResponsesReservedNanoUSD != 35 ||
		detail.ResponsesBudgetUsage == nil || *detail.ResponsesBudgetUsage != (storage.ResponsesBudgetUsage{TotalRequests: 1, MeasuredNanoUSD: 7}) {
		t.Fatalf("wrong retained model accounting: %d %s", status.Code, status.Body.String())
	}
}
