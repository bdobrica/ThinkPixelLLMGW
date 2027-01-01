# Responses API compatibility

**Contract snapshot:** August 25, 2026
**Authoritative reference:** [OpenAI create response API](https://developers.openai.com/api/reference/resources/responses/methods/create)

The gateway implements `/v1/responses` as a separate, item-oriented protocol. The entire route family is experimental and absent by default; operators must set `RESPONSES_API_ENABLED=true` for a controlled canary. When enabled, `POST /v1/responses` accepts non-streaming and SSE streaming requests for models routed to native OpenAI providers as well as translated Vertex AI and AWS Bedrock providers within each provider's declared capability matrix. Stored responses can be retrieved with `GET /v1/responses/{response_id}` and soft-deleted with `DELETE /v1/responses/{response_id}`. These routes use the same API-key authentication and tenant boundary as creation.

The snapshot is intentionally explicit. A future OpenAI field or item type is not automatically supported merely because the gateway can decode JSON. Unsupported top-level fields, input variants, tools, includes, and incompatible parameter combinations fail validation before a provider request can become billable.

## Step 20 contract

The Go contract under `llm_gateway/internal/responses` currently represents:

- string input or an ordered input-item array;
- message items with text, image, or file content parts (including optional assistant `phase`);
- reasoning, function-call, function-call-output, custom-tool-call, custom-tool-call-output, and developer `additional_tools` items (including optional `namespace` on client tool calls);
- ordered message, reasoning, function, custom-tool, web-search, file-search, and code-interpreter output data;
- `queued`, `in_progress`, `completed`, `incomplete`, `failed`, and `cancelled` response states;
- input, cached-input, output, reasoning, and total token usage;
- state, streaming, reasoning (including `reasoning.context`), text format, tool (including native `namespace` tool groups and `custom` tools), include, sampling, metadata, `client_metadata`, `prompt_cache_retention`, and truncation request controls;
- OpenAI-shaped invalid-request error envelopes.

Golden fixtures pin heterogeneous output ordering, `null` versus present lifecycle fields, response and item identifiers, cached/reasoning token details, string-or-array input, functions, and continuation controls.

The contract requires `model` and `input` for this gateway. `truncation` accepts `auto` or `disabled`; omitted truncation is interpreted by later orchestration as `disabled`. `previous_response_id` and `conversation` are mutually exclusive. Background streaming is deliberately rejected in this snapshot until background execution and event replay are implemented.

## Capability matrix

“Native” and “translated” describe the selected implementation path. Native OpenAI Responses transport and translated Vertex AI / AWS Bedrock routes are runtime-enabled within the capability boundaries below; unsupported features (such as hosted tools, Bedrock function tools, or translated reasoning items) fail closed before provider execution.

| Capability | OpenAI | Vertex AI | AWS Bedrock |
|---|---|---|---|
| Responses transport | Native non-streaming & streaming enabled | Translated non-streaming & streaming enabled | Translated non-streaming & streaming enabled |
| Continuation state | Provider-managed, gateway ID mapping | Gateway-managed item replay enabled | Gateway-managed item replay enabled |
| Reasoning items | Native enabled when the model catalog permits | Unavailable until a lossless mapping exists | Unavailable until a lossless mapping exists |
| Function tools | Native enabled when the model catalog permits | Translated when the model catalog permits | Unavailable until native tool translation exists |
| Namespace, custom & `additional_tools` | Native enabled when the model catalog permits | Unavailable | Unavailable |
| Parallel function calls | Native enabled when the model catalog permits | Translated when the model catalog permits | Unavailable |
| Responses SSE events | Native SSE translation enabled when the model catalog permits | Translated SSE synthesis enabled when the model catalog permits | Translated SSE synthesis enabled when the model catalog permits |
| Web search | Disabled pending hosted-tool framework | Disabled | Disabled |
| File search | Disabled pending hosted-tool framework | Disabled | Disabled |
| Code interpreter | Disabled pending hardened sandbox | Disabled | Disabled |

Model capability resolution intersects these provider capabilities with existing catalog flags such as reasoning, function calling, parallel function calling, streaming, and web search. A catalog flag can narrow support but cannot enable a provider feature marked unavailable.

## Stored state and retention

Step 21 adds PostgreSQL records for response envelopes, ordered input/output items, predecessor links, tool execution records, terminal usage/errors, and provider correlation IDs. Public response, item, call, and tool-execution IDs use independent cryptographically random namespaces; they are not derived from internal request UUIDs.

Every lookup includes the authenticated API-key owner. Missing, foreign-owned, expired, deleted, and `store: false` records all produce the same not-found result. Only completed or incomplete stored responses may be predecessors. Queued, in-progress, failed, and cancelled responses are rejected as continuation roots without disclosing whether a foreign ID exists. New instructions remain properties of the new response; persistence does not copy predecessor instructions.

`store: true` records default to 30 days and `store: false` orchestration records default to one hour. Operators can change these durations and bounded-chain limits with the `RESPONSES_*` settings documented in `docs/env-variables.md`. Soft deletion makes a response immediately unavailable; the bounded cleanup operation physically removes expired rows and cascades to items/tools. Encrypted provider reasoning state is stored only in the opaque ciphertext column using the gateway encryption key, never in audit-visible JSON.

Terminalization locks the response, inserts final output items, and writes terminal status/usage/error in one transaction. Repeating the same terminal state is idempotent; a conflicting terminal transition fails. Startup orchestration can reconcile stale `in_progress` rows to a failed terminal state, while cleanup and reconciliation use bounded `SKIP LOCKED` batches for multi-instance safety.

For native OpenAI routes, the provider owns conversational model state. The gateway generates a separate public `resp_` ID and stores a tenant-scoped mapping to the upstream response ID. On continuation, the client supplies the gateway ID and only the mapped upstream ID is forwarded. This preserves authorization, deletion/retention, audit, and provider-routing boundaries without replaying history unnecessarily. Provider failover is not promised for this mode.

For translated routes (Vertex AI and AWS Bedrock), the gateway context assembler replays ordered stored items. It never copies predecessor instructions: only the new request's instructions are applied. `truncation: "disabled"` fails closed when the model context limit would be exceeded. `"auto"` removes the oldest eligible items deterministically, treats function calls and outputs sharing a `call_id` as indivisible, and always preserves current instructions and input. If an exact model tokenizer is unavailable, the fallback estimate reserves ten percent of the context window.

## Explicitly deferred

Background creation is explicitly rejected until durable background execution is installed. Cancellation, retrieval query options/event replay, conversations, prompts, MCP, computer use, image generation, remote shell, Bedrock function tools, translated reasoning items, and newer item/tool variants remain deferred. They must be added with typed schemas, validation, capability gates, fixtures, and documentation before being accepted.

## Resource operations foundation

Step 26 begins with authenticated retrieval and deletion. Both operations scope every database query to the API-key owner and deliberately return the same `not_found` error for absent, foreign, expired, deleted, and non-stored IDs. Retrieval reconstructs the response envelope and ordered output items from durable state without exposing provider correlation IDs or persisted input items. Opaque reasoning content is decrypted only when `reasoning.encrypted_content` was requested in the stored response contract.

Deletion is a soft delete and returns the OpenAI-shaped `response.deleted` resource. Repeated deletion returns `not_found`; retention cleanup later physically removes the row and its dependent items/tool executions. Retrieval `include`/event-replay query parameters, cancellation, background workers, operational metrics, accounting reconciliation, capacity alerts, and official SDK examples remain pending.

Custom function tools are client-executed: the gateway returns an ordered `function_call`, and the client submits the matching `function_call_output`, normally in a new request linked with the gateway `previous_response_id`. The gateway does not execute that function. It validates function names, bounded object JSON Schemas, strict-schema requirements, named/required/auto/none/allowed tool choices, and JSON arguments before provider work. Submitted outputs must match an unresolved `call_id` in the same tenant-owned predecessor chain; unknown and duplicate outputs are rejected. Native parallel calls preserve provider order and receive gateway-owned item IDs.

Streamed function arguments and gateway orchestration round/call/time/token limits remain part of Step 23. Web search, file search, and code interpreter are server-managed and remain disabled until their security and ownership requirements are implemented.

## Hosted-tool framework

Step 24 has begun with a provider-neutral executor boundary. Installed executors expose a typed descriptor, argument validation, cancellable execution, progress updates, JSON results, and separate byte/call/nano-USD usage. A per-response runner applies bounded input/output sizes, call count, concurrency, and wall time. Call IDs are idempotent within a response: an identical retry reuses the first result, while reuse with different input is rejected.

Registration is not authorization. Hosted tools remain default-disabled and a call must be explicitly allowed at all three scopes: deployment, selected model, and authenticated API key. Executor health is checked before execution. Lifecycle events contain response/call/tool identifiers, safe status messages, and final usage; they do not contain tool arguments, outputs, credentials, or raw backend errors.

No production executor is registered or wired into response orchestration yet, so the capability matrix still correctly reports web search, file search, and code interpreter as unavailable. The web-search backend and egress policy, tenant-owned file/vector lifecycle, hardened code sandbox, durable execution records, metrics/circuit breakers, and model-resumption loop remain required before any hosted tool can be enabled.

## Streaming

The gateway owns the Responses SSE encoder/state machine. It emits one named `event:` line and one JSON `data:` line per frame, assigns every event a monotonically increasing `sequence_number`, and flushes after each complete frame. It rejects deltas before their item/content add events, mismatched indices, duplicate items, events after item or response completion, and usage on non-terminal response snapshots. JSON framing preserves valid UTF-8 and escapes embedded newlines without leaking provider-specific frames or Chat Completions `[DONE]` markers.

For native OpenAI routes and translated Vertex AI / AWS Bedrock routes where the model catalog allows streaming, `POST /v1/responses` with `stream: true` clears the per-response write deadline, emits gateway-owned Responses SSE frames (translating upstream Responses events on native OpenAI or synthesizing Responses lifecycle events from Chat Completions chunks on translated routes), rewrites response and item IDs to gateway-owned namespaces, persists terminal state before emitting the terminal event, and records terminal usage and cost. If a stream is interrupted or terminates without provider-reported usage, the gateway persists a failed/unknown accounting outcome and increments the missing-usage metric without claiming zero-cost success. Hosted-tool streaming events, journal replay, and live official-SDK qualification remain pending.

## Step 27 qualification baseline

The machine-readable `testdata/compatibility_snapshot.json` manifest is the release claim boundary, not a list of everything represented by internal types. Contract tests keep that dated manifest aligned with executable provider gates: OpenAI native non-streaming and streaming create/retrieve/delete and translated Vertex AI / AWS Bedrock non-streaming and streaming routes are experimental, while cancellation, background execution, Bedrock function tools, translated reasoning items, and hosted tools remain disabled.

Promotion requires the remaining Step 27 SDK, provider, state/recovery, security, billing, load/soak, and drift suites. A typed implementation or upstream capability alone is not sufficient to expand the manifest. Roll back a canary by setting `RESPONSES_API_ENABLED=false` and restarting the gateway; existing state remains subject to its configured retention policy.

## Testing

Run the contract suite with:

```bash
cd llm_gateway
go test ./internal/responses
```

The endpoint suite must additionally verify official OpenAI SDK behavior before the Responses API is advertised as generally compatible.

## Bounded execution keys

A trusted administrator may include a versioned `responses_budget` object in
`POST /admin/keys`. Set `schema_version` to `1.0.0`, `provider_id` and
`model_id` to the exact route IDs, `provider_model` to its pinned upstream
model, `limit_nano_usd` to the lifetime ceiling, and `max_output_tokens` to the
per-request output cap. The request requires an expiry and a one-element
`allowed_models` containing the same provider model. Set `disable_tools` to
true for a model-only Run. Verify the echoed budget before distributing the
returned key. Budgeted keys have a separate digest namespace so older gateways
cannot authenticate them.

Only qualify native OpenAI text routes with a pinned upstream revision, a
verified provider context limit and exact USD token prices. Set the approved
model metadata `responses_budget_profile` to `native-openai-text/v1` after
verifying those facts. The gateway checks route identity at every request. It
forces the default service tier, clamps output, and refuses incompatible inputs,
hosted tools, background requests, unqualified pricing and alternative API
operations. A tool-disabled key also removes client tool definitions and forces
the provider's no-tool selection.

Before admitting a provider request, PostgreSQL atomically debits the
conservative input-context and output cost bound from the key's lifetime
budget and records the reservation. Concurrent requests share the same balance
across gateway instances. Expiry and revocation are checked on that write.
Failed or ambiguous requests keep their full debit. Redis monthly accounting
remains independent of this lifetime cap.

Use `PUT /admin/keys/{id}` with `{"enabled":false}` to stop new reservations
and keep the receipt. Then read `GET /admin/keys/{id}`. The
`responses_reserved_nano_usd` field reports the total debit.
`responses_budget_usage` contains `total_requests`, `unmeasured_requests`, and
`measured_nano_usd`. Only treat measured cost as complete when the key is
disabled and `unmeasured_requests` is zero. Retain the conservative debit for
an interrupted response even when the provider supplies partial usage.

For a budgeted key limited to one client-executed function, the trusted
issuer may specify `tool_name` and, if the client announces the function in a
Responses namespace, `tool_namespace` with budget policy version `1.1.0`. Gateways that
only support `1.0.0` refuse these keys.
`disable_tools` must be false. LLMGW forwards only the matching function,
uses automatic tool choice when it is present, and turns off parallel calls.
Requests with input-level tool additions are refused in this profile. Model
request reservations and retirement are the same as for other budgeted keys.
The runtime's tool gateway independently authorizes and meters each invocation.

### Pinned pre-dispatch fallback

The zero-tool budget profile `1.2.0` adds a required `fallback` object with
`provider_id`, `model_id`, and `provider_model`. An issuer approves two distinct
native OpenAI text routes for the same execution. The key allowlist and client
request name still identify the primary. LLMGW reads both route identities from
the trusted catalog and chooses the backup only when the pinned primary provider
is explicitly disabled. Lookup errors and upstream HTTP failures withhold the
request. Provider continuation IDs remain scoped to their original route. This
profile accepts initial Responses requests only.

Each dispatch reserves the selected route's cost against the original key's
single lifetime budget before provider traffic. The budget remains in USD
nano-units. A fresh database needs migration `20270101000008` for reservation
route evidence. The admin key detail adds `responses_measured_fallbacks` for
1.2.0 keys. This count includes only alternate dispatches with a confirmed
usage measurement. Retire the key and require zero unmeasured requests before
using the count and total cost as execution evidence.

### Governed pre-dispatch reservation

For a protected ThinkPixelXP lane, enable Responses on a dedicated gateway with
its own model key store and set `RESPONSES_RESERVATION_ORIGIN` and
`RESPONSES_RESERVATION_TOKEN_FILE`. This gateway accepts inference only through
Responses with AR-issued, zero-tool budgeted keys. Use the same dedicated
gateway for AR's key issuer and the sandbox's allowed model connection.

After lifetime budget admission, the gateway sends a
[governed reservation](https://github.com/bdobrica/ThinkPixelXP/blob/main/contracts/breakers/v1/governed.schema.json)
with `schema_version: "1.0.0"` to the adapter's
`POST /v1/breakers/model-reservations`. The AR execution and tenant IDs come
from issuer-owned key tags. The body includes the gateway-generated request UUID,
the context and output token ceiling, and the lifetime debit rounded up to USD
micros. The separate bearer credential stays in the gateway. Only HTTP 204
permits dispatch. On a denial or transport failure the gateway withholds the
provider call, retains the lifetime debit, and attempts to record zero measured
cost for the skipped call and disable the key. Clients receive
`model_reservation_denied`. XP and the governed runtime coordinate Run
cancellation and compute release through their own APIs.

`RESPONSES_RETRY_UNAVAILABLE=true` permits one retry on the same pinned route
after an upstream HTTP 503, before a response stream opens. The gateway checks
the monthly and lifetime budgets again and obtains new XP admission with a
fresh dispatch ID. The first debit remains reserved even when no usage was
reported.
