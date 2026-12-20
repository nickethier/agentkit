package codeexec

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/nickethier/agentkit/catalog"
)

// scriptContract is the part of the description that explains how scripts
// run. %s is the tool name.
const scriptContract = `Run a JavaScript script that calls other tools. Only what the script outputs is returned, so use it to run calls in parallel and to filter or aggregate large results before you read them.

The script is the body of an async function in a QuickJS sandbox: top-level await and return work. There is no fetch, require, file system, network, or timers; the script reaches the outside world only through tools.

An optional first line sets options:
// @options: {"max_output_tokens": 2000, "timeout_ms": 60000}
- max_output_tokens limits the output; longer output keeps its start and end.
- timeout_ms is a deadline for the whole script. It is unset by default.

Globals:
- tools.<id>(args): calls a tool with one argument object and returns a promise. It resolves to the parsed JSON when the tool's output is JSON, otherwise to the output string. A failed call rejects with an Error carrying the tool's error text; use Promise.allSettled() to keep the calls that succeed. <id> is the tool name with every character outside [A-Za-z0-9_$] replaced by _, plus a leading _ if it would start with a digit.
- text(value): adds output. Strings are added as is, other values as JSON. console.log, info, warn, error, and debug do the same.
- return value: adds value like text().
- exit(): ends the script successfully.
- ALL_TOOLS: every tool as { name, description }.
- describeTool(name): resolves to { name, description, schema } for a tool name or id, or undefined.

The result starts with "Script completed" or "Script failed" and the wall time, then the output. A failed script keeps its partial output and ends with "Script error:". Tool calls are real and are not undone when a script fails. Calls still running when the script ends are cancelled. At most 16 tool calls run at once; more wait their turn, and more than 1024 pending calls reject. A script that waits on a promise no tool call can settle fails immediately. %s cannot call itself.`

// agentScriptContract is scriptContract for AgentMode scripts, which the
// harness runs without script options, records the return value apart from
// the output, and awaits effectful calls left pending. %s is the tool name.
const agentScriptContract = `Run a JavaScript script that calls other tools. Only what the script outputs and returns reaches you, so use it to run calls in parallel and to filter or aggregate large results before you read them.

The script is the body of an async function in a QuickJS sandbox: top-level await and return work. There is no fetch, require, file system, network, or timers; the script reaches the outside world only through tools.

Globals:
- tools.<id>(args): calls a tool with one argument object and returns a promise. It resolves to the parsed JSON when the tool's output is JSON, otherwise to the output string. A failed call rejects with an Error carrying the tool's error text; use Promise.allSettled() to keep the calls that succeed. <id> is the tool name with every character outside [A-Za-z0-9_$] replaced by _, plus a leading _ if it would start with a digit.
- text(value): adds output. Strings are added as is, other values as JSON. console.log, info, warn, error, and debug do the same.
- return value: records value as the script's result. It is not printed; you see it in the next turn.
- exit(): ends the script successfully.
- ALL_TOOLS: every tool as { name, description }.
- describeTool(name): resolves to { name, description, schema } for a tool name or id, or undefined.

The next turn shows whether the script completed or failed, its output and its return value. A failed script keeps its partial output. Tool calls are real and are not undone when a script fails. Effectful calls still pending when the script ends are awaited and fail the script; read-only calls still pending are cancelled. At most 16 tool calls run at once; more wait their turn, and more than 1024 pending calls reject. A script that waits on a promise no tool call can settle fails immediately. %s cannot call itself.`

// eagerGlobals documents the eager-mode tool listing globals; catalog mode
// replaces the block with catalogGlobals.
const eagerGlobals = `- ALL_TOOLS: every tool as { name, description }.
- describeTool(name): resolves to { name, description, schema } for a tool name or id, or undefined.`

const catalogGlobals = `- searchTools(query, options) and describeTools(ids, options): find tools and read their TypeScript declarations; see Tool discovery. ALL_TOOLS and describeTool are not available.`

