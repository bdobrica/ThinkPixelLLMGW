package providers

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/models"
)

type testProvider struct {
	id       string
	closedCh chan struct{}
}

func newTestProvider(id string) *testProvider {
	return &testProvider{id: id, closedCh: make(chan struct{})}
}

func (p *testProvider) ID() string   { return p.id }
func (p *testProvider) Name() string { return p.id }
func (p *testProvider) Type() string { return "test" }
func (p *testProvider) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	return nil, nil
}
func (p *testProvider) ValidateCredentials(ctx context.Context) error { return nil }
func (p *testProvider) Close() error {
	select {
	case <-p.closedCh:
	default:
		close(p.closedCh)
	}
	return nil
}

func TestProviderRegistryRetireProviders_DelaysClosure(t *testing.T) {
	rawProvider := newTestProvider("provider-1")
	provider := newManagedProvider(rawProvider)
	registry := &ProviderRegistry{
		closeGracePeriod: 40 * time.Millisecond,
		stopCh:           make(chan struct{}),
	}

	registry.retireProviders([]*managedProvider{provider})

	select {
	case <-rawProvider.closedCh:
		t.Fatal("provider closed immediately; expected graceful delay")
	case <-time.After(15 * time.Millisecond):
	}

	select {
	case <-rawProvider.closedCh:
	case <-time.After(120 * time.Millisecond):
		t.Fatal("provider was not closed after grace period")
	}

	close(registry.stopCh)
	registry.wg.Wait()
}

func TestProviderRegistryRetireProviders_StopClosesEarly(t *testing.T) {
	rawProvider := newTestProvider("provider-2")
	provider := newManagedProvider(rawProvider)
	registry := &ProviderRegistry{
		closeGracePeriod: time.Minute,
		stopCh:           make(chan struct{}),
	}

	registry.retireProviders([]*managedProvider{provider})
	close(registry.stopCh)

	select {
	case <-rawProvider.closedCh:
	case <-time.After(120 * time.Millisecond):
		t.Fatal("provider was not closed promptly after registry stop")
	}

	registry.wg.Wait()
}

func TestManagedProvider_CloseIsIdempotent(t *testing.T) {
	rawProvider := newTestProvider("provider-3")
	provider := newManagedProvider(rawProvider)

	if err := provider.Close(); err != nil {
		t.Fatalf("first close returned error: %v", err)
	}
	if err := provider.Close(); err != nil {
		t.Fatalf("second close returned error: %v", err)
	}

	select {
	case <-rawProvider.closedCh:
	default:
		t.Fatal("provider should have been closed")
	}
}

func TestAsResponsesProvider_UnwrapsManagedProvider(t *testing.T) {
	openAI, err := NewOpenAIProvider(ProviderConfig{
		ID:          "openai-1",
		Name:        "OpenAI",
		Type:        "openai",
		Credentials: map[string]string{"api_key": "test-key"},
	})
	if err != nil {
		t.Fatalf("failed to create OpenAI provider: %v", err)
	}
	managedOpenAI := newManagedProvider(openAI)
	native, ok := AsResponsesProvider(managedOpenAI)
	if !ok || native == nil {
		t.Fatal("expected AsResponsesProvider to unwrap managedProvider around OpenAIProvider")
	}

	managedOther := newManagedProvider(newTestProvider("non-native"))
	if _, ok := AsResponsesProvider(managedOther); ok {
		t.Fatal("expected AsResponsesProvider to return false for non-Responses provider")
	}
	if _, ok := AsResponsesProvider(nil); ok {
		t.Fatal("expected AsResponsesProvider(nil) to return false")
	}
}

func TestMatchesModelProviderAndMapping(t *testing.T) {
	openAI1 := &models.Provider{ID: uuid.New(), Name: "openai-1", ProviderType: "openai", Enabled: true}
	openAI2 := &models.Provider{ID: uuid.New(), Name: "openai-2", ProviderType: "openai", Enabled: true}
	disabledOpenAI := &models.Provider{ID: uuid.New(), Name: "openai-disabled", ProviderType: "openai", Enabled: false}
	vertex := &models.Provider{ID: uuid.New(), Name: "vertex-1", ProviderType: "vertexai", Enabled: true}
	bedrock := &models.Provider{ID: uuid.New(), Name: "bedrock-1", ProviderType: "bedrock", Enabled: true}

	if !MatchesModelProvider(openAI2.ID.String(), openAI2.ProviderType, openAI2.ID.String()) {
		t.Fatal("expected exact provider UUID to match")
	}
	if MatchesModelProvider(openAI1.ID.String(), openAI1.ProviderType, openAI2.ID.String()) {
		t.Fatal("expected different provider UUID of same type not to match")
	}
	if !MatchesModelProvider(openAI1.ID.String(), openAI1.ProviderType, "openai") {
		t.Fatal("expected legacy provider type string to match compatible provider")
	}
	if !MatchesModelProvider(vertex.ID.String(), vertex.ProviderType, "vertex_ai") {
		t.Fatal("expected vertex_ai legacy string to match vertexai provider")
	}
	if !MatchesModelProvider(bedrock.ID.String(), bedrock.ProviderType, "aws_bedrock") {
		t.Fatal("expected aws_bedrock legacy string to match bedrock provider")
	}
	if MatchesModelProvider(vertex.ID.String(), vertex.ProviderType, "openai") {
		t.Fatal("expected incompatible legacy string not to match")
	}

	vertexIDs := ModelProviderIDsForProvider(vertex.ID.String(), vertex.ProviderType)
	for _, want := range []string{vertex.ID.String(), "vertexai", "vertex_ai"} {
		if !slices.Contains(vertexIDs, want) {
			t.Fatalf("ModelProviderIDsForProvider missing %q in %v", want, vertexIDs)
		}
	}

	mapped := mapModelsToProviders([]*models.Model{
		{ModelName: "admin-created-openai2", ProviderID: openAI2.ID.String()},
		{ModelName: "seeded-openai", ProviderID: "openai"},
		{ModelName: "pinned-to-disabled", ProviderID: disabledOpenAI.ID.String()},
		{ModelName: "vertex-catalog", ProviderID: "vertex_ai"},
		{ModelName: "bedrock-catalog", ProviderID: "aws_bedrock"},
	}, []*models.Provider{openAI1, openAI2, disabledOpenAI, vertex, bedrock})

	if got := mapped["admin-created-openai2"]; got != openAI2.ID.String() {
		t.Fatalf("admin-created-openai2 mapped to %q, want %q", got, openAI2.ID.String())
	}
	if got := mapped["seeded-openai"]; got != openAI1.ID.String() {
		t.Fatalf("seeded-openai mapped to %q, want %q", got, openAI1.ID.String())
	}
	if got, exists := mapped["pinned-to-disabled"]; exists {
		t.Fatalf("pinned-to-disabled should not route to another provider, got %q", got)
	}
	if got := mapped["vertex-catalog"]; got != vertex.ID.String() {
		t.Fatalf("vertex-catalog mapped to %q, want %q", got, vertex.ID.String())
	}
	if got := mapped["bedrock-catalog"]; got != bedrock.ID.String() {
		t.Fatalf("bedrock-catalog mapped to %q, want %q", got, bedrock.ID.String())
	}
}
