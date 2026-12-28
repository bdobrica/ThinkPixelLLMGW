package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/google/uuid"
)

// NativeTransport is the Responses-specific provider boundary. It deliberately
// does not share Chat Completions request or response types.
type NativeTransport interface {
	CreateResponse(context.Context, []byte, bool) (*TransportResponse, error)
}

type TransportResponse struct {
	StatusCode int
	Body       []byte
	Stream     io.ReadCloser
}

type StateStore interface {
	Create(context.Context, CreateRecord, []Item) error
	Get(context.Context, uuid.UUID, string) (*Record, error)
	GetItems(context.Context, uuid.UUID, string) ([]Item, error)
	Delete(context.Context, uuid.UUID, string) error
	LoadChain(context.Context, uuid.UUID, string) ([]Record, []Item, error)
	MarkInProgress(context.Context, uuid.UUID, string) error
	SetProviderCorrelationID(context.Context, uuid.UUID, string, string) error
	Complete(context.Context, uuid.UUID, string, TerminalUpdate) error
	EncryptOpaquePayload([]byte) (*string, error)
	DecryptOpaquePayload(string) ([]byte, error)
}

type Orchestrator struct {
	Store StateStore
}

// TranslatedTransport is the Chat Completions provider boundary used by
// translated Responses routes (e.g. Vertex AI and AWS Bedrock).
type TranslatedTransport interface {
	CreateChatCompletion(ctx context.Context, payload map[string]any, stream bool) (*TransportResponse, error)
}

type CreateOptions struct {
	Owner               uuid.UUID
	ProviderModel       string
	ProviderType        string
	Capabilities        Capabilities
	MaxContextTokens    int
	Transport           NativeTransport
	TranslatedTransport TranslatedTransport
}

