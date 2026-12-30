package responses

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
)

const streamPersistTimeout = 5 * time.Second

// StreamSummary reports the outcome of a Responses SSE stream for logging,
// billing, usage persistence, and metrics accounting.
type StreamSummary struct {
	ResponseID    string
	StatusCode    int
	Status        Status
	Usage         *Usage
	UsageReported bool
	Completed     bool
	EventCount    int
	ErrorText     string
	MissingReason string
}

type sseFrame struct {
	Event string
	Data  []byte
}

// upstreamSSEReader reads complete named SSE frames from a native Responses
// provider regardless of network read boundaries.
type upstreamSSEReader struct {
	scanner *bufio.Scanner
	closer  io.Closer
}

func newUpstreamSSEReader(r io.ReadCloser) *upstreamSSEReader {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return &upstreamSSEReader{scanner: scanner, closer: r}
}

func (r *upstreamSSEReader) Read() (*sseFrame, error) {
	var eventName string
	var data []byte
	for r.scanner.Scan() {
		line := bytes.TrimSuffix(r.scanner.Bytes(), []byte{'\r'})
		if len(line) == 0 {
			if len(data) == 0 {
				eventName = ""
				continue
			}
			break
		}
		if line[0] == ':' {
			continue
		}
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			field := bytes.TrimPrefix(line, []byte("event:"))
			if len(field) > 0 && field[0] == ' ' {
				field = field[1:]
			}
			eventName = string(field)
		case bytes.HasPrefix(line, []byte("data:")):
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
		return nil, err
	}
	if len(data) == 0 {
		return nil, io.EOF
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return nil, errors.New("unexpected Chat Completions [DONE] marker in Responses stream")
	}
	return &sseFrame{Event: eventName, Data: data}, nil
}

