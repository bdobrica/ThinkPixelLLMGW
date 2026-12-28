package responses

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

type compatibilitySnapshot struct {
	SnapshotDate string            `json:"snapshot_date"`
	ReleaseStage string            `json:"release_stage"`
	Operations   map[string]bool   `json:"operations"`
	Providers    map[string]string `json:"providers"`
	OutputItems  []string          `json:"output_item_types"`
	StreamEvents []string          `json:"advertised_stream_events"`
}

func TestDatedCompatibilitySnapshotMatchesExecutableGates(t *testing.T) {
	body, err := os.ReadFile("testdata/compatibility_snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot compatibilitySnapshot
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.SnapshotDate != "2026-08-25" || snapshot.ReleaseStage != "experimental" {
		t.Fatalf("unexpected compatibility baseline: %#v", snapshot)
	}
	if !snapshot.Operations["create"] || !snapshot.Operations["stream"] || !snapshot.Operations["retrieve"] || !snapshot.Operations["delete"] ||
		snapshot.Operations["cancel"] || snapshot.Operations["background"] {
		t.Fatalf("operation claims exceed the qualified surface: %#v", snapshot.Operations)
	}
	for _, providerType := range []string{"vertexai", "bedrock"} {
		capabilities, _ := ProviderCapabilities(providerType)
		if snapshot.Providers[providerType] != "translated_streaming" ||
			!capabilities.ResponsesEnabled ||
			capabilities.ResponsesTransport != SupportTranslated ||
			capabilities.StateStorage != SupportGateway ||
			capabilities.StreamingEvents != SupportTranslated {
			t.Fatalf("%s translated streaming snapshot does not match executable capability gate: snapshot=%q caps=%#v", providerType, snapshot.Providers[providerType], capabilities)
		}
	}
	openAI, _ := ProviderCapabilities("openai")
	if snapshot.Providers["openai"] != "native_streaming" || openAI.StreamingEvents != SupportNative {
		t.Fatal("OpenAI streaming snapshot does not match executable capability gate")
	}
	if len(snapshot.StreamEvents) == 0 {
		t.Fatal("native OpenAI streaming baseline must list advertised stream events")
	}
}

func TestStreamEventGoldenSequence(t *testing.T) {
	file, err := os.Open("testdata/stream_events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	want := []EventType{EventResponseCreated, EventOutputItemAdded, EventContentPartAdded, EventOutputTextDelta, EventOutputTextDone, EventResponseCompleted}
	scanner := bufio.NewScanner(file)
	index := 0
	for scanner.Scan() {
		event, err := DecodeStreamEvent(scanner.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if index >= len(want) || event.EventType() != want[index] || event.SequenceNumber() != int64(index) {
			t.Fatalf("event %d = type %q sequence %d", index, event.EventType(), event.SequenceNumber())
		}
		index++
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if index != len(want) {
		t.Fatalf("decoded %d events, want %d", index, len(want))
	}
}

func TestDecodeCreateRequestGolden(t *testing.T) {
	body, err := os.ReadFile("testdata/create_request.json")
	if err != nil {
		t.Fatal(err)
	}
	request, err := DecodeCreateRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	if request.Model != "gpt-5.1" || request.Input.String != nil || len(request.Input.Items) != 2 {
		t.Fatalf("unexpected request decode: %#v", request)
	}
	if request.Input.Items[0].Type != "message" || request.Input.Items[1].Type != "function_call_output" {
		t.Fatalf("item order or type changed: %#v", request.Input.Items)
	}
	if len(request.Tools) != 1 || request.Tools[0].Type != "function" || request.Tools[0].Name != "get_weather" {
		t.Fatalf("function tool changed: %#v", request.Tools)
	}
	if request.Truncation != TruncationDisabled || len(request.Include) != 1 || request.Include[0] != IncludeEncryptedReasoning {
		t.Fatalf("request controls changed: %#v", request)
	}
}

func TestResponseGoldenPreservesHeterogeneousOutputOrderAndUsage(t *testing.T) {
	body, err := os.ReadFile("testdata/response.json")
	if err != nil {
		t.Fatal(err)
	}
	var response Response
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if response.ID != "resp_contract_1" || response.Object != "response" || response.Status != StatusCompleted {
		t.Fatalf("response envelope changed: %#v", response)
	}
	wantTypes := []string{"reasoning", "message", "function_call"}
	if len(response.Output) != len(wantTypes) {
		t.Fatalf("got %d output items", len(response.Output))
	}
	for index, want := range wantTypes {
		if response.Output[index].Type != want {
			t.Fatalf("output[%d] type = %q, want %q", index, response.Output[index].Type, want)
		}
	}
	if response.Usage == nil || response.Usage.InputTokensDetails.CachedTokens != 5 || response.Usage.OutputTokensDetails.ReasoningTokens != 7 || response.Usage.TotalTokens != 55 {
		t.Fatalf("usage detail changed: %#v", response.Usage)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip Response
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	for index := range wantTypes {
		if roundTrip.Output[index].ID != response.Output[index].ID || roundTrip.Output[index].Type != response.Output[index].Type {
			t.Fatalf("round trip changed output[%d]", index)
		}
	}
}

func TestStringInputUnion(t *testing.T) {
	request, err := DecodeCreateRequest([]byte(`{"model":"gpt-5.1","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if request.Input.String == nil || *request.Input.String != "hello" || request.Input.Items != nil {
		t.Fatalf("unexpected string input: %#v", request.Input)
	}
}

func TestCreateRequestValidation(t *testing.T) {
	tests := []struct {
		name, body, param, code string
	}{
		{"missing model", `{"input":"hello"}`, "model", "missing_required_parameter"},
		{"missing input", `{"model":"gpt-5.1"}`, "input", "missing_required_parameter"},
		{"unknown field", `{"model":"gpt-5.1","input":"hello","mystery":true}`, "", "invalid_json"},
		{"state conflict", `{"model":"gpt-5.1","input":"hello","previous_response_id":"resp_1","conversation":"conv_1"}`, "previous_response_id", "invalid_parameter_combination"},
		{"stream options", `{"model":"gpt-5.1","input":"hello","stream_options":{"include_obfuscation":false}}`, "stream_options", "invalid_parameter_combination"},
		{"background stream", `{"model":"gpt-5.1","input":"hello","background":true,"stream":true}`, "background", "unsupported_parameter_combination"},
		{"tool", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"weather"}]}`, "tools[0].parameters", "missing_required_parameter"},
		{"tool name", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"bad name","parameters":{"type":"object"}}]}`, "tools[0].name", "invalid_value"},
		{"duplicate tool name", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"weather","parameters":{"type":"object"}},{"type":"function","name":"weather","parameters":{"type":"object"}}]}`, "tools[1].name", "invalid_value"},
		{"strict schema", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"weather","strict":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}`, "tools[0].parameters.additionalProperties", "invalid_json_schema"},
		{"named tool choice", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"missing"}}`, "tool_choice.name", "invalid_value"},
		{"allowed tools", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","mode":"sometimes","tools":[{"type":"function","name":"weather"}]}}`, "tool_choice.mode", "invalid_value"},
		{"invalid call arguments", `{"model":"gpt-5.1","input":[{"type":"function_call","call_id":"call_1","name":"weather","arguments":"{"}]}`, "input[0].arguments", "invalid_json"},
		{"input item", `{"model":"gpt-5.1","input":[{"type":"message","role":"tool","content":"x"}]}`, "input[0].role", "invalid_value"},
		{"include", `{"model":"gpt-5.1","input":"hello","include":["unknown"]}`, "include[0]", "invalid_value"},
		{"client_metadata non-string", `{"model":"gpt-5.1","input":"hello","client_metadata":{"turn":1}}`, "", "invalid_json"},
		{"client_metadata empty key", `{"model":"gpt-5.1","input":"hello","client_metadata":{"":"v"}}`, "client_metadata", "invalid_value"},
		{"prompt_cache_retention invalid", `{"model":"gpt-5.1","input":"hello","prompt_cache_retention":"7d"}`, "prompt_cache_retention", "invalid_value"},
		{"namespace missing description", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}}]}]}`, "tools[0].description", "missing_required_parameter"},
		{"namespace empty tools", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"namespace","name":"mcp","description":"MCP tools","tools":[]}]}`, "tools[0].tools", "empty_array"},
		{"nested namespace", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"namespace","name":"outer","description":"Outer","tools":[{"type":"namespace","name":"inner","description":"Inner","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}}]}]}]}`, "tools[0].tools[0].type", "invalid_value"},
		{"duplicate tool name inside namespace", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"namespace","name":"mcp","description":"MCP","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}},{"type":"function","name":"echo","parameters":{"type":"object"}}]}]}`, "tools[0].tools[1].name", "invalid_value"},
		{"custom tool invalid grammar syntax", `{"model":"gpt-5.1","input":"hello","tools":[{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"ebnf","definition":"x"}}]}`, "tools[0].format.syntax", "invalid_value"},
		{"invalid message phase", `{"model":"gpt-5.1","input":[{"type":"message","role":"assistant","phase":"thinking","content":"hi"}]}`, "input[0].phase", "invalid_value"},
		{"invalid function_call namespace", `{"model":"gpt-5.1","input":[{"type":"function_call","call_id":"call_1","namespace":"bad ns","name":"echo","arguments":"{}"}]}`, "input[0].namespace", "invalid_value"},
		{"invalid reasoning context", `{"model":"gpt-6-luna","input":"hello","reasoning":{"effort":"medium","context":"last_turn"}}`, "reasoning.context", "invalid_value"},
		{"additional_tools missing role", `{"model":"gpt-6-luna","input":[{"type":"additional_tools","id":"at_1","tools":[]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].role", "missing_required_parameter"},
		{"additional_tools invalid role", `{"model":"gpt-6-luna","input":[{"type":"additional_tools","id":"at_1","role":"user","tools":[]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].role", "invalid_value"},
		{"additional_tools missing tools", `{"model":"gpt-6-luna","input":[{"type":"additional_tools","id":"at_1","role":"developer"},{"type":"message","role":"user","content":"hi"}]}`, "input[0].tools", "missing_required_parameter"},
		{"additional_tools duplicate tool name", `{"model":"gpt-6-luna","input":[{"type":"additional_tools","id":"at_1","role":"developer","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}},{"type":"function","name":"echo","parameters":{"type":"object"}}]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].tools[1].name", "invalid_value"},
		{"message item with tools", `{"model":"gpt-6-luna","input":[{"type":"message","role":"user","content":"hi","tools":[]}]}`, "input[0].tools", "invalid_value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeCreateRequest([]byte(test.body))
			var validationError *ValidationError
			if !errors.As(err, &validationError) {
				t.Fatalf("got %v, want ValidationError", err)
			}
			if validationError.Param != test.param || validationError.Code != test.code {
				t.Fatalf("got param=%q code=%q, want param=%q code=%q", validationError.Param, validationError.Code, test.param, test.code)
			}
			envelope := validationError.Envelope()
			if envelope.Error.Type != "invalid_request_error" || envelope.Error.Param == nil || *envelope.Error.Param != test.param {
				t.Fatalf("unexpected error envelope: %#v", envelope)
			}
		})
	}
}

func TestMetadataLimits(t *testing.T) {
	longKey := strings.Repeat("k", 65)
	request := CreateRequest{Model: "gpt-5.1", Input: Input{Set: true, String: stringPointer("hello")}, Metadata: map[string]string{longKey: "value"}}
	var validationError *ValidationError
	if err := request.Validate(); !errors.As(err, &validationError) || validationError.Code != "metadata_key_too_long" {
		t.Fatalf("got %v", err)
	}
}

func TestDecodeCreateRequestSupportsNamespaceToolsAndClientMetadata(t *testing.T) {
	body := `{
		"model": "gpt-6-luna",
		"store": false,
		"prompt_cache_retention": "24h",
		"client_metadata": {
			"x-codex-turn-metadata": "{\"turn_id\":\"turn_1\",\"workspace\":\"/repo\"}",
			"x-codex-installation-id": "inst_123"
		},
		"input": [
			{"type": "message", "role": "user", "content": "Run tool"},
			{"type": "message", "role": "assistant", "phase": "commentary", "content": [{"type": "output_text", "text": "Calling tool"}]},
			{"type": "function_call", "call_id": "call_1", "namespace": "ns_a", "name": "list", "arguments": "{\"limit\":5}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"},
			{"type": "custom_tool_call", "call_id": "call_2", "namespace": "ns_b", "name": "apply_patch", "input": "*** Begin Patch"},
			{"type": "custom_tool_call_output", "call_id": "call_2", "output": "patched"}
		],
		"tools": [
			{
				"type": "namespace",
				"name": "ns_a",
				"description": "Namespace A",
				"tools": [
					{
						"type": "function",
						"name": "list",
						"description": "List items in A",
						"parameters": {"type": "object", "properties": {"limit": {"type": "integer"}}, "required": ["limit"], "additionalProperties": false},
						"strict": true,
						"defer_loading": true
					}
				]
			},
			{
				"type": "namespace",
				"name": "ns_b",
				"description": "Namespace B",
				"tools": [
					{
						"type": "function",
						"name": "list",
						"description": "List items in B",
						"parameters": {"type": "object", "properties": {}}
					},
					{
						"type": "custom",
						"name": "apply_patch",
						"description": "Apply a freeform patch",
						"format": {"type": "grammar", "syntax": "lark", "definition": "start: \"ok\""}
					}
				]
			}
		]
	}`
	request, err := DecodeCreateRequest([]byte(body))
	if err != nil {
		t.Fatalf("DecodeCreateRequest failed: %v", err)
	}
	if request.ClientMetadata["x-codex-installation-id"] != "inst_123" {
		t.Fatalf("client_metadata lost: %#v", request.ClientMetadata)
	}
	if request.PromptCacheRetention != "24h" {
		t.Fatalf("prompt_cache_retention = %q", request.PromptCacheRetention)
	}
	if len(request.Tools) != 2 || request.Tools[0].Type != "namespace" || len(request.Tools[0].Tools) != 1 || request.Tools[0].Tools[0].DeferLoading == nil || !*request.Tools[0].Tools[0].DeferLoading {
		t.Fatalf("unexpected namespace tools decode: %#v", request.Tools)
	}
	if request.Input.Items[1].Phase != "commentary" || request.Input.Items[2].Namespace != "ns_a" || request.Input.Items[4].Namespace != "ns_b" {
		t.Fatalf("unexpected input items decode: %#v", request.Input.Items)
	}

	openAI, _ := ProviderCapabilities("openai")
	openAICaps := ResolveModelCapabilities(openAI, true, true, true, true, false)
	if err := ValidateCapabilities(*request, openAICaps); err != nil {
		t.Fatalf("OpenAI capabilities should allow namespace/custom tools: %v", err)
	}
}

func TestDecodeCreateRequestSupportsCodexAdditionalToolsAndReasoningContext(t *testing.T) {
	body := `{
		"model": "gpt-6-luna",
		"stream": true,
		"store": false,
		"tool_choice": "required",
		"parallel_tool_calls": false,
		"prompt_cache_key": "thinkpixel-wire-probe",
		"include": ["reasoning.encrypted_content"],
		"reasoning": {"effort": "medium", "context": "all_turns"},
		"text": {"verbosity": "low"},
		"client_metadata": {
			"originator": "codex_cli_rs",
			"session_id": "60000000-0000-4000-8000-000000000001",
			"x-codex-turn-metadata": "{}"
		},
		"input": [
			{
				"type": "additional_tools",
				"id": "at_wire_probe",
				"role": "developer",
				"tools": [{
					"type": "namespace",
					"name": "probe",
					"description": "",
					"tools": [
						{
							"type": "custom",
							"name": "echo_text",
							"description": "Accept the test word",
							"format": {"type": "grammar", "syntax": "lark", "definition": "start: \"TPSMOKE\""}
						},
						{
							"type": "function",
							"name": "echo",
							"description": "Accept a string",
							"strict": false,
							"parameters": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}
						}
					]
				}]
			},
			{
				"type": "additional_tools",
				"id": "at_empty",
				"role": "developer",
				"tools": []
			},
			{
				"type": "message",
				"id": "msg_wire_probe",
				"role": "user",
				"content": [{"type": "input_text", "text": "Reply with exactly TPSMOKE."}]
			}
		]
	}`
	request, err := DecodeCreateRequest([]byte(body))
	if err != nil {
		t.Fatalf("DecodeCreateRequest failed: %v", err)
	}
	if request.Reasoning == nil || request.Reasoning.Context != "all_turns" {
		t.Fatalf("reasoning.context lost: %#v", request.Reasoning)
	}
	if len(request.Input.Items) != 3 || request.Input.Items[0].Tools == nil || len(*request.Input.Items[0].Tools) != 1 {
		t.Fatalf("additional_tools decode failed: %#v", request.Input.Items)
	}
	if request.Input.Items[1].Tools == nil || len(*request.Input.Items[1].Tools) != 0 {
		t.Fatalf("empty additional_tools.tools must remain non-nil: %#v", request.Input.Items[1])
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal round-trip failed: %v", err)
	}
	var roundTrip map[string]any
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("unmarshal round-trip failed: %v", err)
	}
	items := roundTrip["input"].([]any)
	firstItem := items[0].(map[string]any)
	firstTool := firstItem["tools"].([]any)[0].(map[string]any)
	if desc, hasDesc := firstTool["description"]; !hasDesc || desc != "" {
		t.Fatalf("empty namespace description was not preserved during marshal: %s", encoded)
	}
	emptyItem := items[1].(map[string]any)
	if _, hasTools := emptyItem["tools"]; !hasTools {
		t.Fatalf("empty additional_tools.tools was omitted during marshal: %s", encoded)
	}
	msgItem := items[2].(map[string]any)
	if _, hasTools := msgItem["tools"]; hasTools {
		t.Fatalf("message item unexpectedly serialized tools: %s", encoded)
	}

	openAI, _ := ProviderCapabilities("openai")
	openAICaps := ResolveModelCapabilities(openAI, true, true, true, true, false)
	if err := ValidateCapabilities(*request, openAICaps); err != nil {
		t.Fatalf("OpenAI capabilities should allow additional_tools + reasoning.context: %v", err)
	}
}

func TestProviderCapabilityMatrix(t *testing.T) {
	openAI, ok := ProviderCapabilities("openai")
	if !ok || openAI.ResponsesTransport != SupportNative || openAI.ReasoningItems != SupportNative {
		t.Fatalf("unexpected OpenAI capabilities: %#v", openAI)
	}
	if openAI.CodeInterpreter != SupportUnavailable {
		t.Fatalf("hosted tools must remain unavailable until Step 24: %#v", openAI)
	}
	bedrock, ok := ProviderCapabilities("bedrock")
	if !ok || bedrock.ResponsesTransport != SupportTranslated || bedrock.FunctionTools != SupportUnavailable {
		t.Fatalf("unexpected Bedrock capabilities: %#v", bedrock)
	}
	if _, ok := ProviderCapabilities("unknown"); ok {
		t.Fatal("unknown provider unexpectedly has capabilities")
	}

	model := ResolveModelCapabilities(openAI, true, true, true, true, true)
	if !model.Responses || !model.Reasoning || !model.FunctionTools || !model.ParallelFunctionCalls || !model.Streaming {
		t.Fatalf("unexpected resolved model capabilities: %#v", model)
	}
	nonStreamingModel := ResolveModelCapabilities(openAI, true, true, true, false, true)
	if nonStreamingModel.Streaming {
		t.Fatal("model catalog flag must be able to disable streaming")
	}
	if model.WebSearch {
		t.Fatal("model catalog flag must not override unavailable provider feature")
	}
}

func TestProviderConformanceRejectsUnqualifiedWorkBeforeExecution(t *testing.T) {
	tests := []struct {
		name, provider, body, param string
		supportsStreaming           bool
	}{
		{"OpenAI model without streaming flag", "openai", `{"model":"test","input":"hello","stream":true}`, "stream", false},
		{"OpenAI hosted web search", "openai", `{"model":"test","input":"hello","tools":[{"type":"web_search"}]}`, "tools[0]", true},
		{"OpenAI hosted web search inside additional_tools", "openai", `{"model":"test","input":[{"type":"additional_tools","id":"at_1","role":"developer","tools":[{"type":"web_search"}]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].tools[0]", true},
		{"Vertex reasoning items", "vertexai", `{"model":"test","input":"hello","reasoning":{"effort":"medium"}}`, "reasoning", true},
		{"Vertex namespace tools", "vertexai", `{"model":"test","input":"hello","tools":[{"type":"namespace","name":"mcp","description":"MCP","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}}]}]}`, "tools[0]", true},
		{"Vertex custom tools", "vertexai", `{"model":"test","input":"hello","tools":[{"type":"custom","name":"apply_patch","format":{"type":"text"}}]}`, "tools[0]", true},
		{"Vertex additional_tools", "vertexai", `{"model":"test","input":[{"type":"additional_tools","id":"at_1","role":"developer","tools":[{"type":"function","name":"echo","parameters":{"type":"object"}}]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].type", true},
		{"Bedrock function tools", "bedrock", `{"model":"test","input":"hello","tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]}`, "tools[0]", true},
		{"Bedrock additional_tools", "bedrock", `{"model":"test","input":[{"type":"additional_tools","id":"at_1","role":"developer","tools":[]},{"type":"message","role":"user","content":"hi"}]}`, "input[0].type", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, err := DecodeCreateRequest([]byte(test.body))
			if err != nil {
				t.Fatal(err)
			}
			provider, ok := ProviderCapabilities(test.provider)
			if !ok {
				t.Fatalf("missing provider %q", test.provider)
			}
			capabilities := ResolveModelCapabilities(provider, true, true, true, test.supportsStreaming, true)
			err = ValidateCapabilities(*request, capabilities)
			var validationError *ValidationError
			if !errors.As(err, &validationError) || validationError.Param != test.param {
				t.Fatalf("ValidateCapabilities() = %v, want rejection for %q", err, test.param)
			}
		})
	}
}

func TestCapabilityValidationRejectsBeforeProviderExecution(t *testing.T) {
	request, err := DecodeCreateRequest([]byte(`{"model":"gpt-5.1","input":"hello","tools":[{"type":"web_search"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	openAI, _ := ProviderCapabilities("openai")
	openAI.ResponsesEnabled = true
	capabilities := ResolveModelCapabilities(openAI, true, true, true, true, true)
	err = ValidateCapabilities(*request, capabilities)
	var validationError *ValidationError
	if !errors.As(err, &validationError) || validationError.Param != "tools[0]" || validationError.Code != "unsupported_tool" {
		t.Fatalf("got %v", err)
	}
}

func stringPointer(value string) *string { return &value }
