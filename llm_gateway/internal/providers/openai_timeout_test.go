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

func TestOpenAIProviderCreateResponseUsesNativeEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatalf("unexpected request: %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"model":"gpt-test"`) {
			t.Fatalf("unexpected body: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_upstream","usage":{"input_tokens":2,"output_tokens":3,"input_tokens_details":{"cached_tokens":1},"output_tokens_details":{"reasoning_tokens":1}}}`))
	}))
	defer server.Close()
	providerValue, err := NewOpenAIProvider(ProviderConfig{ID: "id", Name: "test", Credentials: map[string]string{"api_key": "test-key"}, Config: map[string]any{"base_url": server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	provider := providerValue.(*OpenAIProvider)
	response, err := provider.CreateResponse(context.Background(), ResponsesRequest{Payload: []byte(`{"model":"gpt-test","input":"hi"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if response.InputTokens != 2 || response.OutputTokens != 3 || response.CachedTokens != 1 || response.ReasoningTokens != 1 {
		t.Fatalf("unexpected usage: %#v", response)
	}
}

func TestOpenAIProviderCreateResponseStreaming(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("unexpected request: path=%s accept=%q", r.URL.Path, r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n"))
	}))
	defer server.Close()
	providerValue, err := NewOpenAIProvider(ProviderConfig{ID: "id", Name: "test", Credentials: map[string]string{"api_key": "test-key"}, Config: map[string]any{"base_url": server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	provider := providerValue.(*OpenAIProvider)
	response, err := provider.CreateResponse(context.Background(), ResponsesRequest{Payload: []byte(`{"model":"gpt-test","input":"hi","stream":true}`), Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if response.Stream == nil {
		t.Fatal("expected streaming response body")
	}
	defer response.Stream.Close()
	body, err := io.ReadAll(response.Stream)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "event: response.created") {
		t.Fatalf("unexpected stream body: %s", body)
	}
}

func TestOpenAIProviderChatOverridesAliasModelWithoutMutatingPayload(t *testing.T) {
	var sentModel string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		sentModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer server.Close()

	provider, err := NewOpenAIProvider(ProviderConfig{
		ID:          "openai-alias",
		Name:        "OpenAI",
		Type:        "openai",
		Credentials: map[string]string{"api_key": "test-key"},
		Config:      map[string]any{"base_url": server.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"model": "fast-alias", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if _, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-4o-mini", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if sentModel != "gpt-4o-mini" {
		t.Fatalf("upstream model = %q, want gpt-4o-mini", sentModel)
	}
	if payload["model"] != "fast-alias" {
		t.Fatalf("caller payload was mutated: %v", payload["model"])
	}
}

func TestOpenAIProviderTimesOutStalledUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	provider, err := NewOpenAIProvider(ProviderConfig{
		ID: "openai-test", Name: "OpenAI Test", Type: "openai",
		Credentials: map[string]string{"api_key": "test-key"},
		Config:      map[string]any{"base_url": upstream.URL, "request_timeout": "50ms"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Chat(context.Background(), ChatRequest{Model: "test", Payload: map[string]any{"model": "test"}})
	if err == nil || !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("expected stalled upstream timeout, got %v", err)
	}
}

func TestNewOpenAIProvider_UsesConfiguredRequestTimeout(t *testing.T) {
	provider, err := NewOpenAIProvider(ProviderConfig{
		ID:   "openai-test",
		Name: "OpenAI Test",
		Type: "openai",
		Credentials: map[string]string{
			"api_key": "test-key",
		},
		Config: map[string]any{
			"request_timeout": "15s",
		},
	})
	if err != nil {
		t.Fatalf("expected provider creation to succeed: %v", err)
	}

	op, ok := provider.(*OpenAIProvider)
	if !ok {
		t.Fatalf("expected OpenAIProvider type")
	}

	if op.client.Timeout != 15*time.Second {
		t.Fatalf("expected timeout 15s, got %v", op.client.Timeout)
	}
}

func TestNewOpenAIProvider_UsesDefaultTimeoutWhenUnset(t *testing.T) {
	provider, err := NewOpenAIProvider(ProviderConfig{
		ID:   "openai-test",
		Name: "OpenAI Test",
		Type: "openai",
		Credentials: map[string]string{
			"api_key": "test-key",
		},
	})
	if err != nil {
		t.Fatalf("expected provider creation to succeed: %v", err)
	}

	op, ok := provider.(*OpenAIProvider)
	if !ok {
		t.Fatalf("expected OpenAIProvider type")
	}

	if op.client.Timeout != openAITimeout {
		t.Fatalf("expected default timeout %v, got %v", openAITimeout, op.client.Timeout)
	}
}

func TestNewOpenAIProvider_IgnoresInvalidRequestTimeout(t *testing.T) {
	provider, err := NewOpenAIProvider(ProviderConfig{
		ID:   "openai-test",
		Name: "OpenAI Test",
		Type: "openai",
		Credentials: map[string]string{
			"api_key": "test-key",
		},
		Config: map[string]any{
			"request_timeout": "not-a-duration",
		},
	})
	if err != nil {
		t.Fatalf("expected provider creation to succeed: %v", err)
	}

	op, ok := provider.(*OpenAIProvider)
	if !ok {
		t.Fatalf("expected OpenAIProvider type")
	}

	if op.client.Timeout != openAITimeout {
		t.Fatalf("expected default timeout %v, got %v", openAITimeout, op.client.Timeout)
	}
}

func TestOpenAIProviderStreamingNotCutOffByRequestTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"chunk\":1}\n\n"))
		flusher.Flush()
		time.Sleep(120 * time.Millisecond)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	providerVal, err := NewOpenAIProvider(ProviderConfig{
		ID:          "openai-stream-timeout",
		Name:        "OpenAI Stream",
		Type:        "openai",
		Credentials: map[string]string{"api_key": "test-key"},
		Config:      map[string]any{"base_url": upstream.URL, "request_timeout": "60ms"},
	})
	if err != nil {
		t.Fatal(err)
	}
	op := providerVal.(*OpenAIProvider)

	t.Run("chat_stream_exceeds_request_timeout", func(t *testing.T) {
		resp, err := op.Chat(context.Background(), ChatRequest{
			Model:   "gpt-4o",
			Stream:  true,
			Payload: map[string]any{"model": "gpt-4o", "stream": true},
		})
		if err != nil {
			t.Fatalf("Chat stream failed: %v", err)
		}
		defer resp.Stream.Close()
		body, err := io.ReadAll(resp.Stream)
		if err != nil {
			t.Fatalf("reading long stream failed: %v", err)
		}
		if !strings.Contains(string(body), "[DONE]") {
			t.Fatalf("expected full stream body, got %q", string(body))
		}
	})

	t.Run("responses_stream_exceeds_request_timeout", func(t *testing.T) {
		resp, err := op.CreateResponse(context.Background(), ResponsesRequest{
			Payload: []byte(`{"model":"gpt-4o","input":"hi","stream":true}`),
			Stream:  true,
		})
		if err != nil {
			t.Fatalf("CreateResponse stream failed: %v", err)
		}
		defer resp.Stream.Close()
		body, err := io.ReadAll(resp.Stream)
		if err != nil {
			t.Fatalf("reading long Responses stream failed: %v", err)
		}
		if !strings.Contains(string(body), "[DONE]") {
			t.Fatalf("expected full stream body, got %q", string(body))
		}
	})

	t.Run("stream_still_times_out_stalled_headers", func(t *testing.T) {
		stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer stalled.Close()

		stalledProvider, err := NewOpenAIProvider(ProviderConfig{
			ID:          "openai-stalled-headers",
			Name:        "OpenAI Stalled",
			Type:        "openai",
			Credentials: map[string]string{"api_key": "test-key"},
			Config:      map[string]any{"base_url": stalled.URL, "request_timeout": "40ms"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = stalledProvider.Chat(context.Background(), ChatRequest{
			Model:   "gpt-4o",
			Stream:  true,
			Payload: map[string]any{"model": "gpt-4o", "stream": true},
		})
		if err == nil || !strings.Contains(err.Error(), "timeout awaiting response headers") {
			t.Fatalf("expected response header timeout, got %v", err)
		}
	})
}
