package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type fakeTranslatedTransport struct {
	payload  map[string]any
	streamed bool
	resp     *TransportResponse
	err      error
}

func (t *fakeTranslatedTransport) CreateChatCompletion(_ context.Context, payload map[string]any, stream bool) (*TransportResponse, error) {
	t.payload = payload
	t.streamed = stream
	if t.err != nil {
		return nil, t.err
	}
	return t.resp, nil
}

func TestCreateTranslatedVertexAIContinuationAndFunctionTools(t *testing.T) {
	callID := "call_weather_1"
	store := &fakeStateStore{
		predecessor: &Record{
			ID:      "resp_prev",
			Status:  StatusCompleted,
			Request: json.RawMessage(`{"instructions":"OLD_INSTRUCTIONS_MUST_NOT_LEAK"}`),
		},
		chainItems: []Item{
			{Direction: "input", ItemType: "message", TokenCount: 5, Payload: json.RawMessage(`{"type":"message","role":"user","content":"What is the weather in NYC?"}`)},
			{Direction: "output", ItemType: "function_call", CallID: &callID, TokenCount: 10, Payload: json.RawMessage(`{"type":"function_call","id":"item_fc_1","call_id":"call_weather_1","name":"get_weather","arguments":"{\"city\":\"NYC\"}"}`)},
		},
	}
	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id":"chatcmpl-vertex-1",
				"object":"chat.completion",
				"model":"google/gemini-2.5-pro",
				"choices":[{
					"index":0,
					"message":{"role":"assistant","content":"It is 21C in NYC."},
					"finish_reason":"stop"
				}],
				"usage":{
					"prompt_tokens":20,
					"completion_tokens":8,
					"total_tokens":28,
					"prompt_tokens_details":{"cached_tokens":4}
				}
			}`),
		},
	}
	caps, _ := ProviderCapabilities("vertexai")
	req := CreateRequest{
		Model:              "gemini-2.5-pro",
		PreviousResponseID: "resp_prev",
		Instructions:       json.RawMessage(`"Be concise."`),
		Input: Input{
			Set: true,
			Items: []InputItem{
				{Type: "function_call_output", CallID: callID, Output: json.RawMessage(`{"temp_c":21}`)},
			},
		},
		Tools: []Tool{
			{Type: "function", Name: "get_weather", Parameters: map[string]any{"type": "object"}},
			{Type: "function", Name: "unused_tool", Parameters: map[string]any{"type": "object"}},
		},
		ToolChoice: json.RawMessage(`{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}`),
		Text: &TextConfig{
			Format: &TextFormat{Type: "json_object"},
		},
	}

	result, status, err := (&Orchestrator{Store: store}).CreateTranslated(context.Background(), req, CreateOptions{
		Owner:               uuid.New(),
		ProviderModel:       "google/gemini-2.5-pro",
		ProviderType:        "vertexai",
		Capabilities:        caps,
		MaxContextTokens:    8192,
		TranslatedTransport: transport,
	})
	if err != nil {
		t.Fatalf("CreateTranslated: %v", err)
	}
	if status != http.StatusOK || result.Status != StatusCompleted || result.CompletedAt == nil {
		t.Fatalf("unexpected response status: status=%d resp=%#v", status, result)
	}
	if result.PreviousResponseID == nil || *result.PreviousResponseID != "resp_prev" {
		t.Fatalf("previous_response_id = %v, want resp_prev", result.PreviousResponseID)
	}
	if len(result.Output) != 1 || result.Output[0].Type != "message" || len(result.Output[0].Content) != 1 || result.Output[0].Content[0].Text != "It is 21C in NYC." {
		t.Fatalf("unexpected output: %#v", result.Output)
	}
	if result.Usage == nil || result.Usage.InputTokens != 20 || result.Usage.InputTokensDetails.CachedTokens != 4 || result.Usage.OutputTokens != 8 || result.Usage.TotalTokens != 28 {
		t.Fatalf("unexpected usage: %#v", result.Usage)
	}

	// Verify translated Chat Completions payload: current instructions only,
	// replayed messages + tool call + tool output, filtered allowed_tools, response_format.
	encodedPayload, _ := json.Marshal(transport.payload)
	if strings.Contains(string(encodedPayload), "OLD_INSTRUCTIONS_MUST_NOT_LEAK") {
		t.Fatalf("predecessor instructions leaked into translated payload: %s", encodedPayload)
	}
	msgs, ok := transport.payload["messages"].([]any)
	if !ok || len(msgs) != 4 {
		t.Fatalf("messages = %#v, want 4 (system, user, assistant tool_call, tool output)", transport.payload["messages"])
	}
	if msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != "Be concise." {
		t.Fatalf("unexpected system message: %#v", msgs[0])
	}
	if msgs[2].(map[string]any)["role"] != "assistant" || len(msgs[2].(map[string]any)["tool_calls"].([]any)) != 1 {
		t.Fatalf("unexpected assistant tool_calls message: %#v", msgs[2])
	}
	if msgs[3].(map[string]any)["role"] != "tool" || msgs[3].(map[string]any)["tool_call_id"] != callID {
		t.Fatalf("unexpected tool message: %#v", msgs[3])
	}
	tools := transport.payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("allowed_tools filter failed: got %d tools, want 1", len(tools))
	}
	if transport.payload["tool_choice"] != "auto" {
		t.Fatalf("tool_choice = %#v, want auto", transport.payload["tool_choice"])
	}
	if rf, ok := transport.payload["response_format"].(map[string]any); !ok || rf["type"] != "json_object" {
		t.Fatalf("response_format = %#v, want json_object", transport.payload["response_format"])
	}
}

func TestCreateTranslatedTruncationAndBedrockRestrictions(t *testing.T) {
	bedrockCaps, _ := ProviderCapabilities("bedrock")
	store := &fakeStateStore{}
	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id":"bedrock-1",
				"object":"chat.completion",
				"model":"anthropic.claude-3-5-sonnet",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Truncated answer"},"finish_reason":"length"}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
			}`),
		},
	}

	// Bedrock rejects structured response formats fail-closed before provider work.
	textInput := "hello"
	_, _, err := (&Orchestrator{Store: store}).CreateTranslated(context.Background(), CreateRequest{
		Model: "claude",
		Input: Input{Set: true, String: &textInput},
		Text:  &TextConfig{Format: &TextFormat{Type: "json_object"}},
	}, CreateOptions{
		Owner:               uuid.New(),
		ProviderModel:       "anthropic.claude-3-5-sonnet",
		ProviderType:        "bedrock",
		Capabilities:        bedrockCaps,
		MaxContextTokens:    4096,
		TranslatedTransport: transport,
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) || valErr.Param != "text.format" {
		t.Fatalf("expected text.format ValidationError, got %v", err)
	}
	if transport.payload != nil {
		t.Fatal("provider should not have been called on validation error")
	}

	// Truncation disabled fails closed when context exceeds window.
	largeText := strings.Repeat("word ", 200)
	_, _, err = (&Orchestrator{Store: store}).CreateTranslated(context.Background(), CreateRequest{
		Model:      "claude",
		Input:      Input{Set: true, String: &largeText},
		Truncation: TruncationDisabled,
	}, CreateOptions{
		Owner:               uuid.New(),
		ProviderModel:       "anthropic.claude-3-5-sonnet",
		ProviderType:        "bedrock",
		Capabilities:        bedrockCaps,
		MaxContextTokens:    50,
		TranslatedTransport: transport,
	})
	if !errors.Is(err, ErrContextLengthExceeded) {
		t.Fatalf("expected ErrContextLengthExceeded, got %v", err)
	}

	// Bedrock finish_reason=length maps to StatusIncomplete.
	result, status, err := (&Orchestrator{Store: store}).CreateTranslated(context.Background(), CreateRequest{
		Model: "claude",
		Input: Input{Set: true, String: &textInput},
	}, CreateOptions{
		Owner:               uuid.New(),
		ProviderModel:       "anthropic.claude-3-5-sonnet",
		ProviderType:        "bedrock",
		Capabilities:        bedrockCaps,
		MaxContextTokens:    4096,
		TranslatedTransport: transport,
	})
	if err != nil {
		t.Fatalf("CreateTranslated bedrock: %v", err)
	}
	if status != http.StatusOK || result.Status != StatusIncomplete || result.IncompleteDetails == nil || result.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatalf("unexpected incomplete result: %#v", result)
	}
	if result.CompletedAt != nil {
		t.Fatalf("incomplete response must not set completed_at: %v", *result.CompletedAt)
	}
}

