// Package codemode turns a list of tools into one tool that runs a
// model-written JavaScript script against them, so only the script's output
// reaches the model. Scripts run in a fresh QuickJS VM per call.
package codemode

import (
	"context"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/state"
)

// Defaults for zero Options fields.
const (
	DefaultName                    = codeexec.DefaultName
	DefaultMemoryLimit     uintptr = codeexec.DefaultMemoryLimit
	DefaultMaxOutputTokens         = codeexec.DefaultMaxOutputTokens
	DefaultInlineBudget            = codeexec.DefaultInlineBudget
)

// Defaults for zero RuntimeLimits fields.
const (
	DefaultMaxOutputBytes   = codeexec.DefaultMaxOutputBytes
	DefaultMaxOpResultBytes = codeexec.DefaultMaxOpResultBytes
	DefaultMaxConcurrent    = codeexec.DefaultMaxConcurrent
	DefaultMaxPending       = codeexec.DefaultMaxPending
	DefaultMaxStackSize     = codeexec.DefaultMaxStackSize
)

// Default classification limits apply per script, not across the process.
const (
	DefaultClassificationMaxActive      = codeexec.DefaultClassificationMaxActive
	DefaultClassificationMaxCalls       = codeexec.DefaultClassificationMaxCalls
	DefaultClassificationMaxQuestions   = codeexec.DefaultClassificationMaxQuestions
	DefaultClassificationMaxInputBytes  = codeexec.DefaultClassificationMaxInputBytes
	DefaultClassificationMaxResultBytes = codeexec.DefaultClassificationMaxResultBytes
)

// ErrInvalidValue reports a script argument that cannot cross the transport
// boundary or exceeds ValueLimits.
var ErrInvalidValue = codeexec.ErrInvalidValue

// ValueLimits bounds values crossing the JS/Go boundary.
type ValueLimits struct {
	Bytes      int
	Depth      int
	Nodes      int
	Properties int
	Items      int
	Work       int
}

// DefaultValueLimits bounds binding arguments when RuntimeLimits.Value leaves
// a field zero.
var DefaultValueLimits = ValueLimits{
	Bytes:      codeexec.DefaultValueLimits.Bytes,
	Depth:      codeexec.DefaultValueLimits.Depth,
	Nodes:      codeexec.DefaultValueLimits.Nodes,
	Properties: codeexec.DefaultValueLimits.Properties,
	Items:      codeexec.DefaultValueLimits.Items,
	Work:       codeexec.DefaultValueLimits.Work,
}

// ClassificationLimits configures trusted per-script classification caps.
// Zero takes the default; positive values may only tighten it.
type ClassificationLimits struct {
	MaxActive      int
	MaxCalls       int
	MaxQuestions   int
	MaxInputBytes  int
	MaxResultBytes int
}

// StateLimits bounds a script's use of its state stores. Zero fields take
// the defaults; positive values may only tighten them.
type StateLimits struct {
	KVKeyBytes     int
	KVValueBytes   int
	KVTotalBytes   int
	KVKeys         int
	BlobWriteBytes int
	BlobReadBytes  int
}

// DefaultStateLimits are the state limits zero StateLimits fields take.
var DefaultStateLimits = StateLimits{
	KVKeyBytes:     codeexec.DefaultStateLimits.KVKeyBytes,
	KVValueBytes:   codeexec.DefaultStateLimits.KVValueBytes,
	KVTotalBytes:   codeexec.DefaultStateLimits.KVTotalBytes,
	KVKeys:         codeexec.DefaultStateLimits.KVKeys,
	BlobWriteBytes: codeexec.DefaultStateLimits.BlobWriteBytes,
	BlobReadBytes:  codeexec.DefaultStateLimits.BlobReadBytes,
}

// RuntimeLimits bounds one script run in a harness. Zero fields take the
// defaults.
type RuntimeLimits struct {
	MemoryLimit      uintptr
	MaxStackSize     uintptr
	MaxOutputBytes   int
	MaxOpResultBytes int
	MaxConcurrent    int
	MaxPending       int
	Value            ValueLimits
	Classification   ClassificationLimits
	State            StateLimits
}

// Options configures the codemode tool. Zero fields take the defaults.
// Construct Options with keyed fields to allow optional capabilities to grow.
type Options struct {
	// Decider enables the optional classify capability.
	Decider core.Decider
	// ClassificationLimits tightens trusted per-script classification limits.
	ClassificationLimits ClassificationLimits
	// Name is the tool name (default DefaultName).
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

// New returns a tool that runs JavaScript scripts against tools. It returns an
// error when two tool names map to the same script identifier, when a tool has
// the codemode tool's own name, or when options are invalid.
func New(tools []core.Tool, opts Options) (core.Tool, error) {
	return codeexec.New(tools, toInternalOptions(opts))
}

// Description returns the generated tool description for tools and opts.
func Description(tools []core.Tool, opts Options) (string, error) {
	return codeexec.Description(tools, toInternalOptions(opts), codeexec.ToolMode)
}

// OperationID returns the deterministic operation ID attached to ctx when a
// tool is invoked from a durable codemode script, or "" outside a script call.
// Idempotent tools can use it as an idempotency key.
func OperationID(ctx context.Context) string {
	return codeexec.OperationID(ctx)
}

func toInternalOptions(opts Options) codeexec.Options {
	return codeexec.Options{
		Decider:              opts.Decider,
		ClassificationLimits: toInternalClassificationLimits(opts.ClassificationLimits),
		Name:                 opts.Name,
		MemoryLimit:          opts.MemoryLimit,
		MaxOutputTokens:      opts.MaxOutputTokens,
		InlineBudget:         opts.InlineBudget,
		Catalog:              opts.Catalog,
		KV:                   opts.KV,
		Blobs:                opts.Blobs,
		StateLimits:          toInternalStateLimits(opts.StateLimits),
	}
}

func toInternalClassificationLimits(l ClassificationLimits) codeexec.ClassificationLimits {
	return codeexec.ClassificationLimits{
		MaxActive:      l.MaxActive,
		MaxCalls:       l.MaxCalls,
		MaxQuestions:   l.MaxQuestions,
		MaxInputBytes:  l.MaxInputBytes,
		MaxResultBytes: l.MaxResultBytes,
	}
}

func toInternalStateLimits(l StateLimits) codeexec.StateLimits {
	return codeexec.StateLimits{
		KVKeyBytes:     l.KVKeyBytes,
		KVValueBytes:   l.KVValueBytes,
		KVTotalBytes:   l.KVTotalBytes,
		KVKeys:         l.KVKeys,
		BlobWriteBytes: l.BlobWriteBytes,
		BlobReadBytes:  l.BlobReadBytes,
	}
}
