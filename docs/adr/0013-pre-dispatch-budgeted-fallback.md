# ADR-0013: Pinned pre-dispatch fallback for initial Responses requests

Status: Accepted

## Decision

A trusted issuer can pin one primary and one alternate native text model
route in the zero-tool Responses budget release 1.2.0. The execution key
authorizes a request naming its primary model. The gateway may select the
alternate only when the exact primary provider is disabled in the trusted
catalog. Both routes use the same lifetime key budget. The selected route's
cost bound is debited before dispatch.

Continuations remain tied to their native provider state. A failed look-up
or an upstream failure cannot establish that the primary incurred no cost.
This changes the route selection for opt-in initial requests under ADR-0008.
The native continuation rules in ADR-0009 remain in force.

A durable reservation records alternate selection. Only a measured alternate
dispatch counts in the retired key receipt. An operator can then correlate
the fallback with the authorized execution and its measured total.