func TestCreateTranslatedStreamVertexAITextAndFunctionCalls(t *testing.T) {
	store := &fakeStateStore{}
	sseBody := strings.Join([]string{
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking "},"finish_reason":null}]}`,
		``,
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"now."},"finish_reason":null}]}`,
		``,
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		``,
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"NYC\"}"}}]},"finish_reason":null}]}`,
		``,
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		``,
		`data: {"id":"chat-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":15,"completion_tokens":12,"total_tokens":27,"prompt_tokens_details":{"cached_tokens":3}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusOK,
			Stream:     io.NopCloser(strings.NewReader(sseBody)),
		},
	}
	caps, _ := ProviderCapabilities("vertexai")
	input := "Weather in NYC?"
	var outputBuf bytes.Buffer
	summary, status, err := (&Orchestrator{Store: store}).CreateTranslatedStream(
		context.Background(),
		CreateRequest{
			Model:  "gemini-2.5-pro",
			Input:  Input{Set: true, String: &input},
			Stream: true,
			Tools:  []Tool{{Type: "function", Name: "get_weather", Parameters: map[string]any{"type": "object"}}},
		},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "google/gemini-2.5-pro",
			ProviderType:        "vertexai",
			Capabilities:        caps,
			MaxContextTokens:    8192,
			TranslatedTransport: transport,
		},
		func(statusCode int) (*SSEWriter, error) {
			return NewSSEWriter(&outputBuf), nil
		},
	)
	if err != nil {
		t.Fatalf("CreateTranslatedStream: %v", err)
	}
	if status != http.StatusOK || !summary.Completed || !summary.UsageReported || summary.Usage == nil {
		t.Fatalf("unexpected stream summary: %#v", summary)
	}
	if summary.Usage.InputTokens != 15 || summary.Usage.OutputTokens != 12 || summary.Usage.InputTokensDetails.CachedTokens != 3 {
		t.Fatalf("unexpected usage: %#v", summary.Usage)
	}
	if opts, ok := transport.payload["stream_options"].(map[string]any); !ok || opts["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true for vertexai, got %#v", transport.payload["stream_options"])
	}
	if strings.Contains(outputBuf.String(), "[DONE]") {
		t.Fatalf("Responses SSE stream must never emit [DONE]:\n%s", outputBuf.String())
	}

	// Parse and validate every emitted SSE frame.
	events := parseWrittenSSEFrames(t, outputBuf.Bytes())
	wantTypes := []EventType{
		EventResponseCreated,
		EventResponseInProgress,
		EventOutputItemAdded, // message
		EventContentPartAdded,
		EventOutputTextDelta,
		EventOutputTextDelta,
		EventOutputTextDone,
		EventContentPartDone,
		EventOutputItemDone,  // message closed before tool call
		EventOutputItemAdded, // function_call
		EventFunctionCallArgumentsDelta,
		EventFunctionCallArgumentsDelta,
		EventFunctionCallArgumentsDone,
		EventOutputItemDone,
		EventResponseCompleted,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("got %d events (%v), want %d (%v)", len(events), eventTypes(events), len(wantTypes), wantTypes)
	}
	for i, want := range wantTypes {
		if events[i].EventType() != want || events[i].SequenceNumber() != int64(i) {
			t.Fatalf("event[%d] = (%s, seq=%d), want (%s, seq=%d)", i, events[i].EventType(), events[i].SequenceNumber(), want, i)
		}
	}
	completed := events[len(events)-1].(*ResponseEvent).Response
	if len(completed.Output) != 2 || completed.Output[0].Type != "message" || completed.Output[1].Type != "function_call" {
		t.Fatalf("unexpected terminal output: %#v", completed.Output)
	}
	if completed.Output[0].Content[0].Text != "Checking now." {
		t.Fatalf("message text = %q", completed.Output[0].Content[0].Text)
	}
	if completed.Output[1].CallID != "call_1" || completed.Output[1].Name != "get_weather" || completed.Output[1].Arguments != `{"city":"NYC"}` {
		t.Fatalf("function_call item = %#v", completed.Output[1])
	}
	if store.terminal.Status != StatusCompleted || len(store.terminal.Items) != 2 {
		t.Fatalf("terminal state not persisted cleanly: %#v", store.terminal)
	}
}

func TestCreateTranslatedStreamPrematureEOFFailsStateAndEmitsError(t *testing.T) {
	store := &fakeStateStore{}
	sseBody := `data: {"id":"chat-1","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}` + "\n\n"
	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusOK,
			Stream:     io.NopCloser(strings.NewReader(sseBody)),
		},
	}
	caps, _ := ProviderCapabilities("bedrock")
	input := "hi"
	var outputBuf bytes.Buffer
	summary, _, err := (&Orchestrator{Store: store}).CreateTranslatedStream(
		context.Background(),
		CreateRequest{Model: "claude", Input: Input{Set: true, String: &input}, Stream: true},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "anthropic.claude-3-5-sonnet",
			ProviderType:        "bedrock",
			Capabilities:        caps,
			MaxContextTokens:    4096,
			TranslatedTransport: transport,
		},
		func(int) (*SSEWriter, error) { return NewSSEWriter(&outputBuf), nil },
	)
	if err != nil {
		t.Fatalf("expected committed stream summary, got err=%v", err)
	}
	if summary.Status != StatusFailed || summary.Completed || summary.MissingReason != "interrupted" {
		t.Fatalf("unexpected failed summary: %#v", summary)
	}
	if store.terminal.Status != StatusFailed {
		t.Fatalf("expected StatusFailed persisted, got %s", store.terminal.Status)
	}
	events := parseWrittenSSEFrames(t, outputBuf.Bytes())
	if len(events) == 0 || events[len(events)-1].EventType() != EventError {
		t.Fatalf("expected terminal error event, got %v", eventTypes(events))
	}
}

