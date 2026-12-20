package codeexec

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/state"
)

// Defaults for zero RuntimeLimits fields.
const (
	DefaultMaxOutputBytes   = maxOutputBytes
	DefaultMaxOpResultBytes = 4 << 20
	DefaultMaxConcurrent    = 16
	DefaultMaxPending       = 1024
	// DefaultMaxStackSize admits plain recursion about 10,000 frames deep
	// (fewer through callbacks such as Array.prototype.map, which use
	// several slots per frame). Each slot costs up to about 3 KiB of Go
	// stack, so a script peaks near 32 MiB, far below the 1 GB Go stack
	// limit that unbounded QuickJS recursion would otherwise hit.
	DefaultMaxStackSize uintptr = 10000
)

// DefaultValueLimits bounds binding arguments when RuntimeLimits.Value
// leaves a field zero. It admits any argument a script can reasonably build.
var DefaultValueLimits = ValueLimits{Bytes: 8 << 20, Depth: 256, Nodes: 1 << 20, Properties: 1 << 20, Items: 1 << 20, Work: 64 << 20}

// RuntimeLimits bounds one script run. Zero fields take the defaults.
type RuntimeLimits struct {
	// MemoryLimit caps the VM's memory, in bytes.
	MemoryLimit uintptr
	// MaxStackSize caps the script's JS call depth, in QuickJS stack slots
	// (about one per call frame). Deeper recursion throws a catchable
	// InternalError "stack overflow" instead of overflowing the Go stack and
	// killing the process.
	MaxStackSize uintptr
	// MaxOutputBytes caps the script's text output.
	MaxOutputBytes int
	// MaxOpResultBytes caps a tool result; longer results are truncated.
	MaxOpResultBytes int
	// MaxConcurrent caps ops running at once.
	MaxConcurrent int
	// MaxPending caps ops awaiting delivery; more calls reject at once.
	MaxPending int
	// Value bounds binding arguments; arguments outside it reject with
	// e.code "INVALID_VALUE".
	Value ValueLimits
	// Classification limits classify ops; positive values may only tighten
	// the defaults.
	Classification ClassificationLimits
	// State limits the script's state stores; positive values may only
	// tighten the defaults.
	State StateLimits
}

// Mode selects the script semantics.
type Mode uint8

const (
	// ToolMode prints the script's return value, as the codemode tool does.
	ToolMode Mode = iota
	// AgentMode is the harness mode: the return value is recorded in
	// Result.Return, agent.* intrinsics are installed, and calls the script
	// leaves pending when it ends fail it (see Execute).
	AgentMode
)

// Script is one script run: its manifest (source, identity, deadline,
// limits and determinism inputs) and the host functions it can call.
type Script struct {
	// Manifest supplies the source, CodeExecutionID, Deadline and Limits.
	// In AgentMode its Seed and ClockStart drive Math.random and the virtual
	// clock; ToolMode keeps the native Date and Math.random.
	Manifest Manifest
	Mode     Mode
	Bindings []Binding
	// Catalog selects discovery globals (searchTools, describeTools) over the
	// catalog view. nil installs ALL_TOOLS and describeTool over the bindings
	// of Kind "tool".
	Catalog *catalog.Catalog
	// Output is the AgentMode output contract behind agent.output; nil
	// leaves agent.output.schema undefined and accepts every value.
	Output *OutputSchema
	// Cancel delivers an AgentMode cancellation with its grace deadline. It
	// is distinct from ctx: ctx ending means the caller is stopping, while
	// Cancel means stop starting work and report what is left unsettled.
	// A request arriving while JavaScript runs interrupts it, so a
	// CPU-bound script cannot hold off the cancellation. One arriving
	// while a resumed run replays its code stream abandons the replay
	// (see ErrReplayCancelled).
	Cancel <-chan CancelRequest
	// Journal, when set, makes an AgentMode run durable: every op state
	// change and the script's end are appended to Stream as code stream
	// records before they are observable. nil runs without a journal. A
	// ToolMode script cannot be journaled.
	Journal journal.Journal
	// Stream is the code stream name; required with Journal.
	Stream string
	// KV is the state store() and load() use, read at
	// Manifest.StateRevision; nil installs neither.
	KV state.KV
	// Blobs is the store blob.write and blob.read use; nil installs no
	// blob global.
	Blobs state.Blobs
	// Clock stamps each code stream record, journaled or not; nil means
	// time.Now. In AgentMode a record's stamp also advances the virtual
	// clock before its outcomes are delivered.
	Clock func() time.Time
}

// Op statuses reported in OpSummary.Status.
const (
	opSettledOK    = "settled_ok"
	opSettledError = "settled_error"
	opDenied       = "denied"
	opAbandoned    = "abandoned"
	opDropped      = "dropped"
	opUnknown      = "unknown"
)

