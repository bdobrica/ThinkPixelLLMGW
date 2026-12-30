package responses

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type chunkedStream struct {
	chunks []string
	closed bool
}

func (c *chunkedStream) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[0])
	if n < len(c.chunks[0]) {
		c.chunks[0] = c.chunks[0][n:]
	} else {
		c.chunks = c.chunks[1:]
	}
	return n, nil
}

func (c *chunkedStream) Close() error {
	c.closed = true
	return nil
}

type fakeStreamTransport struct {
	payload    []byte
	streamFlag bool
	statusCode int
	body       []byte
	stream     io.ReadCloser
	err        error
}

func (t *fakeStreamTransport) CreateResponse(_ context.Context, payload []byte, stream bool) (*TransportResponse, error) {
	t.payload = append([]byte(nil), payload...)
	t.streamFlag = stream
	if t.err != nil {
		return nil, t.err
	}
	return &TransportResponse{StatusCode: t.statusCode, Body: t.body, Stream: t.stream}, nil
}

func TestUpstreamSSEReaderHandlesChunkBoundariesAndRejectsDone(t *testing.T) {
	reader := newUpstreamSSEReader(&chunkedStream{chunks: []string{
		": keepalive\r\nevent: response.created\r\nda",
		"ta: {\"type\":\"response.created\",\r\ndata: \"sequence_number\":0}\r\n\r\n",
		"event: error\ndata: [DONE]\n\n",
	}})
	frame, err := reader.Read()
	if err != nil {
		t.Fatalf("first frame failed: %v", err)
	}
	if frame.Event != "response.created" || string(frame.Data) != "{\"type\":\"response.created\",\n\"sequence_number\":0}" {
		t.Fatalf("unexpected frame: event=%q data=%q", frame.Event, frame.Data)
	}
	if _, err := reader.Read(); err == nil || !strings.Contains(err.Error(), "[DONE]") {
		t.Fatalf("expected [DONE] rejection, got %v", err)
	}
}

