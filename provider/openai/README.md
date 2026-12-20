# OpenAI Responses Decider

`NewDecider(apiKey, DeciderOptions)` constructs a model-bound classification
backend. `DeciderOptions.Model` is required. Defaults: `DefaultBaseURL`,
low reasoning, Auto serving tier (omitted on the wire), 60-second **total**
timeout, at most three HTTP attempts. Trusted Go options configure any positive
total timeout (default 60 seconds) and attempts (1–3), select low/medium/high
reasoning, override `BaseURL`, attach static `Headers`, or supply a custom
`HTTPClient`. Only Auto tier is supported.
Scripts cannot choose models, endpoints, headers, credentials or transport hooks.

The adapter POSTs to the configured base URL plus `/responses` using
`Authorization: Bearer <apiKey>` (when `apiKey` is non-empty) plus any
configured `Headers`. An optional `HTTPClient` enables local TLS trust or
custom transport behavior. The client is shallow-snapshotted; redirects are
disabled without mutating the supplied client. Underlying transport objects
remain shared and must not be concurrently reconfigured.

This is a non-streaming strict JSON-schema **OpenAI Responses** adapter,
not the OpenRouter Decisions endpoint, chat Completer, or an agent loop. It sends
`store:false`, omits `stream`/`service_tier`, isolates HTML-escaped state inside
an untrusted document, and preserves structured question instructions/criteria
in schema descriptions. Choice labels are sorted, score levels stay ordered,
and Noul asks for probability of yes. Raw distributions are validated without
rescaling/clamping before deriving answers. No confidence/provider attribution
is synthesized. Reported nonempty model wins; otherwise the configured model
is used. A present response ID is preserved.

## Failure and accounting

Each response body is capped at 2 MiB; exactly-cap is allowed, cap+1 fails, never
truncated. Redirects are not followed. Transient transport errors and HTTP
429/529/502/503/504 retry with cancellable full-jitter backoff bounded by
100/200ms. Connection refusal and broken-pipe errors also retry. Other statuses,
refusal, incomplete payload, missing text, malformed output or invalid semantics
do not retry. One deadline counts preparation and covers all requests/waits,
shortened by the caller's deadline; cancellation stops dispatch/retries.
Synchronous validation/JSON work is not forcibly interrupted. There is no output repair, model
fallback or tier switch. Errors contain safe bounded categories/status codes,
not provider/refusal text, credentials, state or criteria. No raw payload logging.

Successful results require complete reported input/output token counters,
mapped directly (cached input and reasoning output already included). Available
complete pairs accumulate across attempts, including error returns. Missing or
invalid pairs contribute nothing, not partial-zero guesses. Optional reported
cost is never calculated from rates; if any contributing pair has missing or
invalid cost, cumulative cost is absent. Even a present cost may be a lower bound
across attempts without complete reported pairs, not a complete billed total.
On error only `result.Usage` is meaningful; the JS bridge rejects without partial
answers/model/metadata. The executable `ExampleDecider_Decide` uses only a local
TLS server and inspects usage **before** err.

A consumer-owned decorator can connect every return to its budget/audit owner:

```go
type auditedDecider struct {
    inner core.Decider
    // record must be concurrency-safe, copy usage/cost, and use only safe
    // metadata from ctx (caller trace), counts and a safe error category.
    record func(context.Context, *core.DecisionUsage, error)
}
func (d *auditedDecider) Decide(ctx context.Context, input core.DecisionInput) (core.DecisionResult, error) {
    result, err := d.inner.Decide(ctx, input)
    d.record(ctx, result.Usage, err) // also on failure/caught/unprinted calls
    return result, err
}
```

The callback must not log raw state, instructions, criteria, answers or arbitrary
custom-backend error text. Budget-owner admission/accounting wiring is separate
scope; printed JS is never an accounting source. Trace follows the caller's
context; no model/script routing metadata is added. A custom backend must honor
context and return normally.

Local protocol tests establish offline adapter/QuickJS compatibility, **not live
Gateway compatibility**. Strict-schema provider size/property limits, empty
labels, adversarial IDs and reported cost still require separately approved live
smoke. No consumer/workflow integration is installed by this library change.

## Go payloads and ownership

`DecisionInput.State`, question instructions/descriptions and score legends use
`any`; callers can supply structs, maps, strings and slices directly. Choice
criteria use `map[string]any`, score rubrics use `[]any`. Standard `encoding/json`
semantics apply: `[]byte` encodes as a base64 string, not raw JSON. State,
instructions and non-null descriptions must encode as string/object/array;
only choice descriptions may be null. Decoded opaque numbers are `json.Number`
to preserve large integers and integral exponent/decimal spellings.

Constructors validate but retain caller-owned values (and therefore invoke
custom encoders during validation). `Decide` creates its own validated JSON
snapshot before dispatch, invoking each supplied value's custom encoder once
in that preparation path. Do not mutate inputs concurrently with validation or
`Decide`. Returned legends do not alias mutable input state.

Caller encoding failures return safe `invalid-input` errors with an inspectable
Go cause (`errors.Is`/`errors.As`); custom encoder text is never included in the
error string. Remote/transport/protocol errors never retain remote causes.
Do not log inspected causes or their payloads; the script bridge continues to
expose only its safe classification failure message.