// Retrieve reconstructs the public response from tenant-scoped durable state.
// Provider correlation IDs and input items never cross this boundary.
func (o *Orchestrator) Retrieve(ctx context.Context, owner uuid.UUID, id string) (*Response, error) {
	if o == nil || o.Store == nil || owner == uuid.Nil || id == "" {
		return nil, errors.New("invalid Responses retrieval configuration")
	}
	record, err := o.Store.Get(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	items, err := o.Store.GetItems(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	var request CreateRequest
	if err := json.Unmarshal(record.Request, &request); err != nil {
		return nil, fmt.Errorf("decode stored response request: %w", err)
	}
	applyDefaults(&request)
	result := &Response{
		ID: id, Object: "response", CreatedAt: record.CreatedAt.Unix(), Status: record.Status,
		Model: record.Model, Instructions: request.Instructions, Tools: request.Tools,
		ToolChoice: request.ToolChoice, ParallelToolCalls: *request.ParallelToolCalls,
		Truncation: request.Truncation, Reasoning: request.Reasoning, Text: request.Text,
		Metadata: request.Metadata, Store: record.Stored, Background: request.Background,
		MaxOutputTokens: request.MaxOutputTokens, MaxToolCalls: request.MaxToolCalls,
	}
	if result.Metadata == nil {
		result.Metadata = map[string]string{}
	}
	if record.PreviousResponseID != nil {
		previous := *record.PreviousResponseID
		result.PreviousResponseID = &previous
	}
	if record.Status == StatusCompleted && record.CompletedAt != nil {
		completed := record.CompletedAt.Unix()
		result.CompletedAt = &completed
	}
	if len(record.Usage) > 0 {
		if err := json.Unmarshal(record.Usage, &result.Usage); err != nil {
			return nil, fmt.Errorf("decode stored response usage: %w", err)
		}
	}
	if len(record.Error) > 0 {
		if err := json.Unmarshal(record.Error, &result.Error); err != nil {
			return nil, fmt.Errorf("decode stored response error: %w", err)
		}
	}
	if len(record.IncompleteDetails) > 0 {
		if err := json.Unmarshal(record.IncompleteDetails, &result.IncompleteDetails); err != nil {
			return nil, fmt.Errorf("decode stored response incomplete details: %w", err)
		}
	}
	result.Output = make([]OutputItem, 0)
	for _, item := range items {
		if item.Direction != "output" {
			continue
		}
		var output OutputItem
		if err := json.Unmarshal(item.Payload, &output); err != nil {
			return nil, fmt.Errorf("decode stored response item: %w", err)
		}
		if item.EncryptedPayload != nil && includes(request.Include, IncludeEncryptedReasoning) {
			plaintext, err := o.Store.DecryptOpaquePayload(*item.EncryptedPayload)
			if err != nil {
				return nil, err
			}
			output.EncryptedContent = string(plaintext)
		}
		result.Output = append(result.Output, output)
	}
	return result, nil
}

func includes(values []Include, target Include) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (o *Orchestrator) Delete(ctx context.Context, owner uuid.UUID, id string) (*DeletedResponse, error) {
	if o == nil || o.Store == nil || owner == uuid.Nil || id == "" {
		return nil, errors.New("invalid Responses deletion configuration")
	}
	if err := o.Store.Delete(ctx, owner, id); err != nil {
		return nil, err
	}
	return &DeletedResponse{ID: id, Object: "response.deleted", Deleted: true}, nil
}

type preparedNativeCreate struct {
	responseID      string
	previous        *string
	providerPayload []byte
	parallelAllowed bool
}

func (o *Orchestrator) prepareNativeCreate(ctx context.Context, request CreateRequest, options CreateOptions, stream bool) (*preparedNativeCreate, error) {
	if o == nil || o.Store == nil || options.Transport == nil || options.Owner == uuid.Nil {
		return nil, errors.New("invalid Responses orchestrator configuration")
	}
	if request.Background {
		return nil, invalid("background", "unsupported_parameter", "background Responses are not enabled until durable background execution is installed")
	}
	applyDefaults(&request)
	request.Stream = stream
	publicPrevious := request.PreviousResponseID
	if publicPrevious != "" {
		predecessor, err := o.Store.Get(ctx, options.Owner, publicPrevious)
		if err != nil {
			return nil, err
		}
		if predecessor.ProviderCorrelationID == nil || *predecessor.ProviderCorrelationID == "" {
			return nil, invalid("previous_response_id", "invalid_value", "previous response cannot be continued on the selected provider")
		}
		request.PreviousResponseID = *predecessor.ProviderCorrelationID
	}
	if err := o.validateFunctionOutputs(ctx, options.Owner, publicPrevious, request.Input.Items); err != nil {
		return nil, err
	}
	request.Model = options.ProviderModel
	providerPayload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal provider Responses request: %w", err)
	}
	storedRequest := request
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
	if err := encryptReasoningItems(o.Store, inputItems); err != nil {
		return nil, err
	}
	if err := o.Store.Create(ctx, CreateRecord{ID: responseID, APIKeyID: options.Owner, PreviousResponseID: previous,
		Model: options.ProviderModel, Stored: stored, Request: storedPayload}, inputItems); err != nil {
		return nil, err
	}
	if err := o.Store.MarkInProgress(ctx, options.Owner, responseID); err != nil {
		return nil, err
	}
	return &preparedNativeCreate{
		responseID:      responseID,
		previous:        previous,
		providerPayload: providerPayload,
		parallelAllowed: request.ParallelToolCalls == nil || *request.ParallelToolCalls,
	}, nil
}

// CreateNative creates a gateway-owned response envelope while delegating
// model state to a native Responses provider. Public gateway IDs never expose
// or accept an upstream response ID.
func (o *Orchestrator) CreateNative(ctx context.Context, request CreateRequest, options CreateOptions) (*Response, int, error) {
	if request.Stream {
		return nil, 0, invalid("stream", "unsupported_parameter", "use CreateNativeStream for streaming Responses requests")
	}
	prepared, err := o.prepareNativeCreate(ctx, request, options, false)
	if err != nil {
		return nil, 0, err
	}
	responseID, previous := prepared.responseID, prepared.previous
	providerResponse, err := options.Transport.CreateResponse(ctx, prepared.providerPayload, false)
	if err != nil {
		failure := json.RawMessage(`{"code":"provider_error","message":"provider request failed"}`)
		_ = o.Store.Complete(ctx, options.Owner, responseID, TerminalUpdate{Status: StatusFailed, Error: failure})
		return nil, 0, err
	}
	if providerResponse.StatusCode < 200 || providerResponse.StatusCode >= 300 {
		failure := json.RawMessage(`{"code":"provider_error","message":"provider rejected the request"}`)
		_ = o.Store.Complete(ctx, options.Owner, responseID, TerminalUpdate{Status: StatusFailed, Error: failure})
		return nil, providerResponse.StatusCode, &UpstreamError{StatusCode: providerResponse.StatusCode, Body: providerResponse.Body}
	}
	var result Response
	if err := json.Unmarshal(providerResponse.Body, &result); err != nil {
		failure := json.RawMessage(`{"code":"invalid_provider_response","message":"provider returned an invalid response"}`)
		_ = o.Store.Complete(ctx, options.Owner, responseID, TerminalUpdate{Status: StatusFailed, Error: failure})
		return nil, 0, fmt.Errorf("decode provider Responses response: %w", err)
	}
	upstreamID := result.ID
	if upstreamID == "" {
		failure := json.RawMessage(`{"code":"invalid_provider_response","message":"provider response omitted id"}`)
		_ = o.Store.Complete(ctx, options.Owner, responseID, TerminalUpdate{Status: StatusFailed, Error: failure})
		return nil, 0, errors.New("provider Responses response omitted id")
	}
	if err := normalizeFunctionCalls(&result, prepared.parallelAllowed); err != nil {
		failure := json.RawMessage(`{"code":"invalid_provider_response","message":"provider returned invalid function calls"}`)
		_ = o.Store.Complete(ctx, options.Owner, responseID, TerminalUpdate{Status: StatusFailed, Error: failure})
		return nil, 0, fmt.Errorf("validate provider function calls: %w", err)
	}
	if err := o.Store.SetProviderCorrelationID(ctx, options.Owner, responseID, upstreamID); err != nil {
		return nil, 0, err
	}
	result.ID = responseID
	result.PreviousResponseID = previous
	if err := o.persistTerminalResponse(ctx, options.Owner, responseID, &result); err != nil {
		return nil, 0, err
	}
	return &result, providerResponse.StatusCode, nil
}

func (o *Orchestrator) persistTerminalResponse(ctx context.Context, owner uuid.UUID, responseID string, result *Response) error {
	outputItems, err := persistenceOutputItems(responseID, result.Output)
	if err != nil {
		return err
	}
	if err := encryptReasoningItems(o.Store, outputItems); err != nil {
		return err
	}
	usage, _ := json.Marshal(result.Usage)
	failure, _ := json.Marshal(result.Error)
	incomplete, _ := json.Marshal(result.IncompleteDetails)
	return o.Store.Complete(ctx, owner, responseID, TerminalUpdate{
		Status:            result.Status,
		Items:             outputItems,
		Usage:             nullableJSON(result.Usage, usage),
		Error:             nullableJSON(result.Error, failure),
		IncompleteDetails: nullableJSON(result.IncompleteDetails, incomplete),
	})
}

type UpstreamError struct {
	StatusCode int
	Body       []byte
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream Responses request failed with status %d", e.StatusCode)
}

func applyDefaults(request *CreateRequest) {
	if request.Truncation == "" {
		request.Truncation = TruncationDisabled
	}
	if request.Store == nil {
		value := true
		request.Store = &value
	}
	if request.ParallelToolCalls == nil {
		value := true
		request.ParallelToolCalls = &value
	}
	if request.Tools == nil {
		request.Tools = []Tool{}
	}
	if len(request.ToolChoice) == 0 {
		request.ToolChoice = json.RawMessage(`"auto"`)
	}
}

func persistenceInputItems(responseID string, input Input) ([]Item, error) {
	if input.String != nil {
		payload, _ := json.Marshal(InputItem{Type: "message", Role: "user", Content: json.RawMessage(mustJSON(*input.String))})
		id, err := (IDGenerator{}).NewItemID()
		if err != nil {
			return nil, err
		}
		return []Item{{ResponseID: responseID, Ordinal: 0, Direction: "input", ItemID: id, ItemType: "message", TokenCount: EstimateTokens(payload), Payload: payload}}, nil
	}
	items := make([]Item, 0, len(input.Items))
	for ordinal, inputItem := range input.Items {
		payload, err := json.Marshal(inputItem)
		if err != nil {
			return nil, err
		}
		id := inputItem.ID
		if id == "" {
			id, err = (IDGenerator{}).NewItemID()
			if err != nil {
				return nil, err
			}
		}
		var callID *string
		if inputItem.CallID != "" {
			value := inputItem.CallID
			callID = &value
		}
		items = append(items, Item{ResponseID: responseID, Ordinal: ordinal, Direction: "input", ItemID: id,
			ItemType: defaultItemType(inputItem.Type), Status: string(inputItem.Status), CallID: callID,
			TokenCount: EstimateTokens(payload), Payload: payload})
	}
	return items, nil
}

func persistenceOutputItems(responseID string, output []OutputItem) ([]Item, error) {
	items := make([]Item, 0, len(output))
	for ordinal, outputItem := range output {
		payload, err := json.Marshal(outputItem)
		if err != nil {
			return nil, err
		}
		var callID *string
		if outputItem.CallID != "" {
			value := outputItem.CallID
			callID = &value
		}
		items = append(items, Item{ResponseID: responseID, Ordinal: ordinal, Direction: "output", ItemID: outputItem.ID,
			ItemType: outputItem.Type, Status: string(outputItem.Status), CallID: callID,
			TokenCount: EstimateTokens(payload), Payload: payload})
	}
	return items, nil
}

func encryptReasoningItems(store StateStore, items []Item) error {
	for i := range items {
		if items[i].ItemType != "reasoning" {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal(items[i].Payload, &value); err != nil {
			return err
		}
		encrypted, _ := value["encrypted_content"].(string)
		if encrypted == "" {
			continue
		}
		delete(value, "encrypted_content")
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		sealed, err := store.EncryptOpaquePayload([]byte(encrypted))
		if err != nil {
			return err
		}
		items[i].Payload, items[i].EncryptedPayload = payload, sealed
	}
	return nil
}

func defaultItemType(value string) string {
	if value == "" {
		return "message"
	}
	return value
}
func mustJSON(value string) []byte { encoded, _ := json.Marshal(value); return encoded }
func nullableJSON(_ any, encoded []byte) json.RawMessage {
	if string(encoded) == "null" {
		return nil
	}
	return encoded
}

// EstimateTokens is a conservative fallback for providers without a model
// tokenizer. It intentionally rounds UTF-8 bytes up at three bytes per token.
func EstimateTokens(payload []byte) int {
	if len(payload) == 0 {
		return 0
	}
	characters := utf8.RuneCount(payload)
	bytesEstimate := (len(payload) + 2) / 3
	if characters > bytesEstimate {
		return characters
	}
	return bytesEstimate
}