func TestCreateNativeStreamRewritesIDsPersistsStateAndStreamsFrames(t *testing.T) {
	upstreamPrev := "resp_upstream_prev"
	store := &fakeStateStore{predecessor: &Record{ProviderCorrelationID: &upstreamPrev}}

	ssePayload := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","sequence_number":10,"response":{"id":"resp_upstream_new","object":"response","created_at":100,"status":"in_progress","error":null,"incomplete_details":null,"model":"gpt-test","previous_response_id":"resp_upstream_prev","output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":null,"metadata":{},"store":true,"background":false,"max_output_tokens":null}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":11,"output_index":0,"item":{"id":"rs_up_1","type":"reasoning","status":"in_progress","summary":[]}}`,
		``,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","sequence_number":12,"item_id":"rs_up_1","output_index":0,"summary_index":0,"delta":"step 1"}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","sequence_number":13,"output_index":0,"item":{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"step 1"}],"encrypted_content":"secret-reasoning-blob"}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":14,"output_index":1,"item":{"id":"msg_up_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		``,
		`event: response.content_part.added`,
		`data: {"type":"response.content_part.added","sequence_number":15,"item_id":"msg_up_1","output_index":1,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","sequence_number":16,"item_id":"msg_up_1","output_index":1,"content_index":0,"delta":"Hello"}`,
		``,
		`event: response.output_text.done`,
		`data: {"type":"response.output_text.done","sequence_number":17,"item_id":"msg_up_1","output_index":1,"content_index":0,"text":"Hello"}`,
		``,
		`event: response.content_part.done`,
		`data: {"type":"response.content_part.done","sequence_number":18,"item_id":"msg_up_1","output_index":1,"content_index":0,"part":{"type":"output_text","text":"Hello","annotations":[]}}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","sequence_number":19,"output_index":1,"item":{"id":"msg_up_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello","annotations":[]}]}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","sequence_number":20,"response":{"id":"resp_upstream_new","object":"response","created_at":100,"completed_at":101,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-test","previous_response_id":"resp_upstream_prev","output":[{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"step 1"}],"encrypted_content":"secret-reasoning-blob"},{"id":"msg_up_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello","annotations":[]}]}],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":2},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":15},"metadata":{},"store":true,"background":false,"max_output_tokens":null}}`,
		``,
		``,
	}, "\n")

	stream := &chunkedStream{chunks: []string{ssePayload[:120], ssePayload[120:450], ssePayload[450:]}}
	transport := &fakeStreamTransport{statusCode: 200, stream: stream}
	out := &flushBuffer{}

	input := "hi"
	req := CreateRequest{
		Model:              "alias-model",
		Input:              Input{Set: true, String: &input},
		PreviousResponseID: "resp_gateway_prev",
		Stream:             true,
	}
	summary, statusCode, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		req,
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-test", Transport: transport},
		func(status int) (*SSEWriter, error) {
			if status != 200 {
				t.Fatalf("unexpected open status %d", status)
			}
			return NewSSEWriter(out), nil
		},
	)
	if err != nil {
		t.Fatalf("CreateNativeStream failed: %v", err)
	}
	if statusCode != 200 || !summary.Completed || !summary.UsageReported || summary.EventCount != 11 {
		t.Fatalf("unexpected summary: %#v (status %d)", summary, statusCode)
	}
	if summary.Usage == nil || summary.Usage.InputTokens != 10 || summary.Usage.OutputTokens != 5 ||
		summary.Usage.InputTokensDetails.CachedTokens != 2 || summary.Usage.OutputTokensDetails.ReasoningTokens != 3 {
		t.Fatalf("unexpected usage: %#v", summary.Usage)
	}
	if !stream.closed || !transport.streamFlag {
		t.Fatalf("expected stream closed and transport stream=true")
	}

	// Verify upstream request mapped previous_response_id to upstream correlation ID.
	var sent CreateRequest
	if err := json.Unmarshal(transport.payload, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.PreviousResponseID != upstreamPrev || !sent.Stream || sent.Model != "gpt-test" {
		t.Fatalf("unexpected outbound request: %#v", sent)
	}

	// Verify no upstream IDs leaked into SSE output and sequence numbers start at 0.
	wire := out.String()
	for _, forbidden := range []string{"resp_upstream_new", "resp_upstream_prev", "rs_up_1", "msg_up_1", "[DONE]"} {
		if strings.Contains(wire, forbidden) {
			t.Fatalf("upstream identifier or forbidden marker %q leaked into SSE stream:\n%s", forbidden, wire)
		}
	}
	if !strings.Contains(wire, summary.ResponseID) || !strings.Contains(wire, "resp_gateway_prev") {
		t.Fatalf("gateway IDs missing from SSE output:\n%s", wire)
	}

	// Verify monotonic sequence numbers 0..10 and consistent rewritten item IDs.
	events := parseSSEEvents(t, wire)
	if len(events) != 11 {
		t.Fatalf("got %d SSE events, want 11", len(events))
	}
	for i, ev := range events {
		if ev.SequenceNumber() != int64(i) {
			t.Fatalf("event %d has sequence_number %d, want %d", i, ev.SequenceNumber(), i)
		}
	}
	rsAdded := events[1].(*OutputItemEvent)
	msgAdded := events[4].(*OutputItemEvent)
	msgDelta := events[6].(*TextDeltaEvent)
	completed := events[10].(*ResponseEvent)
	if !strings.HasPrefix(rsAdded.Item.ID, "rs_") || rsAdded.Item.ID == "rs_up_1" || completed.Response.Output[0].ID != rsAdded.Item.ID {
		t.Fatalf("rewritten reasoning item IDs inconsistent: added=%q completed=%q", rsAdded.Item.ID, completed.Response.Output[0].ID)
	}
	if !strings.HasPrefix(msgAdded.Item.ID, "msg_") || msgAdded.Item.ID == "msg_up_1" || msgAdded.Item.ID != msgDelta.ItemID || completed.Response.Output[1].ID != msgAdded.Item.ID {
		t.Fatalf("rewritten message item IDs inconsistent: added=%q delta=%q completed=%q", msgAdded.Item.ID, msgDelta.ItemID, completed.Response.Output[1].ID)
	}

	// Verify correlation ID and encrypted reasoning state at rest.
	if store.correlation != "resp_upstream_new" {
		t.Fatalf("correlation = %q, want resp_upstream_new", store.correlation)
	}
	if store.terminal.Status != StatusCompleted || len(store.terminal.Items) != 2 {
		t.Fatalf("unexpected terminal persistence: %#v", store.terminal)
	}
	if store.terminal.Items[0].EncryptedPayload == nil || *store.terminal.Items[0].EncryptedPayload != "sealed:secret-reasoning-blob" {
		t.Fatalf("reasoning encrypted_content was not sealed: %#v", store.terminal.Items[0])
	}
	if containsJSONField(store.terminal.Items[0].Payload, "encrypted_content") {
		t.Fatalf("encrypted_content leaked into stored JSON payload: %s", store.terminal.Items[0].Payload)
	}
}

