# agent/harness

`harness` is the agent-execution contract. A caller hands a `Harness` an
`Request` and later collects an `Result` or an
`*ExecutionError`. The package holds only the contract and imports only
the standard library. `harness/inproc` is the in-process, journal-durable
implementation.

The durable record behind `inproc` is described in
[`agent/journal/README.md`](../journal/README.md); the script runtime is
described in [`agent/codemode/README.md`](../codemode/README.md).

## Contract

```go
type Harness interface {
    Start(ctx context.Context, req Request) (Execution, error)
    Resume(ctx context.Context, executionID string) (Execution, error)
    Cancel(ctx context.Context, executionID, reason string) error
    Status(ctx context.Context, executionID string) (Status, error)
}

type Execution interface {
    ID() string
    Wait(ctx context.Context) (Result, error)
}
```

- `Start` creates or reattaches the execution named by `req.ExecutionID`.
  Repeating it with an equivalent request returns the same execution; a
  different request fails with `ErrExecutionConflict`. Only a request that
  creates an execution must be admissible on the current host (inproc: granted
  tools in the catalog, a supported output schema), so an accepted request
  reattaches even after the host's tools change.
- `Resume` reattaches an existing execution, or returns `ErrNotFound`.
- `Cancel` asks the execution to stop and records `reason`.
- `Status` reports the current state without blocking.
- `Wait` blocks until the execution is terminal, the harness stops it, or
  `ctx` ends. It never returns a partial `Result`. A terminal failure is
  an `*ExecutionError`; the execution is finished. The caller's `ctx`
  error means only that this `Wait` call stopped. It says nothing about the
  execution's state: the execution may still be running or may already be
  finished, so check `Status`. An implementation's closed-harness error
  (inproc's `ErrClosed`) or an infrastructure error such as a failed journal
  append means the owner stopped without a terminal event, leaving the
  execution `INTERRUPTED` and resumable. Callers resume after these rather
  than treating the execution as done. Once the execution is finished,
  `Wait` returns its outcome even if `ctx` has also ended. Each call returns
  its own copy of the result and error, so changing one does not affect
  other callers.

`harness.Run(ctx, h, req)` calls `Start` and then `Wait`, for callers that
need no handle.

Execution IDs are assigned by the caller and must match
`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`. The prefix `c-` is reserved for child
executions. `ValidExecutionID` checks both rules.

A child execution's ID is assigned by its parent:
`ChildExecutionID(parentOpID)` is `c-` followed by the first 32 hex digits
of the SHA-256 of the dispatch operation's ID (`<codeExecID>#<ordinal>`).
The same operation always yields the same child ID, which is how a parent
reattaches its children after a restart. `ValidChildExecutionID` checks the
form. A request with `ParentExecutionID` set must use a child ID, and a
request without one must use a caller ID; `inproc` refuses any other
combination as `INVALID_AGENT_REQUEST`. `Resume`, `Cancel` and `Status`
accept both forms.

### Request

| Field | Meaning |
|---|---|
| `ExecutionID` | Caller-assigned, stable ID |
| `ParentExecutionID` | Set by a parent harness, together with a child `ExecutionID`; empty for a root |
| `Task` | What the agent must do; required |
| `Context` | JSON data shown to the model as untrusted input |
| `Tools` | `ToolGrant{All, Names}`: the tools the agent may call, drawn from the harness catalog |
| `Output.Schema` | JSON Schema the completion must satisfy; empty accepts any value |
| `Output.RequiredArtifacts` | Not implemented yet; a non-empty map returns `ErrUnsupported` |
| `Limits` | Per-execution limits; a zero field takes the harness default |

`Limits` fields: `MaxTurns`, `MaxCorrections`, `MaxModelCalls`,
`MaxInputTokens`, `MaxOutputTokens`, `MaxWallTime` (absolute, from creation)
and `MaxScriptDuration` (absolute, from each script's start).

`MaxModelCalls`, `MaxInputTokens` and `MaxOutputTokens` bind each execution
on its own, whether or not a shared `Budget` tree has room left; the tree adds
the shared quota on top. `MaxModelCalls` counts every admitted model call:
completion attempts (reissues included) and `classify()` admissions (recovery
retries included). `MaxInputTokens` refuses a call whose input estimate does
not fit what earlier calls used: a call that succeeded with usage counts the
input it reported, and any other admitted call (failed, interrupted by a
restart, abandoned or cancelled) counts at least its input estimate, since
it may have been billed without reporting it. `MaxOutputTokens` lowers each
completion's output cap to what is left and refuses calls once reported output
reaches it. A refused completion ends the execution `BUDGET_EXCEEDED`; a
refused `classify()` rejects in the script with `e.code === "BUDGET_EXCEEDED"`.
These counts are rebuilt from the journal on resume.

`Result` carries `Output` (the completion), `Artifacts` (empty for now)
and `Metadata`: execution and parent IDs, `StartedAt`, `CompletedAt`,
`Turns`, `Usage` (`ModelCalls`, `InputTokens`, `OutputTokens`) and
`ReissuedModelCalls`, the number of model calls sent again after a crash,
which the provider may have served twice.

## Child-harness rules

Any implementation is a valid top-level harness. A durable parent may use a
`Harness` as its child harness only if the implementation also guarantees:

1. `Start` is idempotent by `ExecutionID`. The parent derives the child ID
   deterministically from its dispatch operation.
2. A terminal result stays retrievable by ID after the parent restarts.

A durable parent that loses a child that breaks these rules (for example, a
session without persistence) moves to `NEEDS_RECONCILIATION` instead of
starting the child again. `inproc` meets both rules whenever its journal is
durable.

## States

| State | Terminal | Meaning |
|---|---|---|
| `RUNNING` | no | An owner in this process is running the execution |
| `INTERRUPTED` | no | Not terminal, and no owner in this process: the process crashed or `Close` was called. `Resume` continues it |
| `COMPLETED` | yes | The agent completed with output that satisfied the schema |
| `FAILED` | yes | `Status.Err` holds the cause |
| `CANCELLED` | yes | `Cancel` was recorded; `UncertainOps` lists calls whose outcome is unknown |
| `NEEDS_RECONCILIATION` | yes | A child's outcome was lost; `Status.Err` has code `NEEDS_RECONCILIATION`. An operator must reconcile it |

There is no observable "created" state: `Start` creates and starts in one
step.

`Status` holds `ExecutionID`, `State`, `Turn`, `Usage`, `UncertainOps`
and `Err`. An `OpRef` identifies an operation by `ID`
(`<execID>/t<turn>#<ordinal>`), `Kind`, `Target` and `ArgsHash`.

## Errors

Sentinel errors:

| Error | When |
|---|---|
| `ErrNotFound` | The ID was never created (also returned by `Resume`, `Cancel` and `Status` for an ID that is neither a valid caller ID nor a valid child ID) |
| `ErrExecutionConflict` | `Start` with an ID whose existing request differs |
| `ErrUnsupported` | The request uses a feature the harness does not implement (`RequiredArtifacts`) |
| `inproc.ErrClosed` | The harness was closed; `Start` and `Resume` refuse work, and `Wait` on an unfinished execution returns it |

Execution failures are `*ExecutionError{ExecutionID, Code, Message,
Retryable}`. `Error()` renders `"<code>: <message>"`. `Message` is sanitized
and safe to show to the caller.

| Code | Constant | Meaning | Produced by `inproc` |
|---|---|---|---|
| `INVALID_AGENT_REQUEST` | `CodeInvalidRequest` | The request was refused: bad ID, empty task, invalid context JSON, negative limits, ungranted or unknown tools, or an invalid output schema. `Start` returns most of these directly without creating the execution | yes |
| `MODEL_PROVIDER_FAILED` | `CodeModelProviderFailed` | A model call failed. `Retryable` is true for a provider error; false for an unusable response (bad tool-call IDs, refusal or unknown stop reason) | yes |
| `OUTPUT_VALIDATION_FAILED` | `CodeOutputValidation` | The completion never satisfied the schema before corrections ran out | yes |
| `BUDGET_EXCEEDED` | `CodeBudgetExceeded` | Model-call, token or ledger budget exhausted, or a request could not be estimated | yes |
| `CONTEXT_LIMIT` | `CodeContextLimit` | The conversation or turn feedback exceeds its limit | yes |
| `EXECUTION_TIMEOUT` | `CodeTimeout` | `MaxWallTime` elapsed. A script that passes its own deadline fails only that turn | yes |
| `EXECUTION_CANCELLED` | `CodeCancelled` | Stopped by `Cancel`; `Message` is the cancel reason | yes |
| `REPLAY_DIVERGED` | `CodeReplayDiverged` | Recovery found a code stream the same build cannot reproduce: a host determinism bug | yes |
| `TURNS_EXCEEDED` | `CodeTurnsExceeded` | `MaxTurns` reached | yes |
| `CORRECTIONS_EXCEEDED` | `CodeCorrectionsExceeded` | `MaxCorrections` reached | yes |
| `CHILDREN_PENDING` | `CodeChildrenPending` | Completion attempted while child executions run | reserved |
| `NEEDS_RECONCILIATION` | `CodeNeedsReconciliation` | Child outcomes were lost and need an operator | yes |
| `INTERNAL_ERROR` | `CodeInternal` | A host fault that fails the same way on every attempt, such as journaled script limits the runtime rejects; resuming cannot help | yes |

## inproc.Harness

`inproc.New(cfg)` validates the configuration, fills defaults and returns a
`*inproc.Harness`. Each execution's state is a fold over its session stream
in the journal; `Resume` rebuilds state only from that stream.

```go
h, err := inproc.New(inproc.Config{
    Completer:  completer,                                  // required
    Model:      "model-id",                                 // required
    Journal:    j,                                          // required, e.g. journal.OpenFile(dir)
    Accounting: budget.ConservativeOpenAI{FixedOverhead: 64}, // required
    Catalog:    cat,                                        // tools requests may grant
    Ceilings:   harness.Limits{MaxTurns: 20, MaxWallTime: 30 * time.Minute},
})
if err != nil { /* configuration error */ }
defer h.Close()

res, err := harness.Run(ctx, h, harness.Request{
    ExecutionID: "case-42.coord",
    Task:        "Find the failing service.",
    Tools:       harness.ToolGrant{All: true},
    Output:      harness.OutputDefinition{Schema: schema},
})
```

### Config

| Field | Default | Meaning |
|---|---|---|
| `Completer` | required | Serves model calls; see the precondition below |
| `Model` | required | Model ID sent with every call; journaled in `agent.created` |
| `ReasoningEffort` | `""` | Passed through on every call |
| `Decider` | nil | When set, scripts can call `classify()`. Each call is admitted against the execution's own limits, then its budget tree, and charged on every return: a failed or invalid decision is charged the larger of its reported usage and its reservation |
| `Catalog` | nil | The tool catalog. A grant selects a `Filter` view of it, and only those tools are bound into scripts. Granting named tools without a catalog is an invalid request. Tools that declare `core.ToolEffects` are retried after a crash; the rest are not |
| `Journal` | required | Durable store for session and code streams |
| `Budget` | nil | Shared `budget.Tree` ledger for every execution and child. nil gives the harness one internal tree with no token or call limits (so each root is bounded only by its own limits) and the default child limits: depth 2, 4 active children per parent, 8 active per root, 24 total per root. Request limits are enforced per execution either way. A shared tree must have `OutputAllowance` 0, because the harness reserves each call's output cap itself |
| `Accounting` | required | Estimates and charges in admission units. `ConservativeOpenAI` and `ConservativeAnthropic` need a positive `FixedOverhead`. `New` rejects Accounting that cannot estimate a minimal completion, or a minimal decision when `Decider` is set (an error or a negative estimate) |
| `Ceilings` | zero (unbounded) | Host maxima for `Limits`; see clamping below. Negative values are rejected |
| `Runtime` | codemode defaults | `codemode.RuntimeLimits` for every script; rejected by `New` if the runtime would refuse them |
| `Session` | see `SessionLimits` | Bounds on responses, feedback and the assembled request |
| `MaxResponseTokens` | 8192 | Output-token cap sent with each model call, lowered to the remaining `MaxOutputTokens` allowance when that limit is set. Negative is rejected |
| `CancelGrace` | 5s | How long started calls may run after `Cancel` |
| `Clock` | `time.Now` | Stamps journal events and measures deadlines |
| `Seed` | `crypto/rand` | Supplies each script's 16-byte PRNG seed |
| `Children` | nil | `*ChildConfig`; enables `agents.*` (see Children). nil leaves it out of every script |
| `State` | nil | `state.Provider` for each execution's state scope, named by its execution ID. When set, scripts get `store`/`load` and `blob` (see [State](../codemode/README.md#state-store-and-load)), the prompt describes them under `Runtime.State` limits, and each script reads the KV at its head when its `agent.code.started` is journaled. nil: scripts get no store/load or blob |

**Completer precondition.** The `Completer` must honour `ctx` cancellation
and `CompleteParams.MaxRetries` (the harness sends 0), and must bound its own
response buffering to `Session.MaxResponseBytes`. The harness checks the size
of what it receives but cannot bound what the provider buffers first.
`openai.WithMaxResponseBytes` / `anthropic.WithMaxResponseBytes` does this.

### SessionLimits

Zero fields take these defaults.

| Field | Default | Bounds |
|---|---|---|
| `MaxResponseBytes` | 1 MiB | Streamed model response (text and thinking bytes, and delta count) |
| `MaxSourceBytes` | 256 KiB | One script's source |
| `MaxToolIDBytes` | 256 | A tool-call ID |
| `MaxFeedbackBytes` | 64 KiB | Journaled feedback per turn |
| `MaxObservationBytes` | 32 KiB | Observation text; a larger observation becomes a correction asking for a smaller value |
| `MaxConversationBytes` | 4 MiB | JSON-encoded `CompleteParams`; over it fails with `CONTEXT_LIMIT` |

The effective `SessionLimits` and `MaxResponseTokens` are journaled in
`agent.created`, so a resumed execution runs under the values it started
with even if the host configuration changed.

### Limits and ceilings

Request limits are clamped field by field when the execution is created, and
the clamped values are journaled:

- a zero request field takes the ceiling;
- a request field above the ceiling is lowered to it;
- a zero ceiling leaves the field as requested (zero means unlimited).

Every turn counts toward `MaxTurns`. Correction, script-error and validation
turns also count toward `MaxCorrections`. `MaxWallTime` is measured from the
`agent.created` timestamp; a model response committed after the deadline is
never acted on. A script's deadline is the earlier of
`start + MaxScriptDuration` and the wall-time deadline. A resumed script is
held to it from the JavaScript after its last recorded outcome, so one whose
deadline passed while it was down times out rather than finishing.

### Start, Resume, Status

- **Start** validates the request, compiles the output schema and computes the
  request hash (SHA-256 of the canonical request JSON). It appends
  `agent.created` at sequence 0; if another writer created the stream first,
  it uses that stream. An equal hash attaches to the existing execution
  (terminal or not); a different hash is `ErrExecutionConflict`.
- **Resume** attaches to a stored execution. A terminal one returns its stored
  outcome from `Wait`. A non-terminal one gets a new owner goroutine that
  continues from the folded state.
- **Status** returns the live view for an execution running in this process.
  Otherwise it folds the journal: terminal states as recorded, and
  `INTERRUPTED` for anything else.
- **Close** stops every owner without writing anything. The executions stay
  `INTERRUPTED` and can be resumed by this or another process.

`inproc` does not scan the journal at startup. After a restart, the caller
resumes each execution it still needs with `Resume` (or a repeated `Start`).

Within one process, a single owner goroutine is the only writer of an
execution's session stream. Appends are compare-and-set, so a second writer
(for example, another process running the same execution) gets
`journal.ErrConflict` rather than corrupting the stream. Nothing else
enforces single ownership across processes.

### Cancel

`Cancel` returns nil only once `agent.cancel_requested` is durable or the
execution is already terminal. Cancelling a terminal execution is a no-op.

- **Running in this process.** The owner journals
  `cancel_requested{reason, graceDeadline = Clock() + CancelGrace}`, then cuts
  off the in-flight model call or sends the grace deadline to the running
  script, and only then acknowledges. A script busy in JavaScript (a CPU-bound
  loop) is interrupted. A resumed script still replaying its code stream
  stops replaying; nothing it replays is running, so the owner closes the
  stream as it would with no live owner. Started calls may run until the
  grace deadline; those still running are reported as unsettled. The owner
  then closes the code stream if needed and appends `agent.cancelled{reason,
  uncertainOps}`. `Wait` reports `EXECUTION_CANCELLED`.
- **No live owner.** `Cancel` writes to the journal directly: it appends
  `cancel_requested` unless one is recorded, closes an open code stream with
  `code.cancelled` (every started op without an outcome is unsettled), restores
  the ledger and appends `agent.cancelled`. No script runs.
- If the owner stops before journaling the request (`Close` or a failed
  append), `Cancel` retries against the journal or a new owner.

Once `cancel_requested` is in the stream, the session never calls the model,
classifies a response or runs a script again. A cancel recorded before a
terminal event always ends the execution `CANCELLED`, even if the script
completed.

### What survives a crash

Everything the journal holds; nothing else. On `Resume`:

| Last recorded step | Resume action |
|---|---|
| Terminal event | Returns the stored outcome |
| `cancel_requested` without a terminal event | Finishes the cancel without running anything |
| `agent.created` or `agent.turn.committed` | Requests the next turn |
| `agent.model.requested` without a commit | Re-sends the call with `attempt + 1` and `reissue: true`. It counts in `ReissuedModelCalls` and is charged. Model calls are never exactly-once |
| `agent.model.committed`, ok | Classifies the journaled response again, exactly as the live path would |
| `agent.model.committed`, failed | Fails as the live path decided |
| `agent.code.started` | Runs `codemode.Execute` on the turn's code stream: a closed stream returns its recorded outcome; an open one is replayed and its interrupted calls are recovered |

Interrupted script calls are recovered by their declared effects (see
[Tool effects](../codemode/README.md#tool-effects)). A read-only or
idempotent call (`classify`, or a catalog tool declaring
`core.ToolEffects{ReadOnly}` or `{Idempotent}`) is admitted and invoked again
under the same operation ID. Any other call, including every tool that
declares nothing, may have run, so it is never run again: it rejects in the
script with `e.code === "OPERATION_INTERRUPTED"`, and the observation lists
it under "Interrupted by a restart". If the catalog, a granted tool's
declared effects, the host API version or the QuickJS version changed, the
turn ends as a script error ("tools changed during a restart; some calls may
already have run") and the next turn runs against the current tools.

**State.** With `Config.State`, the owner opens the execution's KV and blob
scope before anything else. Committed KV revisions and written blobs live in
the `state.Provider`, not the session journal, so they survive a crash wherever
the provider's storage does. A script's `store()` writes commit only when it
ends successfully, just before `code.completed`, and a replay retries that
commit identically. Blob reads are journaled by hash and re-read on replay. A
store that cannot be opened, read or committed, or a blob that replay can no
longer read, returns the error from `Wait` and leaves the execution
`INTERRUPTED`; `Resume` once the store is back.

A crash after the commit and before `code.completed` has two edge cases.
If a cancel arrives on resume before `code.completed` is written, the
execution is cancelled with the commit applied. If the code stream is
`ReplayIncompatible` on resume, the turn ends as the script error above with
the commit applied, so that script's `store()` writes persist although it is
reported as failed.

Because the owner opens the stores first, it records a pending `Cancel` only
after the stores open. While the store is unavailable, an owner whose open
fails stops with the error, and the waiting `Cancel` then records the
cancellation directly in the journal, as it does for any execution with no
live owner; that path needs no store. An owner whose open blocks holds the
`Cancel` until the store returns or the `Cancel` context ends.

The budget ledger is rebuilt from the journal before the owner does anything
else: every admitted model and script call is charged its recorded charge,
or its reservation if none was recorded.

### Children

With `Config.Children` set, scripts get `agents.spawn`, `agents.dispatch` and
handles (the JavaScript surface is in the codemode README). Each child is an
execution on `ChildConfig.Harness` (default: this harness), so it has its
own session and code streams in the same journal and shares the budget tree.

- **Identity.** A spawn op's child is
  `harness.ChildExecutionID(<codeExecID>#<ordinal>)`, with
  `ParentExecutionID` set. A spawn retried after a restart derives the same
  ID and the same request, so `Start` reattaches instead of creating a
  second child.
- **Request.** `task`, `context` (canonical JSON, shown to the child as
  untrusted input), `output.schema`, and `limits` (`maxTurns`,
  `maxModelCalls`, `timeoutMs` as `MaxWallTime`). Task and context together
  are bounded to 256 KiB. `output.requiredArtifacts` is refused as
  `UNSUPPORTED`.
- **Tools.** A child's grant is always explicit names: the parent's granted
  tools that `ChildConfig.Delegable` allows (nil allows all), intersected
  with the request. Omitted means none; `"all"` means every delegable tool;
  a name may be a catalog name or a script id. Any name outside the
  delegable set refuses the spawn with `TOOL_NOT_DELEGABLE` and the same
  message whatever the reason. The child can call and discover only its
  grant; `classify` and `agents.*` are intrinsics and stay available.
- **Tree limits.** Each spawn is admitted against the budget tree's child
  limits (`MAX_RECURSION_DEPTH`, `TOO_MANY_CHILDREN`); an execution at the
  maximum depth gets no `agents` global. A child's active slot is freed when
  it becomes terminal.
- **Results.** `result()` resumes the child and waits for it. A completed
  child delivers `{"result": envelope}`; a failed or cancelled one delivers
  `{"error": {code: CHILD_FAILED|CHILD_CANCELLED, message, childId,
  childCode}}`. A child the harness no longer knows rejects with
  `NEEDS_RECONCILIATION`. An envelope over `MaxOpResultBytes` is delivered
  as `RESULT_TOO_LARGE`, never truncated. `cancel()` cancels the child and
  waits until it is terminal.
- **Structured concurrency.** Children do not outlive the script that
  spawned them. After every script (before the turn commits, the execution
  completes or fails), the harness cancels each of the script's children
  that is not terminal and waits for it; a successful script has observed
  them all, so nothing is left to cancel. A parent `Cancel`, live or with no
  owner, cancels the running script's children the same way before the
  parent ends `CANCELLED`, and each child cancels its own children. A crash
  or `Close` cancels nothing. The child's own `UncertainOps` report what it
  left unsettled.
- **Lost children.** A child whose spawn delivered an ID but which the child
  harness no longer knows (a child harness that broke the child-harness
  rules) ends the parent `FAILED` with `NEEDS_RECONCILIATION`, which
  `Status` reports as `StateNeedsReconciliation`. An operator resolves it.
- **Recovery.** A resumed parent rebuilds its whole tree's budget ledger
  first: walking up `ParentExecutionID` to the root, then down through
  every spawn op's child, it restores each descendant's usage and child
  registration (active unless terminal), once per root per process. A
  resumed script then resumes its non-terminal children at once, so they
  keep running while the script replays. A recovered spawn reattaches its
  child, and a recovered `result()` waits for it again; one whose child
  finished while the parent was down delivers the stored outcome without
  running the child.
- **Host failures.** A child harness error that is not an execution outcome
  (a closed harness, a journal failure) stops the parent's script as a crash
  would: nothing more is journaled and the parent stays `INTERRUPTED`.

### Session loop

Each turn:

1. Check wall time, `MaxModelCalls` and `MaxOutputTokens`; assemble the
   request (system prompt with the codemode contract and agent rules, the
   task and context, then each committed turn); check
   `MaxConversationBytes`; estimate, check the estimate against
   `MaxInputTokens`, and admit against the budget tree.
2. Journal `agent.model.requested`, call the model, journal
   `agent.model.committed` (also for provider failures).
3. Classify the response. The model has one tool, `codemode`, and must call
   it exactly once with `{"code": string}`. Prose, zero or several calls, the
   wrong tool, invalid input, truncation or oversize become a correction turn.
4. For a valid call, journal `agent.code.started` (the script manifest), run
   the script in `codemode.AgentMode` against the granted tools, and decide
   the turn: a valid `agent.complete` value ends the execution
   `COMPLETED`; otherwise the observation, script error or validation issues
   become the turn's feedback in `agent.turn.committed`.

The event payloads are listed in the journal README.

## Live test

`live_test.go` (build tag `live`) runs a two-turn weather task against a real
model through the GenAI gateway. It skips unless these are set:

| Variable | Meaning |
|---|---|
| `AGENTKIT_OPENAI_API_KEY` (or `OPENAI_API_KEY`) | OpenAI API key |
| `AGENTKIT_OPENAI_BASE_URL` | Optional: custom OpenAI-compatible base URL |
| `AGENTKIT_LIVE_MODEL` | Model ID |
| `AGENTKIT_ARTIFACT_DIR` | Optional: directory for the `live-<stamp>.json` transcript |

```bash
cd agent && go test -tags live ./harness/inproc/ -run TestLiveTwoTurnTask -v
```

The test passes only if the model calls the forecast tool, reads the result
on a later turn, and completes with a summary quoting the per-run forecast
ID.
