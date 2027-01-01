# ThinkPixelLLMGW integration boundary

ThinkPixelLLMGW owns model access, provider credentials, route enforcement, and
usage accounting. A dedicated Responses deployment can require a deny-only
admission from the governed XP adapter before dispatch. LLMGW still enforces the
execution key, pinned route and lifetime budget. AG owns Run authority and AR
owns execution and compute release. See the [Responses API](docs/responses-api.md#governed-pre-dispatch-reservation).
