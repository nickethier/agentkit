package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
)

// Effects are a binding's declared effects. Recovery runs an interrupted
// read-only or idempotent call again; any other call may have run and is
// never run again. A tool binding takes the effects its tool declares
// (core.EffectsOf); the zero value is an unsafe write.
type Effects = core.ToolEffects

// Binding is an async host function, exposed to scripts as a
// Promise-returning function at Path. Every call is one operation with its
// own ordinal.
type Binding struct {
	// Path is the JS property path under globalThis, e.g.
	// "tools.github_search" or "classify".
	Path string
	// Kind is "tool" or "classify". Classify ops are subject to the
	// classification limits. The blob kinds are reserved for the bindings
	// Script.Blobs installs.
	Kind string
	// Target is the stable ID of what the binding calls, e.g. a tool name.
	Target  string
	Effects Effects
	// Admit runs on the VM owner goroutine when the op is dequeued, before
	// Call. nil means always admitted. An error denies the op: it takes no
	// execution slot and is never called.
	Admit func(ctx context.Context, args json.RawMessage) (Admission, error)
	// Call runs the op on its own goroutine. OperationID(ctx) identifies it.
	Call func(ctx context.Context, args json.RawMessage) (Outcome, error)
	// Resolve rebuilds the value of an external outcome from its journaled
	// locator during replay. It must return exactly the bytes the live call
	// delivered; a mismatch is a *StateError.
	Resolve func(ctx context.Context, locator json.RawMessage) (json.RawMessage, error)
	// OmitArgs keeps a call's arguments out of the journal: code.op.started
	// records only argsHash.
	OmitArgs bool

	// tool backs ALL_TOOLS and describeTool for bindings from ToolBindings.
	tool core.Tool
}

// Admission is a budget reservation taken when an op is dequeued. The VM
// owner calls Finish exactly once per Admission.
type Admission struct {
	Reservation int64
	// Finish receives the op's effective charge: Outcome.Charge when the op
	// settled with one, otherwise the reservation as an incomplete charge.
	Finish func(budget.Charge)
}

// Outcome is what a binding call produced.
type Outcome struct {
	// Value is the JSON value delivered to JS, used when Text is "".
	Value json.RawMessage
	// Text is a string result (tools). JS receives it parsed as JSON when it
	// parses and was not truncated, otherwise as a string.
	Text  string
	Usage *core.DecisionUsage
	// Charge is the effective charge when the op had a reservation; nil keeps
	// the whole reservation, since absence of usage is not a refund.
	Charge *budget.Charge
	// External, when set with Value, journals this locator and the SHA-256
	// and length of Value instead of Value. Only durable runs use it; a
	// ToolMode or unjournaled run delivers Value as usual.
	External json.RawMessage
}

// StateError reports a state store or resolver failure that is not the
// script's fault. Resuming the execution may succeed.
type StateError struct {
	Op  string
	Err error
}

// Error names the failed operation and its cause.
func (e *StateError) Error() string { return "codemode: state " + e.Op + ": " + e.Err.Error() }

// Unwrap returns the underlying failure.
func (e *StateError) Unwrap() error { return e.Err }

// BindingError is returned by Call or Admit to reject an op with a code
// scripts can read as e.code.
type BindingError struct{ Code, Message string }

// Error returns the message scripts see as e.message.
func (e *BindingError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Message
}

// Binding kinds the runtime knows how to install and limit.
const (
	kindTool     = "tool"
	kindClassify = "classify"
	// kindBlobWrite and kindBlobRead are the bindings behind blob.write and
	// blob.read, which only Script.Blobs installs (see blobBindings).
	kindBlobWrite = "blob.write"
	kindBlobRead  = "blob.read"
)

// toolPathPrefix is the namespace tool bindings live in.
const toolPathPrefix = "tools."

