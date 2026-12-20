# agent/journal

`journal` is the harness's append-only durable store. It imports only the
standard library. `inproc` keeps each execution's session in it, and
`codemode` keeps each durable script's code stream in it.

## Contract

```go
type Journal interface {
    Append(ctx context.Context, stream string, expected uint64, events []Event) (Record, error)
    Range(ctx context.Context, stream string, after uint64, limit int) ([]Record, error)
}
```

A stream is a sequence of records. A **record** is one atomic batch of
events, and sequence numbers count records, not events. `Seq` starts at 1.

- **Compare-and-set.** `Append` writes `events` as one record at
  `expected + 1`, where `expected` is the caller's view of the stream head.
  If the head differs, it returns `ErrConflict`.
- **Identical retry.** If the position is already occupied by a record with
  the same canonical bytes, `Append` succeeds and returns the stored record.
  A writer that lost the reply to a successful append can retry safely. The
  journal never reads the clock (`At` comes from the caller), so a retry
  encodes to identical bytes.
- **Range** returns records with `Seq > after`, in order, at most `limit`
  (`limit <= 0` returns all). An unknown stream has no records (an empty
  slice, not an error).

```go
type Event struct {
    Kind        string          `json:"kind"`    // e.g. "code.op.settled.v1"
    OperationID string          `json:"op,omitempty"`
    At          time.Time       `json:"at"`      // stored in UTC
    Payload     json.RawMessage `json:"payload"` // must be valid JSON
}

type Record struct {
    Stream string  `json:"stream"`
    Seq    uint64  `json:"seq"`
    Events []Event `json:"events"`
}
```

`Encode(r)` returns a record's canonical bytes: `encoding/json` of the
record with every `At` normalized to UTC. Stores persist and compare these
bytes.

| Error | Meaning |
|---|---|
| `ErrConflict` | The head differs from `expected` and the position does not hold identical bytes |
| `ErrCorrupt` | Stored data cannot be decoded, or a damaged frame has valid data after it |
| `ErrInvalidStream` | The stream name fails `ValidStream` |
| `ErrInvalidEvent` | Empty batch, a kind that does not match the kind pattern, or a payload that is not valid JSON |

**Event kinds** match `^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+\.v[1-9][0-9]*$`:
at least two dot-separated segments and a version suffix.

## Stream naming

Stream names match `^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,254}$`, a portable
character set every store can map to keys or files.

| Thing | Format | Example |
|---|---|---|
| Execution ID | `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`, not starting with `c-` | `case-42.coord` |
| Session stream | `<execID>/session` | `case-42.coord/session` |
| Model operation | `t<turn>.m<attempt>` | `t3.m1` |
| Turn operation | `t<turn>` | `t3` |
| Code execution ID | `<execID>/t<turn>` | `case-42.coord/t3` |
| Code stream | `<codeExecID>/code` | `case-42.coord/t3/code` |
| Script operation ID | `<codeExecID>#<ordinal>` | `case-42.coord/t3#7` |

Turns, attempts and ordinals are 1-based. The Nth async host call a script
makes gets ordinal N; calls rejected synchronously still use one.

## Event kinds

Hashes are `"sha256:" + lowercase hex`. Field names are the JSON names on
the wire. Nested types keep their own JSON names: `core.Usage` and
`core.DecisionUsage` use snake_case (`input_tokens`, `output_tokens`,
`cache_read_input_tokens`, `cache_creation_input_tokens`, `cost`), and
`codemode.RuntimeLimits` has no JSON tags, so manifest `limits` uses Go
field names (`MemoryLimit`, `MaxStackSize`, `Value.Bytes`, `State.KVKeys`,
...).

### Session stream (`<execID>/session`)

Written by `harness/inproc`. The first record is always `agent.created`.
Each record holds one event.

