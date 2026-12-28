package responses

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
)

const defaultTranslatedMaxContextTokens = 128000

type preparedTranslatedCreate struct {
	responseID      string
	previous        *string
	createdAt       int64
	storedRequest   CreateRequest
	chatPayload     map[string]any
	parallelAllowed bool
	functionsAllow  bool
}

// CreateTranslated executes a non-streaming Responses request against a
// Chat Completions provider (e.g. Vertex AI or AWS Bedrock), assembling
// gateway-managed conversation state and translating items losslessly within
// the provider's declared capability matrix.
func (o *Orchestrator) CreateTranslated(ctx context.Context, request CreateRequest, options CreateOptions) (*Response, int, error) {
	if request.Stream {
		return nil, 0, invalid("stream", "unsupported_parameter", "use CreateTranslatedStream for streaming Responses requests")
	}
	prepared, err := o.prepareTranslatedCreate(ctx, request, options, false)
	if err != nil {
		return nil, 0, err
	}
	responseID := prepared.responseID
	providerResponse, err := options.TranslatedTransport.CreateChatCompletion(ctx, prepared.chatPayload, false)
	if err != nil {
		o.failStreamState(ctx, options.Owner, responseID, "provider_error", "provider request failed")
		return nil, 0, err
	}
	if providerResponse.StatusCode < 200 || providerResponse.StatusCode >= 300 {
		o.failStreamState(ctx, options.Owner, responseID, "provider_error", "provider rejected the request")
		return nil, providerResponse.StatusCode, &UpstreamError{StatusCode: providerResponse.StatusCode, Body: providerResponse.Body}
	}
	result, err := translateChatCompletionResponse(prepared, providerResponse.Body)
	if err != nil {
		o.failStreamState(ctx, options.Owner, responseID, "invalid_provider_response", "provider returned an invalid response")
		return nil, 0, err
	}
	if err := o.persistTerminalResponse(ctx, options.Owner, responseID, result); err != nil {
		return nil, 0, err
	}
	return result, providerResponse.StatusCode, nil
}