// codeSchemaValidationFailed is the e.code of a tool call whose arguments
// failed catalog schema validation.
const codeSchemaValidationFailed = "SCHEMA_VALIDATION_FAILED"

// ToolBindings adapts tools into bindings at "tools.<id>" with Kind "tool",
// the Effects each tool declares (core.EffectsOf) and no Admit. It returns an error when two tool names map to
// the same script identifier. A *catalog.ValidationError from a
// catalog-wrapped tool rejects with e.code "SCHEMA_VALIDATION_FAILED".
func ToolBindings(tools []core.Tool) ([]Binding, error) {
	bound, err := bindTools(tools)
	if err != nil {
		return nil, err
	}
	return toolBindingsFor(bound), nil
}

func toolBindingsFor(bound []boundTool) []Binding {
	out := make([]Binding, len(bound))
	for i, b := range bound {
		tool := b.tool
		out[i] = Binding{
			Path:    toolPathPrefix + b.id,
			Kind:    kindTool,
			Target:  tool.Name(),
			Effects: core.EffectsOf(tool),
			tool:    tool,
			Call: func(ctx context.Context, args json.RawMessage) (Outcome, error) {
				text, err := tool.Execute(ctx, args)
				if err != nil {
					if errors.As(err, new(*catalog.ValidationError)) {
						return Outcome{}, &BindingError{Code: codeSchemaValidationFailed, Message: err.Error()}
					}
					return Outcome{}, err
				}
				return Outcome{Text: text}, nil
			},
		}
	}
	return out
}

// ClassifyBinding adapts d into the "classify" binding. Outcome.Usage
// carries the usage d reported even when the call fails, since a failed or
// invalid decision can be billed. admit, when not nil,
// reserves budget for each call before it starts; returning an error wrapping
// budget.ErrExceeded rejects the call with e.code "BUDGET_EXCEEDED".
// Classification is read-only. Input and result size limits are enforced by
// the runtime's ClassificationLimits.
func ClassifyBinding(d core.Decider, admit func(ctx context.Context, in core.DecisionInput) (Admission, error)) Binding {
	b := Binding{
		Path:    kindClassify,
		Kind:    kindClassify,
		Target:  kindClassify,
		Effects: Effects{ReadOnly: true},
		Call: func(ctx context.Context, args json.RawMessage) (Outcome, error) {
			var in core.DecisionInput
			if err := json.Unmarshal(args, &in); err != nil {
				return Outcome{}, errors.New("invalid classification input")
			}
			// A failed or invalid decision may still have been billed, so
			// its reported usage is kept on every return.
			result, err := d.Decide(ctx, in)
			if err != nil {
				return Outcome{Usage: result.Usage}, errors.New("classification failed")
			}
			if err := core.ValidateDecisionResult(in, result); err != nil {
				return Outcome{Usage: result.Usage}, errors.New("invalid classification result")
			}
			value, err := json.Marshal(result)
			if err != nil {
				return Outcome{Usage: result.Usage}, errors.New("invalid classification result")
			}
			return Outcome{Value: value, Usage: result.Usage}, nil
		},
	}
	if admit != nil {
		b.Admit = func(ctx context.Context, args json.RawMessage) (Admission, error) {
			var in core.DecisionInput
			if err := json.Unmarshal(args, &in); err != nil {
				return Admission{}, errors.New("invalid classification input")
			}
			return admit(ctx, in)
		}
	}
	return b
}

// operationIDKey carries the op ID into Admit and Call contexts.
type operationIDKey struct{}

// OperationID returns the stable ID of the op whose Admit or Call received
// ctx, "<Manifest.CodeExecutionID>#<ordinal>", for use as an idempotency key,
// or "" outside a binding call.
func OperationID(ctx context.Context) string {
	id, _ := ctx.Value(operationIDKey{}).(string)
	return id
}

// toolID returns the script identifier of a tool binding.
func toolID(b *Binding) string { return strings.TrimPrefix(b.Path, toolPathPrefix) }