// OpSummary describes one op that was queued, for usage accounting,
// truncation notes and telemetry. Calls rejected before queueing consume an
// ordinal but have no summary.
type OpSummary struct {
	Ordinal  int
	Kind     string
	Target   string
	ArgsHash string
	// Status is "settled_ok", "settled_error", "denied", "abandoned" (a
	// read-only op still running when the script ended), "dropped" (queued
	// but never started) or "unknown" (an effectful op still running when the
	// script ended).
	Status        string
	ErrorCode     string
	Truncated     bool
	OriginalBytes int
	Usage         *core.DecisionUsage
}

// Result is how a script ended.
type Result struct {
	OK bool
	// Return is the transport-encoded return value; nil for undefined, and
	// nil in ToolMode, which prints it instead.
	Return  json.RawMessage
	Console string
	Error   string
	// Completion is the transport-encoded value passed to agent.complete,
	// set only in AgentMode when the script succeeded.
	Completion json.RawMessage
	Ops        []OpSummary
	// PendingAtEnd reports, in AgentMode, the effectful calls the script was
	// still waiting on when it ended, by their final status; any entry failed
	// the script. Read-only calls left pending are reported only in Ops.
	PendingAtEnd []OpSummary
}

// Execute runs a script in a fresh VM. A script failure is reported in
// Result; the error is for invalid scripts or limits and, in AgentMode, for
// a cancellation (*CancelledError, or ErrReplayCancelled before a resumed
// run continues live), ctx ending (ctx.Err()) or a journal failure, and for
// a state store or resolver failure (*StateError). Every live Admission is
// finished before Execute returns.
//
// With Script.KV set, the script reads the map at Manifest.StateRevision
// through store and load, and its writes are committed at that revision
// only if it succeeds: immediately before code.completed is journaled in
// AgentMode, once it settles in ToolMode. A commit that loses to another
// writer fails the script with KV_CONFLICT.
//
// With Script.Journal set, every op start, outcome and the script's end is
// journaled before it takes effect, and nothing is written after Execute
// returns. A journal append that fails twice ends the run with the journal
// error; the failed record may or may not have been written.
//
// A code stream that already holds records is resumed. One closed by
// code.completed returns its recorded Result, and one closed by
// code.cancelled its *CancelledError, without running the script. Any other
// is replayed record by record: the manifest must match this build
// (HostAPIVersion, QuickJSVersion, and CatalogHash of the supplied Bindings
// and Catalog), the script runs again with each recorded outcome delivered
// at its recorded position and nothing invoked or admitted for recorded
// starts, and the run continues live after the last record. Replay does not
// consult wall time: Manifest.Deadline applies once the run continues live,
// from the JavaScript that handles the last record's last outcome, which the
// stopped run never provably finished. One already passed then ends the
// script as a timeout before that JavaScript runs or any new op starts. A stream the script cannot have produced, or an
// incompatible manifest, is a *ReplayError.
//
// Ops started but unresolved at the end of the replayed records were
// interrupted, and one recovery record resolves them before anything new is
// admitted. How depends on the phase the replay reached and on each op's
// effects, which CatalogHash pins. While the script runs, a read-only or
// idempotent op (classify, or a tool that declares those effects) is
// admitted again and re-invoked as a new attempt under the same operation
// ID; every other op may already have run, so it is never run again and
// rejects with "OPERATION_INTERRUPTED". Once the script has ended, read-only ops it was
// waiting on are abandoned and effectful ones settle
// "OPERATION_INTERRUPTED", and the record ends the stream with
// code.completed. A run whose deadline passed while it was down recovers as
// a script that ended at the deadline: nothing is retried.
//
// On a cancellation, ctx or journal error the error is authoritative, and the
// returned Result is partial: OK false, no Completion or PendingAtEnd, but
// Console and Ops as far as the run got, so usage of the ops that settled
// is still reported.
//
// When a ToolMode script ends, ops still running are cancelled. When an
// AgentMode script ends, queued ops are dropped, read-only ops still running
// are cancelled, and effectful ops still running are waited on until
// Manifest.Deadline (or until ctx ends); the script fails if it left any
// effectful op undelivered.
func Execute(ctx context.Context, s Script) (Result, error) {
	r, err := executeScript(ctx, s)
	if err != nil {
		return Result{Console: r.output, Ops: r.ops}, err
	}
	return r.result(), nil
}

// result is the Result a finished run reports.
func (r runResult) result() Result {
	res := Result{OK: r.err == nil, Return: r.returned, Console: r.output, Ops: r.ops, PendingAtEnd: r.pendingAtEnd}
	if res.OK {
		res.Completion = r.completion
	}
	if r.err != nil {
		res.Error = r.err.Error()
	}
	return res
}

// ValidateRuntimeLimits reports whether Execute accepts l, so a host can
// refuse limits at configuration time instead of pinning them in a manifest
// every run of which would fail.
func ValidateRuntimeLimits(l RuntimeLimits) error {
	_, err := normalizeRuntimeLimits(l)
	return err
}