// CreateTranslatedStream executes a streaming Responses request against a
// Chat Completions provider, synthesizing gateway-owned Responses SSE lifecycle
// events through SSEWriter and persisting terminal state before emitting the
// terminal event.
func (o *Orchestrator) CreateTranslatedStream(
	ctx context.Context,
	request CreateRequest,
	options CreateOptions,
	openWriter func(statusCode int) (*SSEWriter, error),
) (*StreamSummary, int, error) {
	if openWriter == nil {
		return nil, 0, errors.New("invalid Responses stream writer opener")
	}
	prepared, err := o.prepareTranslatedCreate(ctx, request, options, true)
	if err != nil {
		return nil, 0, err
	}
	responseID := prepared.responseID

	providerResponse, err := options.TranslatedTransport.CreateChatCompletion(ctx, prepared.chatPayload, true)
	if err != nil {
		o.failStreamState(ctx, options.Owner, responseID, "provider_error", "provider request failed")
		return nil, 0, err
	}
	if providerResponse.StatusCode < 200 || providerResponse.StatusCode >= 300 {
		body := providerResponse.Body
		if providerResponse.Stream != nil {
			if len(body) == 0 {
				body, _ = io.ReadAll(io.LimitReader(providerResponse.Stream, 1<<20))
			}
			_ = providerResponse.Stream.Close()
		}
		o.failStreamState(ctx, options.Owner, responseID, "provider_error", "provider rejected the request")
		return nil, providerResponse.StatusCode, &UpstreamError{StatusCode: providerResponse.StatusCode, Body: body}
	}
	if providerResponse.Stream == nil {
		o.failStreamState(ctx, options.Owner, responseID, "invalid_provider_response", "provider returned an empty stream")
		return nil, 0, errors.New("provider Chat Completions response omitted stream")
	}

	sseWriter, err := openWriter(providerResponse.StatusCode)
	if err != nil {
		_ = providerResponse.Stream.Close()
		o.failStreamState(ctx, options.Owner, responseID, "server_error", "failed to initialize response stream")
		return nil, 0, err
	}
	if sseWriter == nil {
		_ = providerResponse.Stream.Close()
		o.failStreamState(ctx, options.Owner, responseID, "server_error", "nil response stream writer")
		return nil, 0, errors.New("nil Responses SSE writer")
	}

	reader := newChatSSEReader(providerResponse.Stream)
	defer reader.Close()

	summary := &StreamSummary{
		ResponseID: responseID,
		StatusCode: providerResponse.StatusCode,
		Status:     StatusInProgress,
	}

	state := &translatedStreamState{
		prepared: prepared,
		writer:   sseWriter,
		summary:  summary,
		ids:      IDGenerator{},
		calls:    make(map[int]*streamedToolCall),
	}

	var (
		sawTerminal    bool
		clientWriteErr bool
		streamErr      error
		errorCode      = "provider_error"
		safeErrorMsg   = "upstream response stream failed"
	)

	inProgress := buildResponseEnvelope(prepared, StatusInProgress, nil, nil, nil)
	if writeErr := state.emit(&ResponseEvent{EventBase: EventBase{Type: EventResponseCreated}, Response: inProgress}); writeErr != nil {
		streamErr = fmt.Errorf("stream write failed: %w", writeErr)
		clientWriteErr = true
	} else if writeErr := state.emit(&ResponseEvent{EventBase: EventBase{Type: EventResponseInProgress}, Response: inProgress}); writeErr != nil {
		streamErr = fmt.Errorf("stream write failed: %w", writeErr)
		clientWriteErr = true
	}

	var (
		sawDone      bool
		finishReason string
		usage        *Usage
	)

	for streamErr == nil {
		data, done, readErr := reader.Read()
		if done {
			sawDone = true
			break
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			streamErr = fmt.Errorf("stream read failed: %w", readErr)
			if ctx.Err() != nil {
				errorCode = "request_cancelled"
				safeErrorMsg = "request cancelled"
			}
			break
		}

		var chunk chatCompletionChunk
		if decodeErr := json.Unmarshal(data, &chunk); decodeErr != nil {
			streamErr = fmt.Errorf("invalid Chat Completions stream chunk: %w", decodeErr)
			errorCode = "invalid_provider_response"
			safeErrorMsg = "provider emitted an invalid stream chunk"
			break
		}
		if chunk.Usage != nil {
			converted := convertChatUsage(chunk.Usage)
			usage = &converted
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.Delta.Content != "" {
			if emitErr := state.appendTextDelta(choice.Delta.Content); emitErr != nil {
				streamErr = emitErr
				clientWriteErr = !isSSEValidationError(emitErr)
				if !clientWriteErr {
					errorCode = "invalid_provider_response"
					safeErrorMsg = "provider emitted invalid stream state"
				}
				break
			}
		}
		if choice.Delta.Refusal != "" {
			if emitErr := state.appendRefusalDelta(choice.Delta.Refusal); emitErr != nil {
				streamErr = emitErr
				clientWriteErr = !isSSEValidationError(emitErr)
				if !clientWriteErr {
					errorCode = "invalid_provider_response"
					safeErrorMsg = "provider emitted invalid stream state"
				}
				break
			}
		}
		if len(choice.Delta.ToolCalls) > 0 {
			for _, tc := range choice.Delta.ToolCalls {
				if emitErr := state.appendToolCallDelta(tc); emitErr != nil {
					streamErr = emitErr
					clientWriteErr = !isSSEValidationError(emitErr)
					if !clientWriteErr {
						errorCode = "invalid_provider_response"
						safeErrorMsg = "provider emitted invalid function call stream"
					}
					break
				}
			}
			if streamErr != nil {
				break
			}
		}
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
	}

	if streamErr == nil {
		if !sawDone && finishReason == "" {
			if ctx.Err() != nil {
				streamErr = ctx.Err()
				errorCode = "request_cancelled"
				safeErrorMsg = "request cancelled"
			} else {
				streamErr = errors.New("provider ended stream before completion")
			}
		}
	}

	if streamErr == nil {
		status, incompleteDetails := mapChatFinishReason(finishReason)
		if closeErr := state.finalizeItems(status); closeErr != nil {
			streamErr = closeErr
			clientWriteErr = !isSSEValidationError(closeErr)
			if !clientWriteErr {
				errorCode = "invalid_provider_response"
				safeErrorMsg = "provider emitted invalid output items"
			}
		} else {
			terminalResp := buildResponseEnvelope(prepared, status, state.outputItems, usage, incompleteDetails)
			if err := validateFunctionCalls(&terminalResp, prepared.parallelAllowed, false); err != nil {
				streamErr = fmt.Errorf("validate provider function calls: %w", err)
				errorCode = "invalid_provider_response"
				safeErrorMsg = "provider emitted invalid function calls"
			} else {
				eventType := EventResponseCompleted
				if status == StatusIncomplete {
					eventType = EventResponseIncomplete
				}
				termEvent := &ResponseEvent{EventBase: EventBase{Type: eventType}, Response: terminalResp}
				if validateErr := sseWriter.Validate(termEvent); validateErr != nil {
					streamErr = validateErr
					errorCode = "invalid_provider_response"
					safeErrorMsg = "provider emitted out-of-order Responses events"
				} else {
					persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamPersistTimeout)
					persistErr := o.persistTerminalResponse(persistCtx, options.Owner, responseID, &terminalResp)
					cancel()
					if persistErr != nil {
						streamErr = fmt.Errorf("persist terminal response: %w", persistErr)
						errorCode = "server_error"
						safeErrorMsg = "failed to persist terminal response state"
					} else {
						summary.Status = terminalResp.Status
						if terminalResp.Usage != nil {
							usageCopy := *terminalResp.Usage
							summary.Usage = &usageCopy
							summary.UsageReported = true
						}
						sawTerminal = true
						if writeErr := state.emit(termEvent); writeErr != nil {
							summary.ErrorText = fmt.Sprintf("stream write failed: %v", writeErr)
							clientWriteErr = true
						} else {
							summary.Completed = terminalResp.Status == StatusCompleted
						}
					}
				}
			}
		}
	}

	if !sawTerminal {
		if streamErr == nil {
			streamErr = errors.New("provider ended stream before terminal event")
		}
		summary.Status = StatusFailed
		summary.ErrorText = streamErr.Error()
		o.failStreamState(ctx, options.Owner, responseID, errorCode, safeErrorMsg)
		if !clientWriteErr && ctx.Err() == nil && !sseWriter.Terminal() {
			_ = state.emit(&ErrorEvent{
				EventBase: EventBase{Type: EventError},
				Code:      errorCode,
				Message:   safeErrorMsg,
			})
		}
	}

	if !summary.UsageReported {
		if !sawTerminal || summary.ErrorText != "" {
			summary.MissingReason = "interrupted"
		} else {
			summary.MissingReason = "provider_missing"
			summary.ErrorText = "provider completed stream without terminal usage; cost is unknown"
		}
	}

	return summary, providerResponse.StatusCode, nil
}

