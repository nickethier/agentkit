# Optional classify capability

Install a consumer-owned model-bound wrapper with `Options.Decider`:

```go
cm, err := codemode.New(tools, codemode.Options{
    Decider: wrapper, // core.Decider; records usage on every return
    ClassificationLimits: codemode.ClassificationLimits{
        MaxActive: 1, MaxCalls: 2, // optional tighter trusted caps
    },
})
if err != nil { /* handle configuration error */ }
// Execute receives JSON {"code":"..."}; marshal it with encoding/json.
```

With nil Decider neither the `classify` global nor its description is installed;
existing tool-only behavior is unchanged. No script-level backend/model selection.
The injected backend is not a chat call and grants no additional tool permissions.

```js
const result = await classify({
  state: "Synthetic incident: a local test request timed out.",
  questions: {
    cause: {
      type: "choice",
      instructions: "Which category best describes this incident?",
      criteria: { timeout: "Request timed out", other: "Another failure" }
    },
    severity: {
      type: "score",
      instructions: "Rate the severity on this rubric.",
      criteria: ["No impact", "Local test failure", "Customer-facing failure"]
    },
    needs_review: {
      type: "noul",
      instructions: "Does this need human review?"
    }
  }
});
return result.answers;
```

State/instructions support strings, objects and arrays. Noul is a probability,
not a boolean; scores can be fractional. Standard output has model/answers/usage
and optional ID/provider. Optional confidence/distributions remain optional,
not inferred certainty. Application thresholds, abstention, human approval and
risk policy are separate: answers neither authorize actions nor execute tools.

Use `JSON.parse` of a JSON-quoted JSON string when injecting fixtures/user data,
not interpolation or object literals (which can treat `__proto__` specially).
Check own keys with `Object.prototype.hasOwnProperty.call`. Exact large integers
must be strings in JS: numeric 9007199254740993 rounds to 9007199254740992, while
`"9007199254740993"` remains exact. Native Go RawMessage preserves numeric tokens.
Unknown envelope/question fields, including model/provider/session/trace/user
routing fields, reject; arbitrary keys inside state/descriptions remain data.

## Scheduling, limits and cancellation

Host defaults per script, not OpenRouter protocol limits:

| Limit | Default |
| --- | --- |
| Active classifications | 4 |
| Admitted classification calls, including queued | 64 |
| Questions per call | 1–32 |
| Serialized input per call | 1 MiB |
| Serialized result per call | 2 MiB |
| Shared active tool + classification calls | 16 |
| Shared pending tool + classification calls | 1,024 |

Choice maps must be nonempty. Zero Go configuration means default; positive values
can only tighten each ClassificationLimits cap. Scripts cannot raise limits.
Classification admission is consumed before dispatch and is not refunded on
backend failure. Invalid inputs do not consume it. Per-kind FIFO scheduling
skips blocked classifications so an eligible tool can bypass a class head-of-line
block without overtaking earlier tools; classifications remain FIFO too.

Invalid input/backend/invalid result rejects a Promise, with no partial envelope.
`try/catch` and `Promise.allSettled` work for both classifications and tools:

```js
try { await classify(input); } catch (e) { text("caught"); }
const settled = await Promise.allSettled([classify(input), tools.echo({value:"ok"})]);
return settled.map(x => x.status);
```

Return/exit/throw/cancellation ends the script, cancels active calls and discards
queued/unawaited promises. Custom tools/Deciders must honor context and return
normally; Go callbacks ignoring context cannot be forcibly stopped and may finish
(and account usage) after Execute returns. Do not infer accounting from printed
output: caught failures and unprinted answers still consume provider tokens.

Existing session totals do not automatically gain inner-call usage in this library-only change. Consumers must not install `Options.Decider` in budget-enforced sessions until their wrapper connects accounting and admission to the session's budget owner; that wiring is separate scope.

The consumer wrapper must inspect returned Usage even on errors and record safe
metadata through caller context, never raw state/instructions/criteria/answers in
logs/traces. Usage (even present cost) is only a lower bound across unreported
attempts. There is no library session-budget wiring or model/script routing.
Local TLS/real-QuickJS tests do not establish live Gateway schema compatibility.

# Catalog mode

Pass a `catalog.Catalog` instead of a tool list when there are too many tools to
list in the description. Scripts can still call every tool in the catalog, but
they find tools by search instead of reading a full listing.