| Kind | `op` | Payload | Written when |
|---|---|---|---|
| `agent.created.v1` | — | `request` (canonical JSON of the `AgentRequest`), `requestHash`, `limits` (clamped `harness.Limits`: `maxTurns`, `maxCorrections`, `maxModelCalls`, `maxInputTokens`, `maxOutputTokens`, `maxWallTime`, `maxScriptDuration`; durations in nanoseconds), `session` (`maxResponseBytes`, `maxSourceBytes`, `maxToolIDBytes`, `maxFeedbackBytes`, `maxObservationBytes`, `maxConversationBytes`, `maxResponseTokens`), `model`, `promptVersion` (currently `inproc.session.v2`; a prompt version, not an event kind, and diagnostic only), `hostAPIVersion` | `Start`, at expected 0 |
| `agent.model.requested.v1` | `t<n>.m<a>` | `turn`, `attempt`, `requestHash` (hash of the exact `CompleteParams` JSON), `reissue` (re-sends an uncommitted attempt), `reservation` (admitted units), `inputEstimate` (admitted input estimate, counted against `maxInputTokens` until a successful commit reports the input) | After budget admission, before the provider is called |
| `agent.model.committed.v1` | `t<n>.m<a>` | `status` (`ok` or `failed`), `errorCode` (when failed: `PROVIDER_ERROR`, `INVALID_RESPONSE`, `WALL_TIME_EXCEEDED`, `CANCELLED`), `content` (wire blocks, below), `stopReason`, `usage` (`core.Usage`), `charge` (`units`, `complete`) | After the stream ends, including provider failures |
| `agent.code.started.v1` | `<codeExecID>` | The script manifest: `codeExecutionId`, `source`, `sourceSha256`, `hostAPIVersion`, `quickJSVersion`, `catalogHash`, `seed` (array of 16 bytes), `clockStart` (equals the event's `at`), `deadline` (zero time for none), `limits` (effective `codemode.RuntimeLimits`), `stateRevision` (the KV revision the script reads from; omitted when 0) | Before the script starts |
| `agent.turn.committed.v1` | `t<n>` | `kind` (`observation`, `correction`, `script_error`, `validation`), `feedback` (verbatim text the model sees), `isError` (counts toward `MaxCorrections`), `executed` (the turn's script ran), `decisionUsage` (classify usage, reporting only) | Once the turn's feedback is fixed |
| `agent.cancel_requested.v1` | — | `reason`, `graceDeadline` | `Cancel`, before calls are cut off |
| `agent.completed.v1` | — | `output`, `metadata` (`executionID`, `parentExecutionID`, `startedAt`, `completedAt`, `turns`, `usage` {`modelCalls`, `inputTokens`, `outputTokens`}, `reissuedModelCalls`) | Terminal |
| `agent.failed.v1` | — | `code` (`harness.ErrorCode`), `message`, `retryable` | Terminal |
| `agent.cancelled.v1` | — | `reason`, `uncertainOps` (array of `OpRef` with Go field names `ID`, `Kind`, `Target`, `ArgsHash`) | Terminal |

**Model content wire blocks.** `content` is an array of
`{"type": "text", "text"}` or
`{"type": "tool_call", "id", "name", "inputBytes"}`. Tool-call input is
stored as a verbatim string, because a truncated or malformed input is not
valid JSON and must still be journaled and classified. An oversized response
is never journaled: `content` is empty and `stopReason` is the synthetic
size-exceeded reason.

**Sticky facts.** Once `agent.cancel_requested` is in a stream, later events
(for example a model call that committed during the grace period) are
recorded but never acted on. The first terminal event is final.

Feedback and prompts: feedback is journaled verbatim, so a later build's
wording never rewrites a running execution's history. Prompts are rebuilt on
every call and never replayed.

### Code stream (`<codeExecID>/code`)

Written by `codemode.Execute` when `Script.Journal` is set (AgentMode only).
Script events carry `op` = `<codeExecID>#<ordinal>`.

| Kind | `op` | Payload |
|---|---|---|
| `code.recovery.v1` | — | `ops`: ordinals this recovery record handles. Always the first event of a recovery record |
| `code.op.started.v1` | `#n` | `ordinal`, `kind` (`tool`, `classify`, `agent.spawn`, `agent.result` or `agent.cancel`), `target`, `argsHash` (SHA-256 of the RFC 8785 canonical args), `args` (canonical args, omitted when larger than the value limit or when the binding sets `OmitArgs`), `effects` (`readOnly`, `idempotent`), `attempt` (recovery retries raise it), `reservation` (when admitted with one) |
| `code.op.denied.v1` | `#n` | `ordinal`, `kind`, `target`, `argsHash`, `error` (`code`, `message`; e.g. `BUDGET_EXCEEDED`), `truncated` and `originalBytes` (when the message was cut to `MaxOpResultBytes`). The binding was never invoked |
| `code.op.settled.v1` | `#n` | `ordinal`, `ok`, `value` (when ok; a truncated result is always a JSON string) or `error` (`code`, `message`), `truncated`, `originalBytes` (a result or error message cut to `MaxOpResultBytes`), `usage` (`core.DecisionUsage`), `charge` (when admitted). An ok external outcome has `external` (the binding's locator), `valueSha256` (`sha256:` + lowercase hex of the value) and `valueBytes` instead of `value`; replay resolves the locator through the binding and checks both |
| `code.op.abandoned.v1` | `#n` | `ordinal`, `reason` (`not_launched`: started but never invoked; `script_ended`: read-only op cancelled at script end), `charge` (when admitted: 0 for `not_launched`, the reservation for `script_ended`) |
| `code.completed.v1` | — | `ok`, `return`, `console`, `error`, `completion`, `ops` (every op summary, including ops dropped without an op event), `pendingAtEnd` (effectful ops the script was still waiting on, by final status) |
| `code.cancelled.v1` | — | `unsettled` (ops launched and still unsettled at the grace deadline), `charges` (array of `ordinal`, `charge`: the reservation of each unsettled admitted op) |

An op summary in `ops`, `pendingAtEnd` and `unsettled` has `ordinal`,
`kind`, `target`, `argsHash`, `status` (`settled_ok`, `settled_error`,
`denied`, `abandoned`, `dropped`, `unknown`), and optionally `errorCode`,
`truncated`, `originalBytes`, `usage`.

Rules a reader can rely on:

- `code.op.started` is durable before the binding runs, and
  `code.op.settled`/`code.op.denied` is durable before the script sees the
  outcome.
- The order of `settled` and `denied` events across the stream is the
  delivery order. Each delivered event's `at` becomes the script's virtual
  clock.
- Every op has at most one `settled`, `denied` or `abandoned` per attempt.
  A recovery retry writes a new `started` with a higher `attempt`.
- An external call cut off by a crash is recovered as `settled` with
  `error.code` `OPERATION_INTERRUPTED` and message
  `interrupted by a restart; it may have partially run`.
- A stream ends with exactly one `code.completed` or `code.cancelled`, or
  with neither if the process died first.

**Record shapes.** One record is committed at a time.

| Phase | Record |
|---|---|
| Running | `started`/`denied` for ops dequeued at this boundary, in ordinal order, then `settled` for ops pending at record entry, in arrival order |
| Recovery | `code.recovery{ops}`, then one event per interrupted op in ordinal order: a retry `started` (or `settled{BUDGET_EXCEEDED}` if re-admission is refused), `settled{OPERATION_INTERRUPTED}`, or `abandoned{script_ended}`. If the script had already ended, the record also ends with `code.completed`. Consecutive recovery records are valid |
| Script ended | First record: `abandoned` events for ops it was still waiting on. Later records: `settled` for effectful ops still running. Last: `code.completed` |
| Cancelling | `abandoned{not_launched}` for committed but unlaunched starts, `settled` as launched calls return, then `code.cancelled` |

### State streams

`state.NewKV(j, scope)` keeps a scope's kv map in its own stream (named by
the host, e.g. the execution ID) as one `state.kv.committed.v1` event per
record; revision n is the nth record. `codemode` commits a successful
script's `store()` writes there at the manifest's `stateRevision`. The
payload and fold rules are in [`agent/state`](../state/README.md).

### Usage rebuild

The ledger is rebuilt from admission facts, not reported usage, so
conservative charges survive a restart. Every `agent.model.requested` and
every `code.op.started` with a `reservation` counts as one admitted call.
Each is charged the `charge` on its `agent.model.committed`,
`code.op.settled`, `code.op.abandoned` or `code.cancelled` entry, or its
`reservation` if no charge was recorded. `code.op.denied` counts nothing.

The execution's own `maxInputTokens` count is rebuilt the same way. A model
attempt counts the input its `agent.model.committed` reported if it
committed `ok`, at least its `inputEstimate` if it committed failed, and its
`inputEstimate` if it never committed. A `classify()` attempt counts the
input its `code.op.settled` reported if the op settled ok with usage, at
least its `reservation` (its input estimate) if it settled otherwise,
nothing if it was `abandoned{not_launched}`, and its `reservation` if it was
abandoned while running, cancelled, superseded by a retry, or left open.
`agent.turn.committed.decisionUsage` is for reporting only.

## Stores

### Memory

`journal.NewMemory()` is an in-process journal for tests and ephemeral runs.
It stores each record's canonical bytes, so retry and decode behave as in
durable stores. Nothing survives the process.

### File

`journal.OpenFile(dir)` keeps one append-only log file per stream under
`dir`, creating `dir` (mode 0750) if needed. Stream files (mode 0600) are
opened lazily. Unix only; other platforms get an error from `OpenFile`.
`Close` releases every open file; later calls wrap `os.ErrClosed`.

**Frame layout.** Each record is one frame:

```text
+-------------------+---------------------+---------------------------+
| length: uint32 BE | CRC-32C: uint32 BE  | payload: Encode(record)   |
+-------------------+---------------------+---------------------------+
```

The CRC is CRC-32C (Castagnoli) of the payload. The payload is the
record's canonical JSON, which carries its own stream name and sequence
number.

**File names.** A stream's file is `url.PathEscape(stream) + ".log"`, for
example `case-42.coord%2Fsession.log`. If that would exceed 200 bytes, the
name is the first 120 bytes of the escaped name (never splitting a `%XX`
escape), `~`, the hex SHA-256 of the stream name, and `.log`. Because every
record carries its stream name, a collision is detected as `ErrCorrupt`.

**Durability.**

- An append writes the frame, `fsync`s the file, and then, the first time
  this handle acknowledges a record on the stream, `fsync`s the directory so
  the file's entry is durable whichever handle created it.
- An identical retry `fsync`s the file (and directory, once) before
  succeeding, because the stored frame may come from a writer that died
  before making it durable.
- Every `Append` and `Range` holds an exclusive `flock` on the stream file,
  so handles in separate processes can share a directory. The lock protects
  file integrity, not ownership of a stream.

**Torn tail versus corruption.** Before each call the handle validates any
frames written since its last scan.

- A final frame that is incomplete, or fails its checksum and ends exactly at
  end of file, is a **torn tail** left by a crashed writer. It is truncated
  away (and the file `fsync`ed); that record was never acknowledged.
- A damaged frame followed by any valid frame is `ErrCorrupt`: acknowledged
  data was damaged. The file is left untouched.
- A frame whose stream name or sequence number does not match its position
  is `ErrCorrupt`.
- If the scan for a following valid frame cannot read the rest of the file,
  the call fails and the file is left untouched.

## journaltest

`journaltest.Run(t, open)` is the conformance suite every `Journal` must
pass. `open` must return an empty journal; each subtest calls it once.

```go
func TestConformance(t *testing.T) {
    journaltest.Run(t, func(t *testing.T) journal.Journal {
        j, err := journal.OpenFile(t.TempDir())
        if err != nil { t.Fatal(err) }
        t.Cleanup(func() { _ = j.Close() })
        return j
    })
}
```

It covers first and sequential appends, stale and future `expected`,
identical and differing retries, UTC normalization, payload comparison,
large-integer round trips, `Range` paging, unknown streams, invalid stream
names and events, independent streams, and concurrent appends where exactly
one wins.

`journaltest.Crashing{Inner, At, Before}` wraps a journal and fails the
`At`-th `Append` (1-based, across all streams) with `ErrCrashed` to simulate
a crash. `Before: true` fails without writing; `Before: false` writes and
then fails, as if the process died before seeing the reply. Every call after
the crash returns `ErrCrashed`. `At: 0` never crashes, which makes it a plain
counter: `Appends()` returns how many appends reached `Inner`
successfully; failed appends do not count.