// discoveryDescription documents the catalog-mode discovery globals. The
// group list follows it.
const discoveryDescription = `

Tool discovery:
The tools below are grouped; their declarations are not listed here. Search, then describe, then call.

type ToolMatch = {
  id: string;            // tools: call it as tools[id]; pass to describeTools
  kind: "group" | "tool";
  group: string;
  description: string;   // first line
  signature?: string;    // tools only
  score: number;         // ranking hint, not a probability
};
type ToolDescription = {
  id: string;
  kind: "group" | "tool";
  group: string;
  description: string;
  declaration: string;   // TypeScript for reading, not executed
};
declare function searchTools(query: string, options?: { limit?: number; kind?: "group" | "tool" | "any" }): Promise<ToolMatch[]>;
declare function describeTools(ids: string[], options?: { detail?: "summary" | "full" }): Promise<ToolDescription[]>;
/** Every tool in the catalog, by identifier. Arguments are validated against the tool's schema. */
declare const tools: Readonly<Record<string, (args: object) => Promise<unknown>>>;

searchTools defaults to 5 results (max 20). describeTools takes at most 10 ids and defaults to detail "full". Rejections are Errors with a code: INVALID_QUERY, LIMIT_EXCEEDED, NOT_FOUND, RESULT_TOO_LARGE, or SCHEMA_VALIDATION_FAILED (a tool call whose arguments failed validation; the tool did not run).

Tool groups (search or describe a group to see its tools):`

// maxGroupDescriptionRunes caps each group's description line in the prompt.
const maxGroupDescriptionRunes = 200

// catalogDescription renders the discovery section and one line per group.
func catalogDescription(groups []catalog.GroupInfo) string {
	var b strings.Builder
	b.WriteString(discoveryDescription)
	for _, g := range groups {
		noun := "tools"
		if g.ToolCount == 1 {
			noun = "tool"
		}
		desc := capRunes(strings.TrimSpace(firstLine(g.Description)), maxGroupDescriptionRunes)
		fmt.Fprintf(&b, "\n- %s (%d %s): %s", g.Name, g.ToolCount, noun, desc)
	}
	return b.String()
}

// buildDescription renders the tool description: the script contract, then
// every tool with the first line of its description. Input schemas are
// inlined in order until their estimated size would exceed inlineBudget
// tokens; the rest are left to describeTool.
func buildDescription(name string, tools []boundTool, inlineBudget int) string {
	return fmt.Sprintf(scriptContract, name) + toolList(tools, inlineBudget)
}

// describe renders the full model-facing contract for mode: the script
// contract, then the eager tool list or the discovery section, and the
// classify section when opts.Decider is set, and the state sections when
// opts.KV or opts.Blobs is. opts is normalized by build.
func describe(mode Mode, opts Options, tools []boundTool) string {
	contract := scriptContract
	if mode == AgentMode {
		contract = agentScriptContract
	}
	description := fmt.Sprintf(contract, opts.Name)
	if opts.Catalog != nil {
		description = strings.Replace(description, eagerGlobals, catalogGlobals, 1)
	} else {
		description += toolList(tools, opts.InlineBudget)
	}
	if opts.Decider != nil {
		description = strings.Replace(description, "the script reaches the outside world only through tools.", "the script reaches the outside world only through tools and classify.", 1)
		description = strings.Replace(description, "At most 16 tool calls run at once; more wait their turn, and more than 1024 pending calls reject.", "At most 16 tool and classification calls run at once in total; more wait their turn, and more than 1024 pending calls reject.", 1)
		description += classificationDescription(opts.ClassificationLimits)
	}
	if mode == AgentMode && opts.Agents != nil {
		description += agentsDescription(*opts.Agents)
	}
	if opts.KV != nil {
		description += kvDescription(opts.StateLimits)
	}
	if opts.Blobs != nil {
		description += blobDescription(opts.StateLimits)
	}
	if opts.Catalog != nil {
		description += catalogDescription(opts.Catalog.Groups())
	}
	return description
}