func (o *Orchestrator) prepareTranslatedCreate(ctx context.Context, request CreateRequest, options CreateOptions, stream bool) (*preparedTranslatedCreate, error) {
	if o == nil || o.Store == nil || options.TranslatedTransport == nil || options.Owner == uuid.Nil {
		return nil, errors.New("invalid Responses orchestrator configuration")
	}
	if request.Background {
		return nil, invalid("background", "unsupported_parameter", "background Responses are not enabled until durable background execution is installed")
	}
	if request.Conversation != nil {
		return nil, invalid("conversation", "unsupported_parameter", "conversation state is not supported for translated providers")
	}
	if len(request.Include) > 0 {
		return nil, invalid("include[0]", "unsupported_parameter", "include options are not supported for translated providers")
	}
	caps := options.Capabilities
	if caps.Provider == "" && options.ProviderType != "" {
		caps, _ = ProviderCapabilities(options.ProviderType)
	}
	functionsAllowed := caps.FunctionTools != SupportUnavailable
	if err := validateTranslatedRequestFeatures(request, options.ProviderType, functionsAllowed); err != nil {
		return nil, err
	}

	applyDefaults(&request)
	request.Stream = stream
	publicPrevious := request.PreviousResponseID

	var historyItems []Item
	if publicPrevious != "" {
		records, items, err := o.Store.LoadChain(ctx, options.Owner, publicPrevious)
		if err != nil {
			return nil, err
		}
		if len(records) == 0 {
			return nil, ErrNotFound
		}
		predecessor := records[len(records)-1]
		if predecessor.Status != StatusCompleted && predecessor.Status != StatusIncomplete {
			return nil, ErrNotFound
		}
		historyItems = items
	}
	if err := validateFunctionOutputsFromHistory(historyItems, request.Input.Items); err != nil {
		return nil, err
	}

	maxContext := options.MaxContextTokens
	if maxContext <= 0 {
		maxContext = defaultTranslatedMaxContextTokens
	}
	plan, err := AssembleTranslatedContext(historyItems, request.Input, request.Instructions, maxContext, request.Truncation, false)
	if err != nil {
		return nil, err
	}

	chatPayload, err := buildTranslatedChatPayload(request, options.ProviderModel, options.ProviderType, functionsAllowed, plan.Items, stream)
	if err != nil {
		return nil, err
	}

	storedRequest := request
	storedRequest.Model = options.ProviderModel
	storedRequest.PreviousResponseID = publicPrevious
	storedPayload, err := json.Marshal(storedRequest)
	if err != nil {
		return nil, err
	}
	responseID, err := (IDGenerator{}).NewResponseID()
	if err != nil {
		return nil, err
	}
	stored := request.Store == nil || *request.Store
	var previous *string
	if publicPrevious != "" {
		previous = &publicPrevious
	}
	inputItems, err := persistenceInputItems(responseID, request.Input)
	if err != nil {
		return nil, err
	}
	if err := o.Store.Create(ctx, CreateRecord{
		ID:                 responseID,
		APIKeyID:           options.Owner,
		PreviousResponseID: previous,
		Model:              options.ProviderModel,
		Stored:             stored,
		Request:            storedPayload,
	}, inputItems); err != nil {
		return nil, err
	}
	if err := o.Store.MarkInProgress(ctx, options.Owner, responseID); err != nil {
		return nil, err
	}

	return &preparedTranslatedCreate{
		responseID:      responseID,
		previous:        previous,
		createdAt:       time.Now().Unix(),
		storedRequest:   storedRequest,
		chatPayload:     chatPayload,
		parallelAllowed: request.ParallelToolCalls == nil || *request.ParallelToolCalls,
		functionsAllow:  functionsAllowed,
	}, nil
}