func TestCreateNativeStreamUpstreamErrorDoesNotOpenSSE(t *testing.T) {
	store := &fakeStateStore{}
	transport := &fakeStreamTransport{
		statusCode: 400,
		body:       []byte(`{"error":{"message":"bad model","type":"invalid_request_error"}}`),
	}
	opened := false
	input := "hi"
	_, statusCode, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		CreateRequest{Model: "gpt-test", Input: Input{Set: true, String: &input}, Stream: true},
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-test", Transport: transport},
		func(int) (*SSEWriter, error) {
			opened = true
			return NewSSEWriter(&bytes.Buffer{}), nil
		},
	)
	if opened {
		t.Fatal("openWriter must not be called on non-2xx upstream status")
	}
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || statusCode != 400 || upstream.StatusCode != 400 {
		t.Fatalf("expected UpstreamError 400, got status=%d err=%v", statusCode, err)
	}
	if store.terminal.Status != StatusFailed {
		t.Fatalf("expected failed terminal state, got %q", store.terminal.Status)
	}
}

func TestCreateNativeStreamInterruptedMarksFailedAndEmitsErrorEvent(t *testing.T) {
	store := &fakeStateStore{}
	truncated := "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"created_at\":1,\"status\":\"in_progress\",\"error\":null,\"incomplete_details\":null,\"model\":\"gpt-test\",\"previous_response_id\":null,\"output\":[],\"tools\":[],\"tool_choice\":\"auto\",\"parallel_tool_calls\":true,\"truncation\":\"disabled\",\"usage\":null,\"metadata\":{},\"store\":true,\"background\":false,\"max_output_tokens\":null}}\n\n"
	transport := &fakeStreamTransport{statusCode: 200, stream: &chunkedStream{chunks: []string{truncated}}}
	out := &flushBuffer{}
	input := "hi"
	summary, _, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		CreateRequest{Model: "gpt-test", Input: Input{Set: true, String: &input}, Stream: true},
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-test", Transport: transport},
		func(int) (*SSEWriter, error) { return NewSSEWriter(out), nil },
	)
	if err != nil {
		t.Fatalf("unexpected error after SSE commit: %v", err)
	}
	if summary.Completed || summary.UsageReported || summary.MissingReason != "interrupted" || summary.Status != StatusFailed {
		t.Fatalf("unexpected interrupted summary: %#v", summary)
	}
	if store.terminal.Status != StatusFailed {
		t.Fatalf("expected persisted StatusFailed, got %q", store.terminal.Status)
	}
	events := parseSSEEvents(t, out.String())
	if len(events) != 2 || events[1].EventType() != EventError {
		t.Fatalf("expected response.created followed by terminal error event, got %d events: %s", len(events), out.String())
	}
}