```go
root, err := catalog.New([]catalog.Group{
    {Name: "prom", Description: "Prom metrics.", Tags: []string{"metrics"}, Tools: promTools},
    {Name: "batch", Description: "Batch container platform.", Tools: batchTools},
})
if err != nil { /* handle configuration error */ }
// A subagent sees only its view; hidden tools cannot be searched, described, or called.
view := root.Filter(catalog.InGroups("prom"))
cm, err := codemode.New(nil, codemode.Options{Catalog: view})
```

Passing both tools and `Options.Catalog` is an error. `InlineBudget` is ignored.
The description keeps the script contract, then lists each group with its tool
count and the first line of its description (cut to 200 characters), plus
TypeScript declarations of the two discovery globals:

- `searchTools(query, {limit?, kind?})` ranks groups and tools. It returns up to
  5 matches by default (max 20); `kind` is `"group"`, `"tool"`, or `"any"`. Tool
  matches carry a one-line `signature` when it fits in 300 characters.
- `describeTools(ids, {detail?})` returns TypeScript declarations for up to 10
  tool or group ids. `detail` is `"full"` (default) or `"summary"`. A result
  over 64 KiB of JSON rejects.

A tool's `id` is the identifier scripts call it by (`tools[id]`): its catalog
name with characters outside `[A-Za-z0-9_$]` replaced by `_`, so `k8s.get`
becomes `k8s_get`. A group's `id` is its name. `describeTools` also accepts raw
catalog tool names and drops ids that resolve to the same entry.

```js
const [m] = await searchTools("prom time series", {kind: "tool"});
const [d] = await describeTools([m.id]);
text(d.declaration);
return await tools[m.id]({q: "name,requests,:eq"});
```

Rejections are Errors with a `code`:

| Code | Meaning |
| --- | --- |
| `INVALID_QUERY` | Empty or oversized query, or an invalid option |
| `LIMIT_EXCEEDED` | `limit` over 20, or more than 10 ids |
| `NOT_FOUND` | An id names no tool or group in the view |
| `RESULT_TOO_LARGE` | The `describeTools` result exceeds 64 KiB |
| `SCHEMA_VALIDATION_FAILED` | A tool call's arguments failed the tool's schema; the tool did not run |

Discovery calls run synchronously and do not count toward the 16 active or 1024
pending call limits. `ALL_TOOLS` and `describeTool` are not defined in catalog
mode. Other tool failures reject as in eager mode, with no `code`.

# Running scripts directly: Execute

The codemode tool (`codemode.New`) wraps `Execute` in ToolMode. Hosts that
need more control, such as `harness/inproc`, call `codemode.Execute` with a
`Script`:

```go
m := codemode.NewManifest(codeExecID, source, bindings, cat, codemode.ManifestState{KV: true, Blobs: true, Revision: head}, seed, clockStart, deadline, limits)
res, err := codemode.Execute(ctx, codemode.Script{
    Manifest: m,
    Mode:     codemode.AgentMode,
    Bindings: bindings,          // codemode.ToolBindings(tools), codemode.ClassifyBinding(...)
    Catalog:  cat,               // nil: ALL_TOOLS and describeTool over the tool bindings
    Output:   schema,            // *OutputSchema behind agent.output; nil accepts any value
    Cancel:   cancelCh,          // AgentMode cancellation with a grace deadline
    Journal:  j, Stream: codeExecID + "/code", // optional: durable run
    KV:       kv,                // state.KV behind store and load; nil installs neither
    Blobs:    blobs,             // state.Blobs behind blob.write and blob.read; nil installs no blob
    Clock:    time.Now,
})
```