func validateTranslatedRequestFeatures(request CreateRequest, providerType string, functionsAllowed bool) error {
	if request.Text != nil && request.Text.Format != nil {
		switch request.Text.Format.Type {
		case "", "text":
		case "json_object", "json_schema":
			if providerType == "bedrock" {
				return invalid("text.format", "unsupported_parameter", "structured response formats are not supported for Bedrock translated Responses")
			}
		default:
			return invalid("text.format.type", "unsupported_parameter", "unsupported text format %q", request.Text.Format.Type)
		}
	}
	for index, tool := range request.Tools {
		param := fmt.Sprintf("tools[%d]", index)
		switch tool.Type {
		case "namespace":
			return invalid(param, "unsupported_tool", "namespace tools are not supported for translated providers")
		case "custom":
			return invalid(param, "unsupported_tool", "custom tools are not supported for translated providers")
		}
	}
	for index, item := range request.Input.Items {
		param := fmt.Sprintf("input[%d]", index)
		switch item.Type {
		case "", "message":
			if err := validateTranslatedMessageContent(param+".content", item.Content, providerType); err != nil {
				return err
			}
		case "function_call", "function_call_output":
			if !functionsAllowed {
				return invalid(param+".type", "unsupported_item_type", "function items are not supported for the selected translated provider")
			}
			if item.Namespace != "" {
				return invalid(param+".namespace", "unsupported_parameter", "namespaced function items are not supported for translated providers")
			}
		case "custom_tool_call", "custom_tool_call_output":
			return invalid(param+".type", "unsupported_item_type", "custom tool items are not supported for translated providers")
		case "reasoning":
			return invalid(param+".type", "unsupported_item_type", "reasoning input items are not supported for translated providers")
		case "additional_tools":
			return invalid(param+".type", "unsupported_item_type", "additional_tools items are not supported for translated providers")
		}
	}
	return nil
}

func validateTranslatedMessageContent(param string, content json.RawMessage, providerType string) error {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return nil
	}
	var parts []translatedContentPart
	if err := json.Unmarshal(content, &parts); err != nil {
		return invalid(param, "invalid_union", "invalid message content")
	}
	for idx, part := range parts {
		partParam := fmt.Sprintf("%s[%d]", param, idx)
		switch part.Type {
		case "input_text", "output_text", "refusal":
		case "input_image":
			if providerType == "bedrock" || part.ImageURL == "" {
				return invalid(partParam, "unsupported_content_type", "image content is not supported for the selected translated provider")
			}
		case "input_file":
			return invalid(partParam, "unsupported_content_type", "file content is not supported for translated providers")
		default:
			return invalid(partParam+".type", "unsupported_content_type", "unsupported content part type %q", part.Type)
		}
	}
	return nil
}

func validateFunctionOutputsFromHistory(history []Item, current []InputItem) error {
	unresolved := map[string]struct{}{}
	resolved := map[string]struct{}{}
	for _, item := range history {
		if err := applyFunctionItem(item.ItemType, item.CallID, item.Payload, unresolved, resolved, "previous_response_id"); err != nil {
			return err
		}
	}
	for index, item := range current {
		if err := applyFunctionItem(item.Type, callIDPointer(item.CallID), mustMarshal(item), unresolved, resolved, fmt.Sprintf("input[%d].call_id", index)); err != nil {
			return err
		}
	}
	return nil
}

type translatedContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Refusal  string `json:"refusal,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	FileData string `json:"file_data,omitempty"`
}

type translatedItemPayload struct {
	Type      string          `json:"type,omitempty"`
	Role      string          `json:"role,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
}

func buildTranslatedChatPayload(
	request CreateRequest,
	providerModel string,
	providerType string,
	functionsAllowed bool,
	contextItems []ContextItem,
	stream bool,
) (map[string]any, error) {
	messages := make([]any, 0, len(contextItems)+1)
	if len(request.Instructions) > 0 && !bytes.Equal(bytes.TrimSpace(request.Instructions), []byte("null")) {
		var instr string
		if err := json.Unmarshal(request.Instructions, &instr); err != nil {
			return nil, invalid("instructions", "invalid_value", "instructions must be a string")
		}
		if instr != "" {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": instr,
			})
		}
	}

	for _, ctxItem := range contextItems {
		var item translatedItemPayload
		if err := json.Unmarshal(ctxItem.Payload, &item); err != nil {
			return nil, fmt.Errorf("decode context item: %w", err)
		}
		itemType := defaultItemType(item.Type)
		switch itemType {
		case "message":
			content, err := translateMessageContent(item.Content, providerType)
			if err != nil {
				return nil, err
			}
			role := item.Role
			if role == "" {
				role = "user"
			}
			messages = append(messages, map[string]any{
				"role":    role,
				"content": content,
			})
		case "function_call":
			if !functionsAllowed {
				return nil, invalid("input", "unsupported_item_type", "function calls are not supported for the selected translated provider")
			}
			toolCall := map[string]any{
				"id":   item.CallID,
				"type": "function",
				"function": map[string]any{
					"name":      item.Name,
					"arguments": item.Arguments,
				},
			}
			// Merge consecutive function_call items (or an immediately preceding
			// assistant message) into one assistant message with tool_calls.
			if len(messages) > 0 {
				if prev, ok := messages[len(messages)-1].(map[string]any); ok && prev["role"] == "assistant" {
					if existing, ok := prev["tool_calls"].([]any); ok {
						prev["tool_calls"] = append(existing, toolCall)
						continue
					}
					prev["tool_calls"] = []any{toolCall}
					continue
				}
			}
			messages = append(messages, map[string]any{
				"role":       "assistant",
				"content":    nil,
				"tool_calls": []any{toolCall},
			})
		case "function_call_output":
			if !functionsAllowed {
				return nil, invalid("input", "unsupported_item_type", "function call outputs are not supported for the selected translated provider")
			}
			outputStr := formatFunctionOutputString(item.Output)
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": item.CallID,
				"content":      outputStr,
			})
		case "reasoning":
			// Opaque reasoning items are skipped during historical replay without
			// synthesizing hidden chain-of-thought (ADR-0009).
			continue
		default:
			return nil, invalid("input", "unsupported_item_type", "unsupported item type %q in translated context", itemType)
		}
	}

	payload := map[string]any{
		"model":    providerModel,
		"messages": messages,
		"stream":   stream,
	}
	if stream && providerType == "vertexai" {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if request.MaxOutputTokens != nil {
		payload["max_completion_tokens"] = *request.MaxOutputTokens
	}
	if request.Temperature != nil {
		payload["temperature"] = *request.Temperature
	}
	if request.TopP != nil {
		payload["top_p"] = *request.TopP
	}
	if request.Text != nil && request.Text.Format != nil {
		switch request.Text.Format.Type {
		case "json_object":
			payload["response_format"] = map[string]any{"type": "json_object"}
		case "json_schema":
			schemaObj := map[string]any{
				"name":   request.Text.Format.Name,
				"schema": request.Text.Format.Schema,
			}
			if request.Text.Format.Description != "" {
				schemaObj["description"] = request.Text.Format.Description
			}
			if request.Text.Format.Strict != nil {
				schemaObj["strict"] = *request.Text.Format.Strict
			}
			payload["response_format"] = map[string]any{
				"type":        "json_schema",
				"json_schema": schemaObj,
			}
		}
	}
	if functionsAllowed && len(request.Tools) > 0 {
		chatTools, toolChoice, err := translateToolsAndChoice(request.Tools, request.ToolChoice)
		if err != nil {
			return nil, err
		}
		if len(chatTools) > 0 {
			payload["tools"] = chatTools
			if toolChoice != nil {
				payload["tool_choice"] = toolChoice
			}
			if request.ParallelToolCalls != nil {
				payload["parallel_tool_calls"] = *request.ParallelToolCalls
			}
		}
	}
	return payload, nil
}