// kvDescription documents store and load under limits l.
func kvDescription(l StateLimits) string {
	return fmt.Sprintf(`

State:
store(key, value) keeps a JSON value under key for later scripts in this session; storing undefined deletes it. load(key) returns a fresh copy of the value, or undefined. Writes become visible to later scripts only if this script ends successfully; until then load sees this script's own writes.
declare function store(key: string, value: unknown): void;
declare function load(key: string): unknown;
Keep it small (IDs, cursors, summaries): one value at most %s of JSON, all values together at most %s, %s keys. e.code is INVALID_KEY or KV_LIMIT_EXCEEDED on a refused store.`, byteSize(l.KVValueBytes), byteSize(l.KVTotalBytes), groupDigits(l.KVKeys))
}

// blobDescription documents blob.write and blob.read under limits l.
func blobDescription(l StateLimits) string {
	return fmt.Sprintf(`

Blobs:
blob.write stores text or JSON and returns {id, size}; the same content always gets the same id. blob.read(id) returns the whole blob as text, or parsed JSON with {as: "json"}; blob.read(id, {offset, length}) returns a byte range as text, with nextOffset for the next chunk. You can read only blobs you wrote or were given.
interface BlobRef { id: string; size: number }
declare const blob: { write(data: unknown): Promise<BlobRef>; read(id: string, opts?: { as?: "text" | "json" }): Promise<unknown>; read(id: string, range: { offset: number; length: number }): Promise<{ data: string; offset: number; nextOffset: number; size: number; eof: boolean }>; };
A blob write is at most %s; a read or chunk at most %s. offset must fall on a character boundary. e.code is BLOB_NOT_FOUND, INVALID_BLOB_ID, BLOB_TOO_LARGE, BLOB_RANGE_INVALID, NOT_TEXT or NOT_JSON.`, byteSize(l.BlobWriteBytes), byteSize(l.BlobReadBytes))
}

// byteSize renders n bytes in MiB or KiB when it is a whole number of them.
func byteSize(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return groupDigits(n) + " bytes"
}

// groupDigits renders a non-negative n with comma thousands separators.
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// toolList renders every tool with the first line of its description,
// inlining input schemas until inlineBudget tokens are used.
func toolList(tools []boundTool, inlineBudget int) string {
	var b strings.Builder
	b.WriteString("\n\nTools:")
	used := 0
	omitted := false
	for _, t := range tools {
		first, _, _ := strings.Cut(t.tool.Description(), "\n")
		fmt.Fprintf(&b, "\n- tools.%s: %s", t.id, strings.TrimSpace(first))
		schema := string(t.tool.Schema())
		cost := (len(schema) + charsPerToken - 1) / charsPerToken
		if !omitted && used+cost <= inlineBudget {
			used += cost
			fmt.Fprintf(&b, "\n  input schema: %s", schema)
		} else {
			omitted = true
		}
	}
	if omitted {
		b.WriteString("\n\nTools listed without an input schema: call describeTool(name) for it.")
	}
	return b.String()
}

// classificationDescription documents the optional model-bound capability.
func classificationDescription(l ClassificationLimits) string {
	return fmt.Sprintf(`

Classification:
- classify({state, questions}) returns a Promise for {model, answers, usage, id?, provider?}; usage has input_tokens, output_tokens and optional cost. Errors reject with Error; use try/catch or Promise.allSettled.
- state and instructions accept strings, objects or arrays. Questions use type: choice (criteria is a nonempty label map; answer choice, optional probabilities/confidence), score (ordered criteria array; answer fractional score, optional probabilities/confidence/legend), or noul (answer noul is a yes probability, not a boolean; optional criteria describes true and false).
- Scripts cannot select the model or override routing. Optional metadata stays absent unless reported. Classification grants no permissions or actions.
- Per-script host limits: %d active classifications, %d admitted calls (queued calls count and never refund); %d questions per call, %d bytes serialized input, %d bytes serialized result. These trusted caps cannot be raised by scripts. Use strings for integers beyond JS Number precision.
- Calls count toward the shared 16 active and 1024 pending limit. Ending the script cancels active calls and discards queued calls. Consumer wrappers must record usage even on errors; printed output is not accounting.`, l.MaxActive, l.MaxCalls, l.MaxQuestions, l.MaxInputBytes, l.MaxResultBytes)
}