func (r *upstreamSSEReader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

// CreateNativeStream executes a streaming native Responses request, translating
// upstream frames through the gateway SSE state machine while keeping all
// public response and item IDs gateway-owned.
//
// openWriter is invoked only after validation succeeds and the upstream
// provider returns a 2xx streaming response. Once openWriter succeeds,
// CreateNativeStream returns a non-nil StreamSummary and nil error so the
// caller knows SSE headers have been committed.
func (o *Orchestrator) CreateNativeStream(
	ctx context.Context,
	request CreateRequest,
	options CreateOptions,
	openWriter func(statusCode int) (*SSEWriter, error),
) (*StreamSummary, int, error) {
	if openWriter == nil {
		return nil, 0, errors.New("invalid Responses stream writer opener")
	}
	prepared, err := o.prepareNativeCreate(ctx, request, options, true)
	if err != nil {
		return nil, 0, err
	}
	responseID, previous := prepared.responseID, prepared.previous

	providerResponse, err := options.Transport.CreateResponse(ctx, prepared.providerPayload, true)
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
		return nil, 0, errors.New("provider Responses response omitted stream")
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

	reader := newUpstreamSSEReader(providerResponse.Stream)
	defer reader.Close()

	rewriter := &nativeStreamRewriter{
		responseID:      responseID,
		previous:        previous,
		parallelAllowed: prepared.parallelAllowed,
		seenCallIDs:     make(map[string]struct{}),
		itemIDs:         make(map[string]string),
		ids:             IDGenerator{},
	}

	summary := &StreamSummary{
		ResponseID: responseID,
		StatusCode: providerResponse.StatusCode,
		Status:     StatusInProgress,
	}

	var (
		sawTerminal    bool
		clientWriteErr bool
		streamErr      error
		errorCode      = "provider_error"
		safeErrorMsg   = "upstream response stream failed"
	)

	for {
		frame, readErr := reader.Read()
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

		event, decodeErr := DecodeStreamEvent(frame.Data)
		if decodeErr != nil {
			streamErr = decodeErr
			errorCode = "invalid_provider_response"
			safeErrorMsg = "provider emitted an invalid Responses event"
			break
		}
		if frame.Event != "" && frame.Event != string(event.EventType()) {
			streamErr = fmt.Errorf("SSE event header %q does not match payload type %q", frame.Event, event.EventType())
			errorCode = "invalid_provider_response"
			safeErrorMsg = "provider emitted a mismatched Responses event"
			break
		}

		if rewriteErr := rewriter.rewriteEvent(ctx, o.Store, options.Owner, event); rewriteErr != nil {
			streamErr = rewriteErr
			errorCode = "invalid_provider_response"
			safeErrorMsg = "provider emitted invalid Responses stream state"
			break
		}

		// Validate before persisting terminal state so out-of-order provider
		// frames cannot commit a completed state, and persist before emitting
		// the terminal frame so follow-up requests observe committed state.
		if respEvent, ok := event.(*ResponseEvent); ok && isTerminalEvent(respEvent.Type) {
			if validateErr := sseWriter.Validate(event); validateErr != nil {
				streamErr = validateErr
				errorCode = "invalid_provider_response"
				safeErrorMsg = "provider emitted out-of-order Responses events"
				break
			}
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamPersistTimeout)
			persistErr := o.persistTerminalResponse(persistCtx, options.Owner, responseID, &respEvent.Response)
			cancel()
			if persistErr != nil {
				streamErr = fmt.Errorf("persist terminal response: %w", persistErr)
				errorCode = "server_error"
				safeErrorMsg = "failed to persist terminal response state"
				break
			}
			summary.Status = respEvent.Response.Status
			if respEvent.Response.Usage != nil {
				usageCopy := *respEvent.Response.Usage
				summary.Usage = &usageCopy
				summary.UsageReported = true
			}
			sawTerminal = true
			if writeErr := sseWriter.WriteEvent(event); writeErr != nil {
				summary.ErrorText = fmt.Sprintf("stream write failed: %v", writeErr)
				clientWriteErr = true
				break
			}
			summary.EventCount++
			summary.Completed = respEvent.Response.Status == StatusCompleted
			break
		}

		if errEvent, ok := event.(*ErrorEvent); ok {
			if validateErr := sseWriter.Validate(event); validateErr != nil {
				streamErr = validateErr
				errorCode = "invalid_provider_response"
				safeErrorMsg = "provider emitted out-of-order Responses events"
				break
			}
			o.failStreamState(ctx, options.Owner, responseID, errEvent.Code, errEvent.Message)
			summary.Status = StatusFailed
			summary.ErrorText = errEvent.Message
			sawTerminal = true
			if writeErr := sseWriter.WriteEvent(event); writeErr != nil {
				summary.ErrorText = fmt.Sprintf("stream write failed: %v", writeErr)
				clientWriteErr = true
				break
			}
			summary.EventCount++
			break
		}

		if writeErr := sseWriter.WriteEvent(event); writeErr != nil {
			streamErr = fmt.Errorf("stream write failed: %w", writeErr)
			if errors.Is(writeErr, context.Canceled) || errors.Is(writeErr, context.DeadlineExceeded) || !isSSEValidationError(writeErr) {
				clientWriteErr = true
			} else {
				errorCode = "invalid_provider_response"
				safeErrorMsg = "provider emitted out-of-order Responses events"
			}
			break
		}
		summary.EventCount++
	}

	if !sawTerminal {
		if streamErr == nil {
			if ctx.Err() != nil {
				streamErr = ctx.Err()
			} else {
				streamErr = errors.New("provider ended stream before terminal event")
			}
		}
		summary.Status = StatusFailed
		summary.ErrorText = streamErr.Error()
		o.failStreamState(ctx, options.Owner, responseID, errorCode, safeErrorMsg)
		if !clientWriteErr && ctx.Err() == nil && !sseWriter.Terminal() {
			if writeErr := sseWriter.WriteEvent(&ErrorEvent{
				EventBase: EventBase{Type: EventError},
				Code:      errorCode,
				Message:   safeErrorMsg,
			}); writeErr == nil {
				summary.EventCount++
			}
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

func (o *Orchestrator) failStreamState(ctx context.Context, owner uuid.UUID, responseID, code, message string) {
	if code == "" {
		code = "provider_error"
	}
	if message == "" {
		message = "response stream failed"
	}
	encoded, _ := json.Marshal(ResponseError{Code: code, Message: message})
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamPersistTimeout)
	defer cancel()
	_ = o.Store.Complete(persistCtx, owner, responseID, TerminalUpdate{Status: StatusFailed, Error: encoded})
}

type nativeStreamRewriter struct {
	responseID       string
	previous         *string
	parallelAllowed  bool
	correlationSaved bool
	functionCalls    int
	seenCallIDs      map[string]struct{}
	itemIDs          map[string]string
	ids              IDGenerator
}

func (r *nativeStreamRewriter) rewriteEvent(ctx context.Context, store StateStore, owner uuid.UUID, event StreamEvent) error {
	switch value := event.(type) {
	case *ResponseEvent:
		if value.Type == EventResponseCreated {
			if value.Response.ID == "" {
				return errors.New("provider response.created event omitted id")
			}
			if err := store.SetProviderCorrelationID(ctx, owner, r.responseID, value.Response.ID); err != nil {
				return err
			}
			r.correlationSaved = true
		} else if !r.correlationSaved && value.Response.ID != "" {
			if err := store.SetProviderCorrelationID(ctx, owner, r.responseID, value.Response.ID); err != nil {
				return err
			}
			r.correlationSaved = true
		}
		value.Response.ID = r.responseID
		value.Response.PreviousResponseID = r.previous
		for i := range value.Response.Output {
			if err := r.rewriteOutputItem(&value.Response.Output[i]); err != nil {
				return err
			}
		}
		if isTerminalEvent(value.Type) {
			if err := validateFunctionCalls(&value.Response, r.parallelAllowed, false); err != nil {
				return fmt.Errorf("validate provider function calls: %w", err)
			}
		}
	case *OutputItemEvent:
		if err := r.rewriteOutputItem(&value.Item); err != nil {
			return err
		}
		isClientToolCall := value.Item.Type == "function_call" || value.Item.Type == "custom_tool_call"
		if value.Type == EventOutputItemAdded && isClientToolCall {
			r.functionCalls++
			if !r.parallelAllowed && r.functionCalls > 1 {
				return fmt.Errorf("provider returned %d calls with parallel_tool_calls=false", r.functionCalls)
			}
		}
		if value.Type == EventOutputItemDone && isClientToolCall {
			if err := validateClientToolCallItem(&value.Item, value.OutputIndex); err != nil {
				return err
			}
			if _, duplicate := r.seenCallIDs[value.Item.CallID]; duplicate {
				return fmt.Errorf("duplicate provider call_id %q", value.Item.CallID)
			}
			r.seenCallIDs[value.Item.CallID] = struct{}{}
			if value.Item.Status == "" {
				value.Item.Status = StatusCompleted
			}
		}
	case *ContentPartEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *TextDeltaEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *TextDoneEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *OutputTextAnnotationEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *FunctionArgumentsEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *CustomToolCallInputEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *ReasoningSummaryPartEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *ReasoningSummaryEvent:
		id, err := r.lookupItemID(value.ItemID)
		if err != nil {
			return err
		}
		value.ItemID = id
	case *ErrorEvent:
		// ErrorEvent carries no provider response or item IDs.
	default:
		return fmt.Errorf("unsupported Responses stream event %T", event)
	}
	return nil
}

func (r *nativeStreamRewriter) rewriteOutputItem(item *OutputItem) error {
	if item.ID == "" {
		return errors.New("provider output item omitted id")
	}
	mapped, err := r.mapItemID(item.ID, item.Type)
	if err != nil {
		return err
	}
	item.ID = mapped
	return nil
}

func (r *nativeStreamRewriter) mapItemID(upstreamID, itemType string) (string, error) {
	if mapped, exists := r.itemIDs[upstreamID]; exists {
		return mapped, nil
	}
	generated, err := r.ids.NewItemIDForType(itemType)
	if err != nil {
		return "", err
	}
	r.itemIDs[upstreamID] = generated
	return generated, nil
}

func (r *nativeStreamRewriter) lookupItemID(upstreamID string) (string, error) {
	if mapped, exists := r.itemIDs[upstreamID]; exists {
		return mapped, nil
	}
	return "", fmt.Errorf("event references unknown output item %q", upstreamID)
}

func isSSEValidationError(err error) bool {
	if err == nil {
		return false
	}
	var writeErr *sseWriteError
	return !errors.As(err, &writeErr)
}

type sseWriteError struct {
	err error
}

func (e *sseWriteError) Error() string { return e.err.Error() }
func (e *sseWriteError) Unwrap() error { return e.err }