| Type | Role |
|---|---|
| `Script` | One run: manifest, mode, bindings, catalog, output schema, cancel channel, optional journal and stream, clock, optional `KV` and `Blobs` |
| `Manifest` | Everything the run depends on besides its deliveries: `CodeExecutionID`, `Source`, `SourceSHA256`, `HostAPIVersion`, `QuickJSVersion`, `CatalogHash`, `Seed`, `ClockStart`, `Deadline`, `Limits`, `StateRevision`. `NewManifest` derives the hashes and versions from the current build and records the effective limits with defaults filled. Its `ManifestState` says which state stores the script has (they are part of `CatalogHash`) and the KV revision it starts from |
| `Binding` | An async host function at `Path` (`tools.<id>`, `classify`, or the hidden agent bindings from `AgentBindings`), with `Kind` (the blob kinds and the `__blob` namespace are reserved for the bindings `Script.Blobs` installs), `Target`, declared `Effects` (`ReadOnly`, `Idempotent`), an optional `Admit` budget hook and `Call`. `OperationID(ctx)` gives `<CodeExecutionID>#<ordinal>` inside `Admit` and `Call`, for use as an idempotency key. Tool bindings take the effects their tool declares; see [Tool effects](#tool-effects) |
| `Result` | `OK`, `Return` (transport-encoded return value; nil for undefined and in ToolMode), `Console`, `Error`, `Completion` (AgentMode, successful scripts only), `Ops` (one `OpSummary` per queued op) and `PendingAtEnd` |
| `RuntimeLimits` | `MemoryLimit` (256 MiB), `MaxStackSize` (10,000 slots), `MaxOutputBytes` (8 MiB), `MaxOpResultBytes` (4 MiB), `MaxConcurrent` (16), `MaxPending` (1024), `Value` (argument bounds), `Classification`, `State` (see [State](#state-store-and-load)). Zero fields take the defaults; `ValidateRuntimeLimits` checks limits up front |

A script failure is reported in `Result`. `Execute` returns an error for an
invalid script or limits, and in AgentMode for a cancellation
(`*CancelledError`, with the calls left unsettled, or `ErrReplayCancelled`
during replay), `ctx` ending, a journal
failure, or a code stream it refuses to replay (`*ReplayError`). With an
error, the returned `Result` is partial: `Console` and `Ops` as far as the
run got. Every live `Admission` is finished before `Execute` returns.

A tool result over `MaxOpResultBytes` is cut on a UTF-8 boundary with a
`[... truncated: N of M bytes omitted]` marker and delivered as a string;
the op summary records `Truncated` and `OriginalBytes`. Error messages are
external data too: a binding's error or admission refusal over
`MaxOpResultBytes` is cut the same way before it is journaled or delivered,
keeping its `e.code`.

# State: store and load

With `Options.KV` (the codemode tool) or `Script.KV` (`Execute`) set, a
script in either mode gets two synchronous globals over a session's
`state.KV`:

```js
store(key, value) // keeps a JSON value under key; store(key, undefined) deletes it
load(key)         // a fresh, mutable copy of the value, or undefined
```

The script reads the map at `Manifest.StateRevision`, the KV's head when the
script started (the codemode tool reads `Head` for each call). Its `store`
calls are buffered: `load` sees them at once, other scripts do not. They are
not ops: they take no ordinal and write no code stream event.

**Commit rules.**

- When the script ends successfully and changed something, its changes are
  committed as one `state.Commit` at its base revision, with canonical
  (RFC 8785) values. The commit ID is the `CodeExecutionID` in AgentMode, so
  a resumed run retries the same commit, and a fresh random ID for each
  ToolMode script, so two codemode tool calls from the same base cannot both
  commit even when their changes match.
- A failed, timed-out or cancelled script never commits; its writes are
  discarded.
- If another writer committed since the script started, the commit loses the
  compare-and-set and the script fails with `KV_CONFLICT: state changed
  during the script; its store() writes were discarded` (`Completion` is
  dropped).
- Any other commit failure, and a failure to read the map at the start, ends
  `Execute` with a `*StateError` (`Op: "commit"`, `"load"`; `"head"` for the
  codemode tool's `Head` read).
- In AgentMode the commit runs immediately before the record that carries
  `code.completed`, after the result is fixed. A successful script has no
  effectful call left running, so that record only abandons read-only calls
  and ends the stream. If the process stops between the commit and that
  record, the resumed run replays from the same base revision to the same
  writes, and its commit is an identical retry that succeeds without adding
  a revision.
- If a cancel arrives on that resume before `code.completed` is written, the
  stream ends `code.cancelled` with the commit applied. The script had
  already ended successfully.
- If the resume finds the stream `ReplayIncompatible` instead (the bindings,
  catalog or a version changed), the host ends the turn as a script error
  (inproc: "tools changed during a restart") with the commit applied, so
  that script's `store()` writes persist although it is reported as failed.
- A stream already closed by `code.completed` or `code.cancelled` returns its
  recorded outcome without reading the KV, so it stays readable after old
  revisions are gone.

A `Script` whose `Manifest.StateRevision` is not 0 without a `KV` is
invalid.

**Limits** (`RuntimeLimits.State`; positive values may only tighten):

| Limit | Default | Refusal |
|---|---|---|
| Key | 1–1,024 bytes of valid UTF-8, no control characters | `INVALID_KEY` |
| One value (canonical JSON) | 256 KiB (`KVValueBytes`), and at most `Value.Bytes` | `KV_LIMIT_EXCEEDED` |
| All values in the scope | 1 MiB (`KVTotalBytes`) | `KV_LIMIT_EXCEEDED` |
| Keys in the scope | 10,000 (`KVKeys`) | `KV_LIMIT_EXCEEDED` |

A refused `store` throws an Error with that `e.code` and changes nothing.
A value the transport codec refuses for another reason throws its
`INVALID_VALUE` TypeError. `load` with a non-string key throws
`INVALID_KEY`; any other key with no value returns `undefined`.

The description gains a `State:` section when `Options.KV` is set. Its
limits, and those the codemode tool runs scripts under, are
`Options.StateLimits` (zero fields take the defaults; positive values may
only tighten them).

# Blobs: blob.write and blob.read

With `Options.Blobs` or `Script.Blobs` set, a script in either mode gets a
`blob` global over a session's `state.Blobs`:

```ts
interface BlobRef { id: string; size: number }
declare const blob: {
  write(data: unknown): Promise<BlobRef>;   // string → UTF-8; anything else → canonical JSON
  read(id: string, opts?: { as?: "text" | "json" }): Promise<unknown>;
  read(id: string, range: { offset: number; length: number }):
    Promise<{ data: string; offset: number; nextOffset: number; size: number; eof: boolean }>;
};
```

- **Content addressed.** `write` stores a string as its UTF-8 bytes and any
  other value as its canonical (RFC 8785) JSON, and returns
  `{id: "sha256:<hex>", size}`. The same bytes always get the same id.
  `write(undefined)` rejects with a TypeError.
- **Whole reads.** `read(id)` returns the blob as a string; `read(id, {as:
  "json"})` returns it parsed, with keys in canonical order.
- **Ranges.** `read(id, {offset, length})` returns up to `length` bytes from
  `offset` as text, ending at the last character boundary that fits, with
  `nextOffset` for the next chunk and `eof` when it reaches the end. `offset`
  must be 0, the size, or the first byte of a character; `offset` equal to
  the size returns `data: ""` and `eof: true`.
- **Scoped.** A script reads only blobs its scope wrote or was granted
  (`state.Provider.Grant`); any other id is `BLOB_NOT_FOUND`.
- **Ops.** Each call is an op (`blob.write` or `blob.read` in `OpSummary.Kind`
  and the code stream) on the shared concurrency and pending limits. Blob
  bindings are not tools: they are absent from `ALL_TOOLS`, `describeTool`
  and discovery, and `CatalogHash` covers them by its `blobs` flag, not as
  bindings.
- **Journal.** A write is `Idempotent` with `OmitArgs`: `code.op.started`
  records only the `argsHash` of its data, and its settlement holds the
  small `{id, size}`. A read is `ReadOnly` and settles as an external
  outcome (see [External outcomes](#external-outcomes)) whose locator is
  `{id, offset, length, as}` (`as` is `"text"`, `"json"` or `"range"`; a whole
  read has offset and length 0), so blob bytes never enter the journal.
  Replay recomputes the value from the store; a blob that is gone or bytes
  that differ end `Execute` with a `*StateError` (`Op: "resolve"`).
- **Data path.** `write` sends its data through the binding path
  (`JSON.stringify`, canonicalized by the host), not the transport codec,
  which is much slower on megabytes of text.

| Limit | Default | Refusal |
|---|---|---|
| One write (encoded bytes) | 4 MiB (`BlobWriteBytes`), and at most `Value.Bytes` | `BLOB_TOO_LARGE` |
| One whole read | 1 MiB (`BlobReadBytes`), and at most `MaxOpResultBytes` | `BLOB_TOO_LARGE`; read it in ranges |
| One range `length` | 1 to the read limit | `BLOB_RANGE_INVALID` |

| `e.code` | Meaning |
|---|---|
| `BLOB_NOT_FOUND` | No readable blob with this id in the scope |
| `INVALID_BLOB_ID` | The id is not `"sha256:"` + 64 lowercase hex |
| `BLOB_TOO_LARGE` | A write or whole read over its limit |
| `BLOB_RANGE_INVALID` | A bad `offset` or `length`, an offset inside a character, or a first character longer than `length` |
| `NOT_TEXT` | The bytes read are not valid UTF-8 |
| `NOT_JSON` | An `as: "json"` read of bytes that are not a supported JSON value |

Data that is neither a string nor a JSON value (a function, say) rejects with
`INVALID_VALUE`. A store failure during a live call rejects with `blob store
unavailable` and no code; the call can be retried. The description gains a
`Blobs:` section when `Options.Blobs` is set.

The read limit counts blob bytes, but the result is the JSON-escaped text
(plus the `{data, offset, …}` envelope for a range). A read whose result
exceeds `MaxOpResultBytes` rejects with `result too large` and no `e.code`.
With the default limits only text dominated by control characters, which
escape to up to six bytes each, can hit this; with `MaxOpResultBytes` tightened to
`BlobReadBytes` or below, a full-length chunk of plain text hits it too.

# AgentMode

`AgentMode` is the harness mode. It differs from ToolMode in four ways: the
return value is recorded, not printed; the `agent` global exists; script
options (`// @options:`) are not read; and calls the script leaves pending
when it ends follow the end-of-script rules below. The model-facing contract
is `codemode.Description(tools, opts, codemode.AgentMode)`.

## agent.complete and agent.output

```js
agent.complete(output)   // records output as the task result; returns a frozen copy
agent.output.schema      // frozen copy of the output schema, or undefined
agent.output.validate(v) // {valid, issues}, without completing
```

**Return versus completion.** `return value` records `Result.Return`; the
harness shows it to the model as the turn's observation. It never completes
the task. `agent.complete(value)` records a completion intent, encoded
through the bounded transport codec; the task completes only when the script
then ends successfully. Completing with no argument records `null`.

| Case | Behaviour |
|---|---|
| First `agent.complete(x)` | Stores the intent and returns a deep-frozen decoded copy |
| Second `agent.complete` | Throws an Error with `code: "COMPLETION_ALREADY_REQUESTED"` |
| Async host call after the intent | Rejects with `COMPLETION_ALREADY_REQUESTED`; it uses an ordinal but never starts. Synchronous intrinsics (`text`, `console`, `agent.output.validate`, discovery) still work |
| Script ends successfully | `Result{OK: true, Return, Completion}` |
| Script throws after the intent | `Result{OK: false}`; the intent is discarded |
| `exit()` | Ends successfully and keeps an existing intent |

## agents.*

`codemode.AgentBindings(spawn, result, cancel)` returns the three bindings
behind subagents, with kinds `agent.spawn`, `agent.result` and
`agent.cancel` (`KindAgentSpawn`, `KindAgentResult`, `KindAgentCancel`;
each Target equals its Kind). They work only in AgentMode and only as a
complete set. The prelude installs them out of the script's reach and builds
`agents` on top of them:

```js
const h = await agents.spawn({task, context, tools, output, limits}); // {id}, frozen
const r = await h.result();      // the AgentResult envelope
await h.cancel("reason");        // resolves once the child has stopped
const r2 = await agents.dispatch(request); // spawn, then result
```

The host decides what the bindings do; codemode fixes only their shapes and
effects.

| Binding | Effects | Value |
|---|---|---|
| `agent.spawn` | idempotent | `{"id": childID}` |
| `agent.result` | read-only | `{"result": envelope}`, or `{"error": {code, message, childId, childCode}}` for a child that failed or was cancelled |
| `agent.cancel` | idempotent | anything; `null` by convention |

`result()` resolves with `result` and throws an `Error` built from `error`,
with `e.code`, `e.childId` and `e.childCode`. A binding rejection means the
host could not tell the child's outcome; the script sees it as a plain
rejection.

**Children are scoped to the script.** A handle is open from its spawn until
its `result()` or `cancel()` delivers a value. A script that ends with an
open handle, by `return`, `agent.complete` or `exit()`, fails with
`Error: CHILDREN_PENDING: children not awaited or cancelled: <ids>`, which
discards any completion intent. A `result()` still running at the end is a
read-only call, so it is abandoned and its handle stays open. The host
cancels the children of a failed script.

Recovery retries an interrupted spawn, result or cancel under its original
operation ID, so the host must make spawn reattach the child that operation
created. `Options.Agents` adds the `agents` declarations and rules to an
AgentMode description.

## End-of-script rules

When the script settles, the runtime records which calls it was still
waiting on (queued, or started and not yet delivered) and fixes the
verdict:

| Call state at end | Outcome |
|---|---|
| Queued, never started | Dropped. A dropped effectful call fails the script and is reported in `PendingAtEnd` as not run, so `tools.write(); return agent.complete(x)` fails instead of silently skipping the write |
| Started in the record that ended the script, never invoked | Abandoned (`not_launched`); an effectful one is reported in `PendingAtEnd` as not run |
| Running, read-only (`classify`, read-only tools) | Its context is cancelled and a late result is discarded (`script_ended`); reported only in `Ops` |
| Running, effectful (every other call, idempotent ones included) | The script **fails**. The runtime waits until `Manifest.Deadline` (or until `ctx` ends) for the call to settle and records its outcome; a call still running at the deadline is cancelled and reported as `unknown` |

Any entry in `PendingAtEnd` fails the script, even if it later settled.
Await every tool call before the script ends.

`Manifest.Deadline` interrupts running JavaScript and bounds each call from
its launch. Dequeues and admissions are not cut short; instead the deadline
is checked at each record boundary, so once it has passed no new call starts
and the script ends with `script timed out`. Replay does not consult wall
time; the deadline applies once a resumed run continues live. That includes
the JavaScript after the last recorded outcome, which the crashed run never
provably finished: it runs under the deadline, so a resumed run whose
deadline has passed times out there instead of running it.

## Determinism

In AgentMode everything a script can observe is a function of its manifest
and its journaled deliveries, so a journaled run replays exactly.

- **Virtual clock.** `Date.now()`, `new Date()` and `Date()` return
  `Manifest.ClockStart` until the first delivery, then the timestamp of the
  record that delivered the latest outcome. The clock never moves backwards.
- **UTC.** `Date` is replaced by a wrapper that never reads the host time
  zone. Component construction uses `Date.UTC`; an ISO date-time without an
  offset parses as UTC; other strings parse as if prefixed with `UTC` or are
  `NaN`; local getters, setters, `getTimezoneOffset` (0), `toString` and the
  `toLocale*` family use UTC. `Date.prototype.constructor` is the wrapper, and
  the native constructor is never exposed.
- **PRNG.** `Math.random` is sfc32 seeded from `Manifest.Seed`.
- **Removed globals.** `WeakRef` and `FinalizationRegistry` are deleted
  because they expose garbage-collection timing. `Atomics` and
  `SharedArrayBuffer` stay; there are no workers.
- **Stack limit.** `MaxStackSize` (default 10,000 QuickJS stack slots, about
  one per plain call frame) turns deep recursion into a catchable
  `InternalError: stack overflow` instead of exhausting the Go stack.

ToolMode keeps the native `Date` and `Math.random`.

## Durable runs, replay and recovery

With `Script.Journal` and `Script.Stream` set, an AgentMode run writes its
code stream: every call start before the binding runs, every outcome before
the script sees it, and the script's end (`code.completed` or
`code.cancelled`). ToolMode scripts cannot be journaled. Event kinds,
payloads and record shapes are in
[`agent/journal/README.md`](../journal/README.md#code-stream-codeexecidcode).

`Execute` on a stream that already holds records resumes it:

- **Closed stream.** `code.completed` returns the recorded `Result`, and
  `code.cancelled` its `*CancelledError`, without running the script.
- **Open stream.** The manifest must match the current build:
  `HostAPIVersion`, `QuickJSVersion` and `CatalogHash` (catalog revision,
  binding paths, kinds, targets and effects, and group member order). A mismatch is
  `*ReplayError{Code: ReplayIncompatible}`. Otherwise the script runs again
  and each recorded outcome is delivered at its recorded position; nothing is
  invoked or admitted for recorded starts. A record the script cannot have
  produced is `*ReplayError{Code: ReplayDiverged, Record: seq}`, including
  a `code.op.started` whose recorded `effects` differ from the binding's.
- **Recovery.** After the last record, calls started but never resolved are
  handled in one recovery record. While the script runs, a read-only or
  idempotent call (`classify`, or a tool that declares those effects) is
  admitted and invoked again as a new attempt under the same operation ID.
  Every other call may have run, so it is never run again: it rejects with
  `e.code === "OPERATION_INTERRUPTED"` and
  `e.message === "interrupted by a restart; it may have partially run"`. If
  the script had already ended, the recovery record finishes it with
  `code.completed`. The run then continues live.

### External outcomes

A binding whose results are large, or already stored elsewhere, can keep
them out of the journal. It returns `Outcome{Value: v, External: locator}`
and sets `Binding.Resolve`. A durable run journals `locator` as the
`code.op.settled` `external` field, with `valueSha256` and `valueBytes` of
`v`, instead of `value`. On replay, `Resolve(ctx, locator)` must return
exactly `v`; a resolver error, or bytes whose SHA-256 or length differ, ends
`Execute` with a `*StateError` (`Op: "resolve"`) and writes nothing, so
resuming later may succeed. An external record whose binding has no
`Resolve` is `ReplayDiverged`. A ToolMode or unjournaled run delivers `v`
as usual.

`External` requires `Value`, not `Text`. An external outcome from a binding
without `Resolve`, or with no `Value`, rejects with `binding returned an
external outcome without a resolver`. One whose `Value` exceeds
`MaxOpResultBytes` rejects with `result too large`; it is never truncated.

`Binding.OmitArgs` keeps a call's arguments out of the journal:
`code.op.started` records `argsHash` only, on the first attempt and on
recovery retries.

## Tool effects

A tool declares its effects by implementing `core.EffectfulTool`
(`Effects() core.ToolEffects`). A host can declare them on a tool it did not
write with `core.WithEffects(tool, effects)`, which keeps the tool's
`core.EffectfulTool` capability. `core.ToolEffects` is
an alias of `core.ToolEffects`.

| Declared | Meaning | Interrupted by a restart while the script runs | Running at script end |
|---|---|---|---|
| nothing (zero value) | May be an unsafe write | Rejects `OPERATION_INTERRUPTED`; never run again | Fails the script |
| `ReadOnly` | Does not modify its environment | Invoked again as a new attempt under the same operation ID | Cancelled and abandoned; the script can still succeed |
| `Idempotent` | Repeating a call with the same arguments has no further effect | Invoked again as a new attempt under the same operation ID | Fails the script, like any effectful call |
| `blob.write` (`Idempotent`) | Stores content-addressed bytes; a repeat stores nothing new | Invoked again as a new attempt | Fails the script, like any effectful call |
| `blob.read` (`ReadOnly`) | Reads the scope's blobs | Invoked again as a new attempt | Cancelled and abandoned |

A retry carries the same arguments and the same `OperationID(ctx)`, so a
tool that needs an idempotency key can use the operation ID as that key. A
tool declared `Idempotent` must actually tolerate the repeat: recovery cannot
tell whether the interrupted attempt ran.

The catalog reads a tool's effects once at registration, as it does the
schema, and its wrapped tools report them. `ToolBindings` copies them into
`Binding.Effects`; every `code.op.started` journals them.

**Effects are pinned by the manifest.** `CatalogHash` covers each binding's
effects, so a tool whose declared effects change between a crash and the
resume (in either direction) makes the open stream `ReplayIncompatible`:
nothing replays or retries under the new claim, and the harness ends the turn
as a script error. Recovery never mixes the effects a call started with and
the effects the current build declares.

MCP tools declare effects only when their server is configured with
`mcp.ServerConfig.TrustEffectHints`; see `agent/mcp`.

**Cancellation.** A `CancelRequest{GraceDeadline}` on `Script.Cancel` stops
admissions, launches and deliveries; calls started but not invoked are
abandoned; running calls may finish until the grace deadline. A request
that arrives while the script's JavaScript is running (a CPU-bound loop or
continuation) interrupts the VM at once, so the script cannot hold off the
cancellation. The stream ends with `code.cancelled` listing calls still
unsettled, and `Execute` returns `*CancelledError`. A request that arrives
while a resumed run is still replaying, before it continues live, abandons
the replay instead (a replayed continuation a crash cut off may spin
forever): `Execute` returns `ErrReplayCancelled` without writing anything
or invoking anything, and the caller closes the open stream. `ctx` ending is different: it means the host is
stopping, and nothing more is written.