func translateMessageContent(raw json.RawMessage, providerType string) (any, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var parts []translatedContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, invalid("input", "invalid_union", "message content must be a string or content-part array")
	}
	hasImage := false
	for _, part := range parts {
		if part.Type == "input_image" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		var combined strings.Builder
		for _, part := range parts {
			switch part.Type {
			case "input_text", "output_text":
				combined.WriteString(part.Text)
			case "refusal":
				combined.WriteString(part.Refusal)
			case "input_file":
				return nil, invalid("input", "unsupported_content_type", "file content is not supported for translated providers")
			default:
				return nil, invalid("input", "unsupported_content_type", "unsupported content part type %q", part.Type)
			}
		}
		return combined.String(), nil
	}

	if providerType == "bedrock" {
		return nil, invalid("input", "unsupported_content_type", "image content is not supported for Bedrock translated Responses")
	}
	chatParts := make([]any, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text":
			chatParts = append(chatParts, map[string]any{"type": "text", "text": part.Text})
		case "refusal":
			chatParts = append(chatParts, map[string]any{"type": "text", "text": part.Refusal})
		case "input_image":
			if part.ImageURL == "" {
				return nil, invalid("input", "unsupported_content_type", "input_image requires image_url for translated providers")
			}
			chatParts = append(chatParts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": part.ImageURL},
			})
		default:
			return nil, invalid("input", "unsupported_content_type", "unsupported content part type %q", part.Type)
		}
	}
	return chatParts, nil
}

func formatFunctionOutputString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(trimmed, &str) == nil {
		return str
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, trimmed) == nil {
		return compacted.String()
	}
	return string(trimmed)
}

func translateToolsAndChoice(tools []Tool, rawChoice json.RawMessage) ([]any, any, error) {
	allowedNames := map[string]struct{}{}
	var toolChoice any

	if len(rawChoice) > 0 && !bytes.Equal(bytes.TrimSpace(rawChoice), []byte("null")) {
		var mode string
		if json.Unmarshal(rawChoice, &mode) == nil {
			toolChoice = mode
		} else {
			var obj struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Mode  string `json:"mode"`
				Tools []struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(rawChoice, &obj); err != nil {
				return nil, nil, invalid("tool_choice", "invalid_value", "invalid tool_choice")
			}
			switch obj.Type {
			case "function":
				toolChoice = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": obj.Name},
				}
			case "allowed_tools":
				for _, allowed := range obj.Tools {
					if allowed.Type == "function" && allowed.Name != "" {
						allowedNames[allowed.Name] = struct{}{}
					}
				}
				if obj.Mode != "" {
					toolChoice = obj.Mode
				}
			}
		}
	}

	chatTools := make([]any, 0, len(tools))
	for _, tool := range tools {
		if tool.Type != "function" {
			continue
		}
		if len(allowedNames) > 0 {
			if _, ok := allowedNames[tool.Name]; !ok {
				continue
			}
		}
		fn := map[string]any{
			"name":       tool.Name,
			"parameters": tool.Parameters,
		}
		if tool.Description != nil && *tool.Description != "" {
			fn["description"] = *tool.Description
		}
		if tool.Strict != nil {
			fn["strict"] = *tool.Strict
		}
		chatTools = append(chatTools, map[string]any{
			"type":     "function",
			"function": fn,
		})
	}
	return chatTools, toolChoice, nil
}

type chatCompletionUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type chatCompletionResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string `json:"role"`
			Content   any    `json:"content"`
			Refusal   string `json:"refusal"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *chatCompletionUsage `json:"usage"`
}

type chatCompletionChunk struct {
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role      string          `json:"role"`
			Content   string          `json:"content"`
			Refusal   string          `json:"refusal"`
			ToolCalls []chatToolDelta `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *chatCompletionUsage `json:"usage"`
}

type chatToolDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func convertChatUsage(usage *chatCompletionUsage) Usage {
	total := usage.TotalTokens
	if total == 0 && (usage.PromptTokens > 0 || usage.CompletionTokens > 0) {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	return Usage{
		InputTokens:         usage.PromptTokens,
		InputTokensDetails:  InputTokenDetails{CachedTokens: usage.PromptTokensDetails.CachedTokens},
		OutputTokens:        usage.CompletionTokens,
		OutputTokensDetails: OutputTokenDetails{ReasoningTokens: usage.CompletionTokensDetails.ReasoningTokens},
		TotalTokens:         total,
	}
}

func mapChatFinishReason(finishReason string) (Status, *IncompleteDetails) {
	switch finishReason {
	case "length":
		return StatusIncomplete, &IncompleteDetails{Reason: "max_output_tokens"}
	case "content_filter":
		return StatusIncomplete, &IncompleteDetails{Reason: "content_filter"}
	default:
		return StatusCompleted, nil
	}
}

func buildResponseEnvelope(
	prepared *preparedTranslatedCreate,
	status Status,
	output []OutputItem,
	usage *Usage,
	incomplete *IncompleteDetails,
) Response {
	req := prepared.storedRequest
	metadata := req.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	if output == nil {
		output = []OutputItem{}
	}
	var completedAt *int64
	if status == StatusCompleted {
		now := time.Now().Unix()
		completedAt = &now
	}
	return Response{
		ID:                 prepared.responseID,
		Object:             "response",
		CreatedAt:          prepared.createdAt,
		CompletedAt:        completedAt,
		Status:             status,
		IncompleteDetails:  incomplete,
		Model:              req.Model,
		PreviousResponseID: prepared.previous,
		Instructions:       req.Instructions,
		Output:             output,
		Tools:              req.Tools,
		ToolChoice:         req.ToolChoice,
		ParallelToolCalls:  prepared.parallelAllowed,
		Truncation:         req.Truncation,
		Reasoning:          req.Reasoning,
		Text:               req.Text,
		Usage:              usage,
		Metadata:           metadata,
		Store:              req.Store == nil || *req.Store,
		Background:         false,
		MaxOutputTokens:    req.MaxOutputTokens,
		MaxToolCalls:       req.MaxToolCalls,
	}
}

func translateChatCompletionResponse(prepared *preparedTranslatedCreate, body []byte) (*Response, error) {
	var parsed chatCompletionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode Chat Completions response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("Chat Completions response contained no choices")
	}
	choice := parsed.Choices[0]
	status, incomplete := mapChatFinishReason(choice.FinishReason)
	ids := IDGenerator{}
	output := make([]OutputItem, 0, 1+len(choice.Message.ToolCalls))

	text := extractChatMessageText(choice.Message.Content)
	refusal := choice.Message.Refusal
	if text != "" || refusal != "" || len(choice.Message.ToolCalls) == 0 {
		itemID, err := ids.NewItemID()
		if err != nil {
			return nil, err
		}
		var content []OutputContent
		if text != "" || refusal == "" {
			content = append(content, OutputContent{Type: "output_text", Text: text})
		}
		if refusal != "" {
			content = append(content, OutputContent{Type: "refusal", Refusal: refusal})
		}
		output = append(output, OutputItem{
			Type:    "message",
			ID:      itemID,
			Status:  status,
			Role:    "assistant",
			Content: content,
		})
	}

	if len(choice.Message.ToolCalls) > 0 {
		if !prepared.functionsAllow {
			return nil, errors.New("provider returned tool_calls for route without function tool support")
		}
		for _, tc := range choice.Message.ToolCalls {
			itemID, err := ids.NewItemID()
			if err != nil {
				return nil, err
			}
			callID := tc.ID
			if callID == "" {
				callID, err = ids.NewCallID()
				if err != nil {
					return nil, err
				}
			}
			args := tc.Function.Arguments
			if args == "" {
				args = "{}"
			}
			output = append(output, OutputItem{
				Type:      "function_call",
				ID:        itemID,
				Status:    StatusCompleted,
				CallID:    callID,
				Name:      tc.Function.Name,
				Arguments: args,
			})
		}
	}

	var usage *Usage
	if parsed.Usage != nil {
		converted := convertChatUsage(parsed.Usage)
		usage = &converted
	}
	result := buildResponseEnvelope(prepared, status, output, usage, incomplete)
	if err := validateFunctionCalls(&result, prepared.parallelAllowed, false); err != nil {
		return nil, fmt.Errorf("validate provider function calls: %w", err)
	}
	return &result, nil
}

