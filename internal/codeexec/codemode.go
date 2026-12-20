// Package codemode turns a list of tools into one tool that runs a
// model-written JavaScript script against them, so only the script's output
// reaches the model. Scripts run in a fresh QuickJS VM per call.
package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/state"
)

// Defaults for zero Options fields.
const (
	DefaultName                    = "codemode"
	DefaultMemoryLimit     uintptr = 256 << 20
	DefaultMaxOutputTokens         = 10000
	DefaultInlineBudget            = 3000
)

// Options configures the codemode tool. Zero fields take the defaults.
// Construct Options with keyed fields to allow optional capabilities to grow.
type Options struct {
	// Decider enables the optional classify capability.
	Decider core.Decider
	// ClassificationLimits tightens trusted per-script classification limits.
	ClassificationLimits ClassificationLimits
	// Name is the tool name.
	Name string
	// MemoryLimit caps the script VM's memory, in bytes.
	MemoryLimit uintptr
	// MaxOutputTokens is the output cap for scripts that do not set
	// max_output_tokens. Values above 2097152 are lowered to it.
	MaxOutputTokens int
	// InlineBudget is how many estimated tokens of tool input schemas the
	// description lists. Catalog mode ignores it.
	InlineBudget int
	// Catalog switches codemode to discovery mode: scripts can call every
	// tool in the view, and the description lists groups instead of tools.
	Catalog *catalog.Catalog
	// Agents adds agents.* to an AgentMode description; the caller installs
	// AgentBindings. ToolMode descriptions ignore it.
	Agents *AgentsOptions
	// KV enables store and load over a session's state; nil leaves them
	// undefined.
	KV state.KV
	// Blobs enables blob.write and blob.read over a session's blobs; nil
	// leaves blob undefined.
	Blobs state.Blobs
	// StateLimits tightens the state limits scripts run under and the
	// description states; zero fields take DefaultStateLimits.
	StateLimits StateLimits
}

// inputSchema is the codemode tool's input: the script source.
var inputSchema = json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":"JavaScript source, run as the body of an async function"}},"required":["code"],"additionalProperties":false}`)

// New returns a tool that runs scripts against tools. It returns an error
// when two tool names map to the same script identifier, or when a tool has
// the codemode tool's own name.
//
// Execute does not bound a script's run time unless the script sets
// timeout_ms; callers should pass a context with a deadline. At most 16 total
// tool and classification calls run at once, with 1024 shared pending calls.
// When enabled, classification defaults to 4 active and 64 admitted calls.
// A tool or Decider that ignores ctx cancellation can keep running
// after Execute returns. Scripts call tools directly, so session hooks do not
// see those calls; wrap the tools before passing them in to apply a policy.
func New(tools []core.Tool, opts Options) (core.Tool, error) {
	t, err := build(tools, opts)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// build binds tools and normalizes opts for New and Description.
func build(tools []core.Tool, opts Options) (*codemodeTool, error) {
	limits, err := normalizeClassificationLimits(opts.ClassificationLimits)
	if err != nil {
		return nil, err
	}
	opts.ClassificationLimits = limits
	stateLimits, err := normalizeStateLimits(opts.StateLimits)
	if err != nil {
		return nil, err
	}
	opts.StateLimits = stateLimits
	if opts.Name == "" {
		opts.Name = DefaultName
	}
	if opts.Catalog != nil {
		if len(tools) > 0 {
			return nil, errors.New("codemode: pass tools or Options.Catalog, not both")
		}
		tools = opts.Catalog.Tools()
	}
	for _, t := range tools {
		if t.Name() == opts.Name {
			return nil, fmt.Errorf("codemode: tool %q has the codemode tool's own name", t.Name())
		}
	}
	bound, err := bindTools(tools)
	if err != nil {
		return nil, err
	}
	if opts.Catalog != nil {
		// Discovery ids share one namespace, so a group named like a tool's
		// script identifier would be undescribable.
		groups := make(map[string]bool)
		for _, g := range opts.Catalog.Groups() {
			groups[g.Name] = true
		}
		for _, b := range bound {
			if b.id != b.tool.Name() && groups[b.id] {
				return nil, fmt.Errorf("codemode: group %q collides with the identifier of tool %q", b.id, b.tool.Name())
			}
		}
	}
	if opts.MemoryLimit == 0 {
		opts.MemoryLimit = DefaultMemoryLimit
	}
	if opts.MaxOutputTokens <= 0 {
		opts.MaxOutputTokens = DefaultMaxOutputTokens
	}
	opts.MaxOutputTokens = min(opts.MaxOutputTokens, maxOutputTokensLimit)
	if opts.InlineBudget <= 0 {
		opts.InlineBudget = DefaultInlineBudget
	}
	return &codemodeTool{
		opts:        opts,
		tools:       bound,
		description: describe(ToolMode, opts, bound),
	}, nil
}

// Description returns the model-facing contract for scripts run in mode
// over the tools New(tools, opts) would bind: the script contract, the eager
// tool list or, with a catalog, the discovery contract and group list, and
// the classify contract when opts.Decider is set. ToolMode gives the
// codemode tool's own description. AgentMode states the harness semantics
// instead: no script options, a recorded rather than printed return value,
// and effectful calls awaited at script end. Hosts that present the
// contract outside a tool definition, such as in a system prompt, use it so
// the wording has one source.
func Description(tools []core.Tool, opts Options, mode Mode) (string, error) {
	t, err := build(tools, opts)
	if err != nil {
		return "", err
	}
	return describe(mode, t.opts, t.tools), nil
}

type codemodeTool struct {
	opts        Options
	tools       []boundTool
	description string
}

func (t *codemodeTool) Name() string            { return t.opts.Name }
func (t *codemodeTool) Description() string     { return t.description }
func (t *codemodeTool) Schema() json.RawMessage { return inputSchema }

// Execute runs one script. On failure it returns "" and an error whose text
// is the whole result, partial output included. The output and the failure
// message are each truncated to the output cap.
func (t *codemodeTool) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	start := time.Now()
	var in struct {
		Code *string `json:"code"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", fmt.Errorf("invalid %s input: %w", t.opts.Name, err)
	}
	if in.Code == nil {
		return "", fmt.Errorf("invalid %s input: missing code", t.opts.Name)
	}
	code := *in.Code
	opts, err := parseScriptOptions(code)
	if err != nil {
		return "", errors.New(formatResult(time.Since(start), "", truncateOutput(err.Error(), t.opts.MaxOutputTokens)))
	}
	maxTokens := t.opts.MaxOutputTokens
	if opts.MaxOutputTokens != nil {
		maxTokens = *opts.MaxOutputTokens
	}
	if opts.TimeoutMs != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*opts.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	script, err := toolScript(ctx, code, t.tools, t.opts)
	if err != nil {
		return "", errors.New(formatResult(time.Since(start), "", truncateOutput(err.Error(), maxTokens)))
	}
	res, err := Execute(ctx, script)
	if err != nil {
		return "", errors.New(formatResult(time.Since(start), "", truncateOutput(err.Error(), maxTokens)))
	}
	out := truncateOutput(res.Console, maxTokens)
	if !res.OK {
		return "", errors.New(formatResult(time.Since(start), out, truncateOutput(res.Error, maxTokens)))
	}
	return formatResult(time.Since(start), out, ""), nil
}
