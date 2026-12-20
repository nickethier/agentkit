# agentkit

Composable, idiomatic Go primitives for building LLM agents — from lightweight streaming tool loops to durable, crash-recoverable JavaScript CodeMode harnesses with structured child concurrency, scoped state, and tree-wide budgets.

## Features

- **Minimal core loop (`agentkit`, `core`)** — Streaming `Completer` interface, reflection-typed `core.NewTool[T]`, declared `ToolEffects` (`ReadOnly`, `Idempotent`), lifecycle `Hook` middleware, and typed `Decider` classification.
- **Sandboxed CodeMode (`codemode`)** — Wraps any set of tools (or a searchable `catalog.Catalog`) into a single QuickJS-backed JavaScript tool so models can filter, join, and orchestrate tool calls without flooding context.
- **Durable execution harness (`harness`, `harness/inproc`)** — Append-only `journal.Journal` event sourcing, deterministic replay and crash recovery, strict JSON-schema output validation, structured child-agent concurrency, scoped KV/blob `state.Provider`, and `budget.Tree` token/call/depth quotas.
- **Providers & MCP (`provider/*`, `mcp`)** — Anthropic (`provider/anthropic`), OpenAI Chat Completions + Responses + `Decider` (`provider/openai`), longest-prefix model routing (`provider/router`), and MCP Stdio / Streamable HTTP client (`mcp`).

## Requirements

- Go 1.25+

## Quickstart

### Streaming Agent Loop

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/nickethier/agentkit"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/provider/openai"
)

func main() {
	a := agentkit.New(agentkit.Config{
		Completer:    openai.New(os.Getenv("OPENAI_API_KEY")),
		Model:        "gpt-4.1",
		SystemPrompt: "You are a concise coding assistant.",
		Tools:        agentkit.BuiltinTools("."),
		MaxTokens:    4096,
	})

	run, err := a.Start(context.Background(), "Summarize the files in this repo.")
	if err != nil {
		panic(err)
	}
	for evt := range run.Events() {
		switch e := evt.(type) {
		case *agentkit.TextDelta:
			fmt.Print(e.Text)
		case *agentkit.Error:
			fmt.Fprintf(os.Stderr, "\nerror: %v\n", e.Err)
		}
	}
	fmt.Printf("\nstats: %+v\n", run.Stats())
}
```

### CodeMode Tool

```go
cm, err := codemode.New(myTools, codemode.Options{
	MaxOutputTokens: 10000,
})
```

Pass `cm` as a `core.Tool` to `agentkit.New` or `core.Start`. For large tool sets, build a `catalog.New(groups)` and pass `codemode.Options{Catalog: view}` to enable BM25 `searchTools` / `describeTools` discovery inside scripts.

### Durable In-Process Harness

```go
j, err := journal.OpenFile("./var/journal")
st, err := state.OpenFile("./var/state")
cat, err := catalog.New(groups)

h, err := inproc.New(inproc.Config{
	Completer: openai.New(os.Getenv("OPENAI_API_KEY"), openai.WithMaxResponseBytes(1<<20)),
	Model:     "gpt-4.1",
	Catalog:   cat,
	Journal:   j,
	State:     st,
})
defer h.Close()

res, err := harness.Run(ctx, h, harness.Request{
	ExecutionID: "task-001",
	Task:        "Inspect the failing tests and report root cause.",
	Tools:       harness.ToolGrant{All: true},
})
```

## Package Layout

| Package | Purpose |
|---|---|
| `agentkit` | High-level streaming `Agent` and `Run` entry point + `BuiltinTools` |
| `core` | `Completer`, `Tool`, `ToolEffects`, `Hook`, `Session`, `Decider`, messages & events |
| `codemode` | QuickJS sandboxed JavaScript tool over `core.Tool` / `catalog.Catalog` |
| `catalog` | Grouped tool registry with JSON Schema input validation and BM25 search |
| `harness` | Durable execution interfaces (`Harness`, `Execution`, `Request`, `Result`, `Status`) |
| `harness/inproc` | Journaled, crash-recoverable in-process CodeMode harness |
| `budget` | Concurrency-safe execution-tree token, model-call, and child-depth ledger |
| `journal`, `journal/journaltest` | Append-only CAS event journal (`Memory`, `File`) + conformance suite |
| `state`, `state/statetest` | Scoped atomic KV + content-addressed Blob store (`Memory`, `File`) + conformance suite |
| `mcp` | Model Context Protocol client (`Stdio`, `StreamableHTTP`) |
| `tools` | Built-in `Bash`, `Read`, `Glob`, and `Grep` tools |
| `provider/anthropic` | Anthropic Messages streaming `Completer` |
| `provider/openai` | OpenAI Chat Completions, Responses `Completer`, and Responses `Decider` |
| `provider/router` | Longest-prefix model ID router across multiple `core.Completer` backends |

## Development

```bash
go vet ./...
go test -race ./...
```

## License

MIT — see [LICENSE](LICENSE).