func TestCreateTranslatedStreamUpstreamErrorBeforeHeaders(t *testing.T) {
	store := &fakeStateStore{}
	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusTooManyRequests,
			Body:       []byte(`{"error":{"message":"rate limited"}}`),
		},
	}
	caps, _ := ProviderCapabilities("vertexai")
	input := "hi"
	opened := false
	_, status, err := (&Orchestrator{Store: store}).CreateTranslatedStream(
		context.Background(),
		CreateRequest{Model: "gemini", Input: Input{Set: true, String: &input}, Stream: true},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "google/gemini-2.5-pro",
			ProviderType:        "vertexai",
			Capabilities:        caps,
			MaxContextTokens:    4096,
			TranslatedTransport: transport,
		},
		func(int) (*SSEWriter, error) {
			opened = true
			return nil, nil
		},
	)
	if opened {
		t.Fatal("openWriter must not be called on upstream non-2xx")
	}
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || status != http.StatusTooManyRequests {
		t.Fatalf("got status=%d err=%v, want 429 UpstreamError", status, err)
	}
	if store.terminal.Status != StatusFailed {
		t.Fatalf("expected StatusFailed persisted, got %s", store.terminal.Status)
	}
}

func TestCreateTranslatedIgnoresClientMetadataAndRejectsNamespaceTools(t *testing.T) {
	store := &fakeStateStore{}
	transport := &fakeTranslatedTransport{
		resp: &TransportResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"chatcmpl_1","object":"chat.completion","created":1,"model":"google/gemini-2.5-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`),
		},
	}
	caps, _ := ProviderCapabilities("vertexai")
	input := "hi"
	_, _, err := (&Orchestrator{Store: store}).CreateTranslated(
		context.Background(),
		CreateRequest{
			Model:          "gemini",
			Input:          Input{Set: true, String: &input},
			ClientMetadata: map[string]string{"session_id": "sess_1"},
		},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "google/gemini-2.5-pro",
			ProviderType:        "vertexai",
			Capabilities:        caps,
			MaxContextTokens:    4096,
			TranslatedTransport: transport,
		},
	)
	if err != nil {
		t.Fatalf("CreateTranslated with client_metadata failed: %v", err)
	}
	if _, leaked := transport.payload["client_metadata"]; leaked {
		t.Fatalf("client_metadata must not be forwarded to Chat Completions: %#v", transport.payload)
	}

	_, _, err = (&Orchestrator{Store: store}).CreateTranslated(
		context.Background(),
		CreateRequest{
			Model: "gemini",
			Input: Input{Set: true, String: &input},
			Tools: []Tool{{
				Type:        "namespace",
				Name:        "mcp",
				Description: stringPointer("MCP"),
				Tools:       []Tool{{Type: "function", Name: "echo", Parameters: map[string]any{"type": "object"}}},
			}},
		},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "google/gemini-2.5-pro",
			ProviderType:        "vertexai",
			Capabilities:        caps,
			MaxContextTokens:    4096,
			TranslatedTransport: transport,
		},
	)
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || validationErr.Code != "unsupported_tool" {
		t.Fatalf("expected unsupported_tool for namespace on translated route, got %v", err)
	}

	emptyTools := []Tool{}
	_, _, err = (&Orchestrator{Store: store}).CreateTranslated(
		context.Background(),
		CreateRequest{
			Model: "gemini",
			Input: Input{
				Set: true,
				Items: []InputItem{
					{Type: "additional_tools", ID: "at_1", Role: "developer", Tools: &emptyTools},
					{Type: "message", Role: "user", Content: json.RawMessage(`"hi"`)},
				},
			},
		},
		CreateOptions{
			Owner:               uuid.New(),
			ProviderModel:       "google/gemini-2.5-pro",
			ProviderType:        "vertexai",
			Capabilities:        caps,
			MaxContextTokens:    4096,
			TranslatedTransport: transport,
		},
	)
	if !errors.As(err, &validationErr) || validationErr.Code != "unsupported_item_type" {
		t.Fatalf("expected unsupported_item_type for additional_tools on translated route, got %v", err)
	}
}

func parseWrittenSSEFrames(t *testing.T, raw []byte) []StreamEvent {
	t.Helper()
	reader := newUpstreamSSEReader(io.NopCloser(bytes.NewReader(raw)))
	var events []StreamEvent
	for {
		frame, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read SSE frame: %v", err)
		}
		ev, err := DecodeStreamEvent(frame.Data)
		if err != nil {
			t.Fatalf("decode SSE event %q: %v", frame.Event, err)
		}
		if frame.Event != string(ev.EventType()) {
			t.Fatalf("SSE event header %q != payload type %q", frame.Event, ev.EventType())
		}
		events = append(events, ev)
	}
	return events
}

func eventTypes(events []StreamEvent) []EventType {
	out := make([]EventType, len(events))
	for i, ev := range events {
		out[i] = ev.EventType()
	}
	return out
}