func extractChatMessageText(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		var builder strings.Builder
		for _, rawPart := range typed {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok {
				builder.WriteString(text)
			}
		}
		return builder.String()
	default:
		return ""
	}
}

type chatSSEReader struct {
	scanner *bufio.Scanner
	closer  io.Closer
}

func newChatSSEReader(r io.ReadCloser) *chatSSEReader {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return &chatSSEReader{scanner: scanner, closer: r}
}

func (r *chatSSEReader) Read() ([]byte, bool, error) {
	var data []byte
	for r.scanner.Scan() {
		line := bytes.TrimSuffix(r.scanner.Bytes(), []byte{'\r'})
		if len(line) == 0 {
			if len(data) == 0 {
				continue
			}
			break
		}
		if line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			field := bytes.TrimPrefix(line, []byte("data:"))
			if len(field) > 0 && field[0] == ' ' {
				field = field[1:]
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, field...)
		}
	}
	if err := r.scanner.Err(); err != nil {
		return nil, false, err
	}
	if len(data) == 0 {
		return nil, false, io.EOF
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return nil, true, nil
	}
	return data, false, nil
}

func (r *chatSSEReader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

type streamedToolCall struct {
	outputIndex int
	itemID      string
	callID      string
	name        string
	arguments   strings.Builder
}

type translatedStreamState struct {
	prepared *preparedTranslatedCreate
	writer   *SSEWriter
	summary  *StreamSummary
	ids      IDGenerator

	nextOutputIndex int
	outputItems     []OutputItem

	msgOpen          bool
	msgClosed        bool
	msgItemID        string
	msgOutputIndex   int
	nextContentIndex int

	textOpen  bool
	textIndex int
	textBuf   strings.Builder

	refusalOpen  bool
	refusalIndex int
	refusalBuf   strings.Builder

	calls     map[int]*streamedToolCall
	callOrder []int
}

func (s *translatedStreamState) emit(event StreamEvent) error {
	if err := s.writer.WriteEvent(event); err != nil {
		return err
	}
	s.summary.EventCount++
	return nil
}

func (s *translatedStreamState) ensureMessageOpen() error {
	if s.msgOpen && !s.msgClosed {
		return nil
	}
	itemID, err := s.ids.NewItemID()
	if err != nil {
		return err
	}
	s.msgItemID = itemID
	s.msgOutputIndex = s.nextOutputIndex
	s.nextOutputIndex++
	s.msgOpen = true
	s.msgClosed = false
	s.nextContentIndex = 0
	s.textOpen = false
	s.textBuf.Reset()
	s.refusalOpen = false
	s.refusalBuf.Reset()
	return s.emit(&OutputItemEvent{
		EventBase:   EventBase{Type: EventOutputItemAdded},
		OutputIndex: s.msgOutputIndex,
		Item: OutputItem{
			Type:    "message",
			ID:      s.msgItemID,
			Status:  StatusInProgress,
			Role:    "assistant",
			Content: []OutputContent{},
		},
	})
}

func (s *translatedStreamState) appendTextDelta(delta string) error {
	if err := s.ensureMessageOpen(); err != nil {
		return err
	}
	if !s.textOpen {
		s.textIndex = s.nextContentIndex
		s.nextContentIndex++
		s.textOpen = true
		if err := s.emit(&ContentPartEvent{
			EventBase:    EventBase{Type: EventContentPartAdded},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.textIndex,
			Part:         OutputContent{Type: "output_text", Text: ""},
		}); err != nil {
			return err
		}
	}
	s.textBuf.WriteString(delta)
	return s.emit(&TextDeltaEvent{
		EventBase:    EventBase{Type: EventOutputTextDelta},
		ItemID:       s.msgItemID,
		OutputIndex:  s.msgOutputIndex,
		ContentIndex: s.textIndex,
		Delta:        delta,
	})
}

func (s *translatedStreamState) appendRefusalDelta(delta string) error {
	if err := s.ensureMessageOpen(); err != nil {
		return err
	}
	if !s.refusalOpen {
		s.refusalIndex = s.nextContentIndex
		s.nextContentIndex++
		s.refusalOpen = true
		if err := s.emit(&ContentPartEvent{
			EventBase:    EventBase{Type: EventContentPartAdded},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.refusalIndex,
			Part:         OutputContent{Type: "refusal", Refusal: ""},
		}); err != nil {
			return err
		}
	}
	s.refusalBuf.WriteString(delta)
	return s.emit(&TextDeltaEvent{
		EventBase:    EventBase{Type: EventRefusalDelta},
		ItemID:       s.msgItemID,
		OutputIndex:  s.msgOutputIndex,
		ContentIndex: s.refusalIndex,
		Delta:        delta,
	})
}

func (s *translatedStreamState) closeMessageIfOpen(itemStatus Status) error {
	if !s.msgOpen || s.msgClosed {
		return nil
	}
	var content []OutputContent
	if s.textOpen {
		finalText := s.textBuf.String()
		if err := s.emit(&TextDoneEvent{
			EventBase:    EventBase{Type: EventOutputTextDone},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.textIndex,
			Text:         finalText,
		}); err != nil {
			return err
		}
		part := OutputContent{Type: "output_text", Text: finalText}
		if err := s.emit(&ContentPartEvent{
			EventBase:    EventBase{Type: EventContentPartDone},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.textIndex,
			Part:         part,
		}); err != nil {
			return err
		}
		content = append(content, part)
	}
	if s.refusalOpen {
		finalRefusal := s.refusalBuf.String()
		if err := s.emit(&TextDoneEvent{
			EventBase:    EventBase{Type: EventRefusalDone},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.refusalIndex,
			Refusal:      finalRefusal,
		}); err != nil {
			return err
		}
		part := OutputContent{Type: "refusal", Refusal: finalRefusal}
		if err := s.emit(&ContentPartEvent{
			EventBase:    EventBase{Type: EventContentPartDone},
			ItemID:       s.msgItemID,
			OutputIndex:  s.msgOutputIndex,
			ContentIndex: s.refusalIndex,
			Part:         part,
		}); err != nil {
			return err
		}
		content = append(content, part)
	}
	item := OutputItem{
		Type:    "message",
		ID:      s.msgItemID,
		Status:  itemStatus,
		Role:    "assistant",
		Content: content,
	}
	if err := s.emit(&OutputItemEvent{
		EventBase:   EventBase{Type: EventOutputItemDone},
		OutputIndex: s.msgOutputIndex,
		Item:        item,
	}); err != nil {
		return err
	}
	s.outputItems = append(s.outputItems, item)
	s.msgClosed = true
	return nil
}

func (s *translatedStreamState) appendToolCallDelta(tc chatToolDelta) error {
	if !s.prepared.functionsAllow {
		return errors.New("provider emitted tool_calls for route without function tool support")
	}
	if err := s.closeMessageIfOpen(StatusCompleted); err != nil {
		return err
	}
	call, exists := s.calls[tc.Index]
	if !exists {
		if !s.prepared.parallelAllowed && len(s.callOrder) >= 1 {
			return fmt.Errorf("provider returned %d calls with parallel_tool_calls=false", len(s.callOrder)+1)
		}
		itemID, err := s.ids.NewItemID()
		if err != nil {
			return err
		}
		callID := tc.ID
		if callID == "" {
			callID, err = s.ids.NewCallID()
			if err != nil {
				return err
			}
		}
		call = &streamedToolCall{
			outputIndex: s.nextOutputIndex,
			itemID:      itemID,
			callID:      callID,
			name:        tc.Function.Name,
		}
		s.nextOutputIndex++
		s.calls[tc.Index] = call
		s.callOrder = append(s.callOrder, tc.Index)
		if err := s.emit(&OutputItemEvent{
			EventBase:   EventBase{Type: EventOutputItemAdded},
			OutputIndex: call.outputIndex,
			Item: OutputItem{
				Type:      "function_call",
				ID:        call.itemID,
				Status:    StatusInProgress,
				CallID:    call.callID,
				Name:      call.name,
				Arguments: "",
			},
		}); err != nil {
			return err
		}
	} else {
		if tc.ID != "" && call.callID == "" {
			call.callID = tc.ID
		}
		if tc.Function.Name != "" {
			call.name += tc.Function.Name
		}
	}
	if tc.Function.Arguments != "" {
		call.arguments.WriteString(tc.Function.Arguments)
		if err := s.emit(&FunctionArgumentsEvent{
			EventBase:   EventBase{Type: EventFunctionCallArgumentsDelta},
			ItemID:      call.itemID,
			OutputIndex: call.outputIndex,
			Delta:       tc.Function.Arguments,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *translatedStreamState) finalizeItems(itemStatus Status) error {
	if err := s.closeMessageIfOpen(itemStatus); err != nil {
		return err
	}
	seenCallIDs := make(map[string]struct{}, len(s.callOrder))
	for _, idx := range s.callOrder {
		call := s.calls[idx]
		args := call.arguments.String()
		if args == "" {
			args = "{}"
		}
		if call.callID == "" || !functionNamePattern.MatchString(call.name) || !json.Valid([]byte(args)) {
			return fmt.Errorf("function_call at output index %d is malformed", call.outputIndex)
		}
		if _, duplicate := seenCallIDs[call.callID]; duplicate {
			return fmt.Errorf("duplicate provider call_id %q", call.callID)
		}
		seenCallIDs[call.callID] = struct{}{}

		if err := s.emit(&FunctionArgumentsEvent{
			EventBase:   EventBase{Type: EventFunctionCallArgumentsDone},
			ItemID:      call.itemID,
			OutputIndex: call.outputIndex,
			Arguments:   args,
		}); err != nil {
			return err
		}
		item := OutputItem{
			Type:      "function_call",
			ID:        call.itemID,
			Status:    StatusCompleted,
			CallID:    call.callID,
			Name:      call.name,
			Arguments: args,
		}
		if err := s.emit(&OutputItemEvent{
			EventBase:   EventBase{Type: EventOutputItemDone},
			OutputIndex: call.outputIndex,
			Item:        item,
		}); err != nil {
			return err
		}
		s.outputItems = append(s.outputItems, item)
	}
	return nil
}
