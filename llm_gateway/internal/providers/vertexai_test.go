package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVertexAIChatForwardsOpenAIContractAndUsage(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer vertex-token" {
			t.Fatalf("unexpected authorization %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":11,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}}`)
	}))
	defer server.Close()

	provider, err := NewVertexAIProvider(ProviderConfig{
		ID: "vertex-id", Name: "Vertex", Credentials: map[string]string{"access_token": "vertex-token"},
		Config: map[string]any{"project_id": "project", "location": "europe-west4", "base_url": server.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	response, err := provider.Chat(context.Background(), ChatRequest{Model: "google/gemini-2.5-flash", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || response.InputTokens != 11 || response.OutputTokens != 7 || response.CachedTokens != 3 || response.ReasoningTokens != 2 {
		t.Fatalf("unexpected response: %+v", response)
	}
	if received["model"] != "google/gemini-2.5-flash" {
		t.Fatalf("model was not translated: %#v", received)
	}
	if _, mutated := payload["model"]; mutated {
		t.Fatal("Chat mutated the caller payload")
	}

	// Alias in payload["model"] must be replaced with resolved req.Model upstream.
	aliasPayload := map[string]any{"model": "fast-alias", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if _, err := provider.Chat(context.Background(), ChatRequest{Model: "google/gemini-2.5-flash", Payload: aliasPayload}); err != nil {
		t.Fatal(err)
	}
	if received["model"] != "google/gemini-2.5-flash" {
		t.Fatalf("alias model was not rewritten: %#v", received)
	}
	if aliasPayload["model"] != "fast-alias" {
		t.Fatal("Chat mutated alias payload")
	}
}

func TestVertexAIChatStreamsAndMapsHTTPError(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
		}))
		defer server.Close()
		provider := newTestVertexProvider(t, server.URL, nil)
		response, err := provider.Chat(context.Background(), ChatRequest{Model: "gemini", Stream: true, Payload: map[string]any{"stream": true}})
		if err != nil {
			t.Fatal(err)
		}
		defer response.Stream.Close()
		body, _ := io.ReadAll(response.Stream)
		if !strings.Contains(string(body), "[DONE]") {
			t.Fatalf("stream was not passed through: %s", body)
		}
	})

	t.Run("error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"quota"}}`)
		}))
		defer server.Close()
		provider := newTestVertexProvider(t, server.URL, nil)
		response, err := provider.Chat(context.Background(), ChatRequest{Model: "gemini", Payload: map[string]any{}})
		if err != nil || response.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(response.Body), "quota") {
			t.Fatalf("unexpected error response: response=%+v err=%v", response, err)
		}
	})
}

func TestVertexAIValidationAndCancellation(t *testing.T) {
	t.Run("validation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer vertex-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		provider := newTestVertexProvider(t, server.URL, map[string]any{"validation_url": server.URL})
		if err := provider.ValidateCredentials(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		}))
		defer server.Close()
		provider := newTestVertexProvider(t, server.URL, map[string]any{"request_timeout": "5s"})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := provider.Chat(ctx, ChatRequest{Model: "gemini", Payload: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
			t.Fatalf("expected cancellation error, got %v", err)
		}
	})
}

func TestVertexAIConfigurationValidation(t *testing.T) {
	if _, err := NewVertexAIProvider(ProviderConfig{Credentials: map[string]string{"access_token": "token"}, Config: map[string]any{}}); err == nil {
		t.Fatal("expected missing project_id error")
	}
	if _, err := NewVertexAIProvider(ProviderConfig{Credentials: map[string]string{"service_account_json": "not-json"}, Config: map[string]any{"project_id": "p"}}); err == nil {
		t.Fatal("expected malformed service account error")
	}
}

func TestVertexAIEndpointConstruction(t *testing.T) {
	tests := []struct {
		name               string
		location           string
		expectedBaseURL    string
		expectedValidation string
	}{
		{
			name:               "regional",
			location:           "europe-west4",
			expectedBaseURL:    "https://europe-west4-aiplatform.googleapis.com/v1/projects/project/locations/europe-west4/endpoints/openapi",
			expectedValidation: "https://europe-west4-aiplatform.googleapis.com/v1/projects/project/locations/europe-west4/publishers/google/models?pageSize=1",
		},
		{
			name:               "global",
			location:           "global",
			expectedBaseURL:    "https://aiplatform.googleapis.com/v1/projects/project/locations/global/endpoints/openapi",
			expectedValidation: "https://aiplatform.googleapis.com/v1/projects/project/locations/global/publishers/google/models?pageSize=1",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider, err := NewVertexAIProvider(ProviderConfig{
				Credentials: map[string]string{"access_token": "vertex-token"},
				Config:      map[string]any{"project_id": "project", "location": test.location},
			})
			if err != nil {
				t.Fatal(err)
			}
			vertex := provider.(*VertexAIProvider)
			if vertex.baseURL != test.expectedBaseURL {
				t.Fatalf("unexpected base URL %q", vertex.baseURL)
			}
			if vertex.validationURL != test.expectedValidation {
				t.Fatalf("unexpected validation URL %q", vertex.validationURL)
			}
		})
	}
}

func newTestVertexProvider(t *testing.T, baseURL string, extra map[string]any) *VertexAIProvider {
	t.Helper()
	config := map[string]any{"project_id": "project", "base_url": baseURL}
	for key, value := range extra {
		config[key] = value
	}
	provider, err := NewVertexAIProvider(ProviderConfig{ID: "vertex", Name: "Vertex", Credentials: map[string]string{"access_token": "vertex-token"}, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	return provider.(*VertexAIProvider)
}

func TestVertexAIStreamingNotCutOffByRequestTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		flusher.Flush()
		time.Sleep(120 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	provider := newTestVertexProvider(t, upstream.URL, map[string]any{"request_timeout": "60ms"})
	resp, err := provider.Chat(context.Background(), ChatRequest{
		Model:   "google/gemini-2.5-flash",
		Stream:  true,
		Payload: map[string]any{"stream": true},
	})
	if err != nil {
		t.Fatalf("Vertex stream failed: %v", err)
	}
	defer resp.Stream.Close()
	body, err := io.ReadAll(resp.Stream)
	if err != nil {
		t.Fatalf("reading long Vertex stream failed: %v", err)
	}
	if !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("expected full stream body, got %q", string(body))
	}

	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer stalled.Close()

	stalledProvider := newTestVertexProvider(t, stalled.URL, map[string]any{"request_timeout": "40ms"})
	_, err = stalledProvider.Chat(context.Background(), ChatRequest{
		Model:   "google/gemini-2.5-flash",
		Stream:  true,
		Payload: map[string]any{"stream": true},
	})
	if err == nil || !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Fatalf("expected response header timeout, got %v", err)
	}
}
