# agent/state

`state` holds the state codemode scripts carry across executions: a small
key/value map (`KV`) and immutable, content-addressed bytes (`Blobs`). Both
are keyed by a **scope**, a host-chosen name for a session. Everything in a
scope survives across the codemode executions the host gives that scope:
later turns of one agent, later codemode tool calls, or later executions of
one session. The package imports the standard library and `agent/journal`.

## Contract

```go
type KV interface {
    Head(ctx context.Context) (uint64, error)
    At(ctx context.Context, rev uint64) (map[string]json.RawMessage, error)
    Commit(ctx context.Context, base uint64, c Commit) (uint64, error)
}

type Blobs interface {
    Put(ctx context.Context, data []byte) (Ref, error)
    Get(ctx context.Context, id string, off, n int64) ([]byte, error)
    Stat(ctx context.Context, id string) (Ref, error)
}

type Provider interface {
    KV(ctx context.Context, scope string) (KV, error)
    Blobs(ctx context.Context, scope string) (Blobs, error)
    Grant(ctx context.Context, to, id string) error
}
```

### KV

A scope's KV is a sequence of atomic commits. Revision 0 is the empty map,
and each commit adds one revision.

- **Compare-and-set.** `Commit(base, c)` applies `c` only if the head is
  `base` and returns `base+1`. A retry of an identical commit at `base`
  succeeds, so a writer that lost the reply can retry. Anything else at an
  occupied revision is `ErrConflict`.
- **Identity.** A commit is its `ID`, its `Set` values (canonical JSON from
  the caller) and its `Delete` keys, in any order. A key may not be both set
  and deleted (`ErrInvalidCommit`).
- **Values keep their bytes.** `At` returns each value byte for byte as it
  was committed. Nothing is compacted, reformatted, escaped or unescaped, so
  whitespace in a value is part of the commit's identity and counts toward
  its size.
- **Reads at a revision.** `At(rev)` returns the map at any revision up to
  the head, so a script that replays after a crash sees the state it
  started with even if its own commit already landed. Each call returns a
  fresh copy.
- **Durability.** A commit is durable before `Commit` returns.

`NewKV(j, stream)` keeps a KV in one journal stream: revision n is the
stream's nth record (`state.kv.committed.v1`), and a commit is one append at
`expected = base`. Any `journal.Journal` works, so the KV inherits the
journal's durability and its compare-and-set and identical-retry rules. The
payload carries each value as a JSON string holding its text. The journal
re-encodes payloads, and JSON embedded as is would come back compacted and
HTML-escaped (`<` as `\u003c`); a string decodes back to the same bytes.

### Blobs

A blob is immutable bytes named by `"sha256:" + 64 lowercase hex`.

- **Scoped reads.** `Get` and `Stat` see only blobs put in the scope or
  granted to it. Any other ID is `ErrNotFound`, even when the bytes are
  stored, so an ID alone grants nothing.
- **Put** stores the bytes, records them in the scope, and returns once
  both are durable. Putting stored bytes again returns the same `Ref`.
- **Get** returns `[off, off+n)` cut at the size. `n` must be positive and
  `off` at most the size (`ErrRange`); `off` equal to the size returns no
  bytes.
- **Grant** makes a stored blob readable in another scope. It is for
  trusted host code that has already checked the granting scope can read
  the blob. Granting an ID with no stored bytes is `ErrNotFound`. It is
  idempotent and durable before it returns.

| Error | Meaning |
|---|---|
| `ErrNotFound` | The scope cannot read the blob, or no bytes are stored |
| `ErrRange` | Negative offset, non-positive length, or offset past the size |
| `ErrInvalidID` | Not `"sha256:"` + 64 lowercase hex |
| `ErrInvalidScope` | Fails `ValidScope` (the journal stream character set) |
| `ErrInvalidCommit` | A value that is not JSON or not UTF-8, or a key both set and deleted |
| `ErrRevision` | `At` past the head |
| `ErrConflict` | A commit lost the compare-and-set |
| `ErrCorrupt` | A readable blob whose bytes are missing or short, or an undecodable commit |

**Ordering invariant.** Bytes are durable before the scope's record of
them, and both before `Put` or `Grant` returns. A caller that journals a
`Ref` after `Put` returns therefore never journals a ref to missing bytes;
a crash leaves at most an orphan blob.

## Stores

### Memory

`state.NewMemory()` keeps everything in process: blobs in a map, readable
sets per scope, and KVs in a `journal.NewMemory()`. Reuse one `Memory`
across codemode executions to share a session's state between them.

### File

`state.OpenFile(dir)` keeps state under `dir`. Unix only, like
`journal.OpenFile`. `Close` releases the KV journal.

```text
dir/blobs/sha256/<2 hex>/<62 hex>   blob bytes
dir/scopes/<scope>/<64 hex>         empty marker: the blob is readable in scope
dir/tmp/                            blob staging
dir/kv/                             journal.OpenFile, one stream per scope
```

A scope directory is the path-escaped scope, or, past 200 bytes, its first
120 escaped bytes, `~` and the hex SHA-256 of the scope.

**Durability.** `Put` writes `tmp/blob-*`, fsyncs it, renames it to its
blob path and fsyncs that directory, then creates the scope marker and
fsyncs the scope directory. Every directory it creates is made durable by
fsyncing its parent. Bytes, markers or directories that already exist are
fsynced instead of trusted, once per handle, because they may come from a
writer that died before syncing them. The order is fixed by
`testdata/file_sync_order.golden.json`.

A crashed writer can leave files in `tmp/`. They are never readable as
blobs and are not deleted.

## Retention

Nothing is deleted. A scope is meant to be the unit of retention: a later
scope deletion drops its KV stream and markers, and a GC collects blobs no
scope holds.

## statetest

`statetest.Run(t, open)` is the conformance suite every `Provider` must
pass. `open` must return an empty provider; each subtest calls it once. It
covers revisions and `At`, compare-and-set, identical retry, invalid
commits, independent scopes, handles sharing a scope, concurrent commits,
blob put/get/stat, deduplication, empty blobs, ranges, unknown and invalid
IDs, scope isolation, grants and concurrent puts.

`statetest.Crashing{Inner, At, Before}` fails the `At`-th mutation
(`Put`, `Grant` or `Commit`, 1-based, across all scopes) with `ErrCrashed`.
`Before: true` fails without mutating; `Before: false` mutates and then
fails. Every call after the crash returns `ErrCrashed`. `At: 0` never
crashes; `Mutations()` counts mutations that reached `Inner`.