func TestCreateNativeStreamMissingTerminalUsageReportsProviderMissing(t *testing.T) {
	store := &fakeStateStore{}
	ssePayload := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_up","object":"response","created_at":1,"status":"in_progress","error":null,"incomplete_details":null,"model":"gpt-test","previous_response_id":null,"output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":null,"metadata":{},"store":true,"background":false,"max_output_tokens":null}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp_up","object":"response","created_at":1,"completed_at":2,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-test","previous_response_id":null,"output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":null,"metadata":{},"store":true,"background":false,"max_output_tokens":null}}`,
		``,
		``,
	}, "\n")
	transport := &fakeStreamTransport{statusCode: 200, stream: &chunkedStream{chunks: []string{ssePayload}}}
	out := &flushBuffer{}
	input := "hi"
	summary, _, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		CreateRequest{Model: "gpt-test", Input: Input{Set: true, String: &input}, Stream: true},
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-test", Transport: transport},
		func(int) (*SSEWriter, error) { return NewSSEWriter(out), nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Completed || summary.UsageReported || summary.MissingReason != "provider_missing" {
		t.Fatalf("expected provider_missing summary, got %#v", summary)
	}
}

func TestCreateNativeStreamRejectsParallelCallsWhenDisallowed(t *testing.T) {
	store := &fakeStateStore{}
	ssePayload := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_up","object":"response","created_at":1,"status":"in_progress","error":null,"incomplete_details":null,"model":"gpt-test","previous_response_id":null,"output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":false,"truncation":"disabled","usage":null,"metadata":{},"store":true,"background":false,"max_output_tokens":null}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"weather"}}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"weather","arguments":"{}"}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","call_id":"call_2","name":"weather"}}`,
		``,
		``,
	}, "\n")
	transport := &fakeStreamTransport{statusCode: 200, stream: &chunkedStream{chunks: []string{ssePayload}}}
	out := &flushBuffer{}
	input := "hi"
	parallel := false
	summary, _, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		CreateRequest{Model: "gpt-test", Input: Input{Set: true, String: &input}, Stream: true, ParallelToolCalls: &parallel},
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-test", Transport: transport},
		func(int) (*SSEWriter, error) { return NewSSEWriter(out), nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Status != StatusFailed || store.terminal.Status != StatusFailed {
		t.Fatalf("expected parallel violation to fail stream, got summary=%#v store=%#v", summary, store.terminal)
	}
	events := parseSSEEvents(t, out.String())
	if len(events) == 0 || events[len(events)-1].EventType() != EventError {
		t.Fatalf("expected terminal error event, got:\n%s", out.String())
	}
}

func TestCreateNativeStreamPreservesNamespaceAndCustomToolCallEvents(t *testing.T) {
	store := &fakeStateStore{}
	ssePayload := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_up_1","object":"response","created_at":100,"status":"in_progress","error":null,"incomplete_details":null,"model":"gpt-6-luna","previous_response_id":null,"output":[],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":null,"metadata":{},"store":false,"background":false,"max_output_tokens":null}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_up_1","type":"function_call","call_id":"call_1","namespace":"demo_ns","name":"echo","arguments":"","status":"in_progress"}}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","sequence_number":2,"item_id":"fc_up_1","output_index":0,"delta":"{\"text\":\"hi\"}"}`,
		``,
		`event: response.function_call_arguments.done`,
		`data: {"type":"response.function_call_arguments.done","sequence_number":3,"item_id":"fc_up_1","output_index":0,"arguments":"{\"text\":\"hi\"}"}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"id":"fc_up_1","type":"function_call","call_id":"call_1","namespace":"demo_ns","name":"echo","arguments":"{\"text\":\"hi\"}","status":"completed"}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","sequence_number":5,"output_index":1,"item":{"id":"ctc_up_1","type":"custom_tool_call","call_id":"call_2","namespace":"patch_ns","name":"apply_patch","input":"","status":"in_progress"}}`,
		``,
		`event: response.custom_tool_call_input.delta`,
		`data: {"type":"response.custom_tool_call_input.delta","sequence_number":6,"item_id":"ctc_up_1","output_index":1,"delta":"HELLO"}`,
		``,
		`event: response.custom_tool_call_input.done`,
		`data: {"type":"response.custom_tool_call_input.done","sequence_number":7,"item_id":"ctc_up_1","output_index":1,"input":"HELLO"}`,
		``,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","sequence_number":8,"output_index":1,"item":{"id":"ctc_up_1","type":"custom_tool_call","call_id":"call_2","namespace":"patch_ns","name":"apply_patch","input":"HELLO","status":"completed"}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","sequence_number":9,"response":{"id":"resp_up_1","object":"response","created_at":100,"completed_at":101,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-6-luna","previous_response_id":null,"output":[{"id":"fc_up_1","type":"function_call","call_id":"call_1","namespace":"demo_ns","name":"echo","arguments":"{\"text\":\"hi\"}","status":"completed"},{"id":"ctc_up_1","type":"custom_tool_call","call_id":"call_2","namespace":"patch_ns","name":"apply_patch","input":"HELLO","status":"completed"}],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"truncation":"disabled","usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":0},"output_tokens":8,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":20},"metadata":{},"store":false,"background":false,"max_output_tokens":null}}`,
		``,
		``,
	}, "\n")

	transport := &fakeStreamTransport{statusCode: 200, stream: &chunkedStream{chunks: []string{ssePayload}}}
	out := &flushBuffer{}
	input := "run tools"
	summary, _, err := (&Orchestrator{Store: store}).CreateNativeStream(
		context.Background(),
		CreateRequest{
			Model:          "gpt-6-luna",
			Input:          Input{Set: true, String: &input},
			Stream:         true,
			ClientMetadata: map[string]string{"session_id": "sess_stream"},
		},
		CreateOptions{Owner: uuid.New(), ProviderModel: "gpt-6-luna", Transport: transport},
		func(int) (*SSEWriter, error) { return NewSSEWriter(out), nil },
	)
	if err != nil {
		t.Fatalf("CreateNativeStream failed: %v", err)
	}
	if !summary.Completed || summary.Status != StatusCompleted || !summary.UsageReported {
		t.Fatalf("unexpected stream summary: %#v", summary)
	}
	events := parseSSEEvents(t, out.String())
	if len(events) != 10 {
		t.Fatalf("got %d events, want 10", len(events))
	}
	fnDone := events[4].(*OutputItemEvent)
	if fnDone.Item.Namespace != "demo_ns" || !strings.HasPrefix(fnDone.Item.ID, "fc_") || fnDone.Item.ID == "fc_up_1" {
		t.Fatalf("namespaced function_call event corrupted: %#v", fnDone.Item)
	}
	customDelta := events[6].(*CustomToolCallInputEvent)
	customDone := events[8].(*OutputItemEvent)
	if customDelta.ItemID != customDone.Item.ID || !strings.HasPrefix(customDone.Item.ID, "ctc_") || customDone.Item.ID == "ctc_up_1" || customDone.Item.Namespace != "patch_ns" || customDone.Item.Input != "HELLO" {
		t.Fatalf("custom_tool_call stream corrupted: delta=%#v done=%#v", customDelta, customDone.Item)
	}
	completed := events[9].(*ResponseEvent)
	if len(completed.Response.Output) != 2 || completed.Response.Output[0].Namespace != "demo_ns" || completed.Response.Output[1].Namespace != "patch_ns" {
		t.Fatalf("terminal output lost namespace: %#v", completed.Response.Output)
	}
}

func parseSSEEvents(t *testing.T, wire string) []StreamEvent {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(wire))
	var events []StreamEvent
	var eventHeader string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			eventHeader = ""
			continue
		}
		if strings.HasPrefix(line, "event: ") {
			eventHeader = strings.TrimPrefix(line, "event: ")
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			raw := strings.TrimPrefix(line, "data: ")
			ev, err := DecodeStreamEvent([]byte(raw))
			if err != nil {
				t.Fatalf("failed to decode emitted SSE frame %q: %v", raw, err)
			}
			if eventHeader != string(ev.EventType()) {
				t.Fatalf("SSE event header %q != payload type %q", eventHeader, ev.EventType())
			}
			events = append(events, ev)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}