// normalizeRuntimeLimits fills defaults and rejects negative limits.
func normalizeRuntimeLimits(l RuntimeLimits) (RuntimeLimits, error) {
	if l.MaxOutputBytes < 0 || l.MaxOpResultBytes < 0 || l.MaxConcurrent < 0 || l.MaxPending < 0 {
		return RuntimeLimits{}, errors.New("codemode: invalid runtime limits")
	}
	l.MemoryLimit = cmp.Or(l.MemoryLimit, DefaultMemoryLimit)
	l.MaxStackSize = cmp.Or(l.MaxStackSize, DefaultMaxStackSize)
	l.MaxOutputBytes = cmp.Or(l.MaxOutputBytes, DefaultMaxOutputBytes)
	l.MaxOpResultBytes = cmp.Or(l.MaxOpResultBytes, DefaultMaxOpResultBytes)
	l.MaxConcurrent = cmp.Or(l.MaxConcurrent, DefaultMaxConcurrent)
	l.MaxPending = cmp.Or(l.MaxPending, DefaultMaxPending)
	v, d := &l.Value, DefaultValueLimits
	for _, f := range []struct {
		p   *int
		def int
	}{{&v.Bytes, d.Bytes}, {&v.Depth, d.Depth}, {&v.Nodes, d.Nodes}, {&v.Properties, d.Properties}, {&v.Items, d.Items}, {&v.Work, d.Work}} {
		if *f.p < 0 {
			return RuntimeLimits{}, errors.New("codemode: invalid value limits")
		}
		*f.p = cmp.Or(*f.p, f.def)
	}
	c, err := normalizeClassificationLimits(l.Classification)
	if err != nil {
		return RuntimeLimits{}, err
	}
	l.Classification = c
	st, err := normalizeStateLimits(l.State)
	if err != nil {
		return RuntimeLimits{}, err
	}
	l.State = st
	return l, nil
}

// knownKinds are the binding kinds the runtime installs.
var knownKinds = map[string]bool{
	kindTool:        true,
	kindClassify:    true,
	KindAgentSpawn:  true,
	KindAgentResult: true,
	KindAgentCancel: true,
	kindBlobWrite:   true,
	kindBlobRead:    true,
}

// validateBindings rejects bindings the runtime cannot install unambiguously.
func validateBindings(mode Mode, bindings []Binding) error {
	if err := validateAgentBindings(mode, bindings); err != nil {
		return err
	}
	paths := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		if !knownKinds[b.Kind] {
			return fmt.Errorf("codemode: binding %q has unknown kind %q", b.Path, b.Kind)
		}
		if b.Call == nil {
			return fmt.Errorf("codemode: binding %q has no Call", b.Path)
		}
		if slices.Contains(strings.Split(b.Path, "."), "") {
			return fmt.Errorf("codemode: invalid binding path %q", b.Path)
		}
		if paths[b.Path] {
			return fmt.Errorf("codemode: duplicate binding path %q", b.Path)
		}
		paths[b.Path] = true
	}
	// A binding path cannot also be a namespace of another binding.
	for _, b := range bindings {
		for p := b.Path; ; {
			i := strings.LastIndexByte(p, '.')
			if i < 0 {
				break
			}
			p = p[:i]
			if paths[p] {
				return fmt.Errorf("codemode: binding path %q is inside binding %q", b.Path, p)
			}
		}
	}
	return nil
}

// validateBlobBindings rejects host bindings that claim a blob kind or the
// blob namespace: blob bindings live only at their fixed paths and only
// Script.Blobs installs them.
func validateBlobBindings(host []Binding) error {
	for _, b := range host {
		if b.Kind == kindBlobWrite || b.Kind == kindBlobRead {
			return fmt.Errorf("codemode: binding %q has kind %q, which only Script.Blobs installs", b.Path, b.Kind)
		}
		if first, _, _ := strings.Cut(b.Path, "."); first == blobNamespace {
			return fmt.Errorf("codemode: binding path %q is in the reserved %s namespace", b.Path, blobNamespace)
		}
	}
	return nil
}

// toolScript is the ToolMode script the codemode tool runs for code. With
// a KV the script starts from its head; a failure to read it is a
// *StateError.
func toolScript(ctx context.Context, code string, tools []boundTool, opts Options) (Script, error) {
	bindings := toolBindingsFor(tools)
	if opts.Decider != nil {
		bindings = append(bindings, ClassifyBinding(opts.Decider, nil))
	}
	var rev uint64
	if opts.KV != nil {
		var err error
		if rev, err = opts.KV.Head(ctx); err != nil {
			return Script{}, &StateError{Op: "head", Err: err}
		}
	}
	return Script{
		Manifest: Manifest{
			Source:        code,
			Limits:        RuntimeLimits{MemoryLimit: opts.MemoryLimit, Classification: opts.ClassificationLimits, State: opts.StateLimits},
			StateRevision: rev,
		},
		Mode:     ToolMode,
		Bindings: bindings,
		Catalog:  opts.Catalog,
		KV:       opts.KV,
		Blobs:    opts.Blobs,
	}, nil
}
