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
	"unicode/utf8"

	"modernc.org/quickjs"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/journal"
)

// prelude defines the script globals on top of the Go functions
// runBindings registers, and installs every binding at its path. Names
// starting with __ are internal.
//
// Host deliveries are tagged: "j" is a JSON value, "t" is tool text that is
// parsed when it is JSON, and "s" is a string delivered as is. Host
// rejections are JSON {message, code?}.
const prelude = `
const __EXIT = {};
const __emitText = __emit;
const __settleScript = __settle;
globalThis.text = (value) => {
  let s = typeof value === "string" ? value : JSON.stringify(value);
  if (s === undefined) s = String(value);
  const overflow = __emitText(s);
  if (overflow) throw new Error(overflow);
};
const __log = (...args) => text(args.map((a) => (typeof a === "string" ? a : JSON.stringify(a) ?? String(a))).join(" "));
globalThis.console = { log: __log, info: __log, warn: __log, error: __log, debug: __log };
globalThis.exit = () => { __settleScript(true, ""); throw __EXIT; };
{
// Only the binding wrappers may reserve ordinals, so the reservation hooks
// live in this block and leave the global object.
const __callHost = __callReserved;
const __unreserveOrdinal = __unreserve;
const __reserveOrdinal = __ordinal;
delete globalThis.__callReserved;
delete globalThis.__unreserve;
delete globalThis.__ordinal;
const __delivered = (out) => {
  const body = out.slice(1);
  if (out[0] === "s") return body;
  if (out[0] === "j") return JSON.parse(body);
  try { return JSON.parse(body); } catch { return body; }
};
const __rejected = (e) => { const r = JSON.parse(e); const err = new Error(r.message); if (r.code) err.code = r.code; throw err; };
const __unserializable = (ordinal, message) => {
  __unreserveOrdinal(ordinal);
  const err = new TypeError(message);
  err.code = "INVALID_VALUE";
  return Promise.reject(err);
};
const __binding = (path, kind) => {
  const classify = kind === "classify";
  return (args) => {
    // The ordinal is reserved before serialization, which can run user code
    // (toJSON, getters) that makes further binding calls.
    const ordinal = __reserveOrdinal();
    let json;
    try { json = JSON.stringify(classify ? args : args ?? {}); } catch (err) { __unreserveOrdinal(ordinal); return Promise.reject(err); }
    if (json === undefined) return __unserializable(ordinal, classify ? "classification input must be JSON-serializable" : "tool arguments must be JSON-serializable");
    return __callHost(ordinal, path, json).then(__delivered, __rejected);
  };
};
const __namespaces = new Map([["tools", Object.create(null)]]);
globalThis.tools = __namespaces.get("tools");
for (const b of JSON.parse(__bindings())) {
  const parts = b.path.split(".");
  let target = globalThis;
  for (let i = 0; i < parts.length - 1; i++) {
    const key = parts.slice(0, i + 1).join(".");
    let ns = __namespaces.get(key);
    if (ns === undefined) { ns = Object.create(null); __namespaces.set(key, ns); target[parts[i]] = ns; }
    target = ns;
  }
  target[parts[parts.length - 1]] = __binding(b.path, b.kind);
}
for (const ns of __namespaces.values()) Object.freeze(ns);
}
`

// eagerPrelude defines the globals that list and describe every tool. Catalog
// mode installs catalogPrelude instead.
const eagerPrelude = `
const __describeTool = __describe;
globalThis.ALL_TOOLS = Object.freeze(JSON.parse(__toolList()).map((t) => Object.freeze(t)));
globalThis.describeTool = async (name) => {
  const s = __describeTool(String(name));
  return s === "" ? undefined : JSON.parse(s);
};
`

// maxErrorChars caps a script's failure message, in UTF-16 code units, before
// it crosses into Go.
const maxErrorChars = 8192

// scriptWrapper runs the script as the body of an async function and reports
// how it ended. %[1]s is the script source, %[2]d is maxErrorChars and %[3]s
// is the mode's handler for the return value.
const scriptWrapper = `(async () => {
%[1]s
})().then(%[3]s).then(
  () => { __settleScript(true, ""); },
  (err) => {
    if (err === __EXIT) return;
    let msg;
    try { msg = String(err); } catch { msg = "script threw a value that cannot be converted to a string"; }
    if (msg.length > %[2]d) msg = msg.slice(0, %[2]d) + " [... " + (msg.length - %[2]d) + " characters omitted]";
    __settleScript(false, msg);
  });
`

// printReturn is the ToolMode return handler: it prints the value.
const printReturn = `(value) => { if (value !== undefined) text(value); }`

// emptyThrowMessage replaces an empty failure message, so a failed script
// always has error text to report.
const emptyThrowMessage = "script threw a value with no message"

// errNeverSettles reports a script that waits on a promise with no tool call
// left to settle it.
var errNeverSettles = errors.New("script is waiting on a promise that can never settle (no tool call is pending)")

// interruptInterval is how often the watcher repeats VM.Interrupt after the
// context ends. QuickJS clears the interrupt flag at the start of each eval and
// job drain, so a single Interrupt can be lost.
const interruptInterval = 10 * time.Millisecond

// Rejection codes scripts see on Error.code.
const (
	codeInvalidValue   = "INVALID_VALUE"
	codeBudgetExceeded = "BUDGET_EXCEEDED"
)

// Delivery tags; see prelude.
const (
	tagJSON   = "j"
	tagText   = "t"
	tagString = "s"
)

// callKind selects the eligibility rule a queued op is dequeued under.
type callKind uint8

const (
	toolCall callKind = iota
	classificationCall
)

// queuedCall is an op waiting for an execution slot. id is its ordinal.
type queuedCall struct {
	kind     callKind
	decision core.DecisionInput // classification input, validated at call time
	id       int
}

// opState is where an op is in its lifecycle.
type opState uint8

const (
	opQueued opState = iota
	opStarted
	opDelivered
	opDeniedState
)

// op is one entry of the op table: a live call that passed the call-time
// checks and was queued under its ordinal. Once it is delivered or denied
// only its summary is kept.
type op struct {
	binding *Binding
	args    json.RawMessage
	// canonical is the canonical JSON of args, kept for the code stream.
	canonical []byte
	kind      callKind
	pc        *quickjs.PromiseCapability
	admission *Admission
	finished  bool // admission finished
	// ctx is the context of the op's Admit and Call; cancel ends it.
	ctx    context.Context
	cancel context.CancelFunc
	state  opState
	// slot reports that the op holds an execution slot (AgentMode).
	slot bool
	// launched reports that the op's binding was invoked (AgentMode).
	launched bool
	// resolved reports that the op has its one terminal op event: denied,
	// settled or abandoned (AgentMode).
	resolved bool
	// attempt is the attempt of the op's latest start; recovery retries
	// raise it (AgentMode).
	attempt int
	// reservation is the reservation journaled with a replayed op's latest
	// start, which recovery charges when that attempt is interrupted.
	reservation *int64
	// outcome is what a denied or settled op delivers to the script.
	outcome settlement
	summary OpSummary
}

// settlement is a finished binding call, delivered to the VM goroutine.
// Exactly one of resolved and rejection is set.
type settlement struct {
	ordinal   int
	resolved  string // tagged delivery
	rejection string // encoded rejection
	code      string
	usage     *core.DecisionUsage
	charge    *budget.Charge
	truncated bool
	original  int
	// external is the locator of an external outcome, whose value is the
	// tagJSON delivery in resolved.
	external json.RawMessage
}

// runResult is what a script produced. err is nil when it succeeded.
type runResult struct {
	output       string
	err          error
	ops          []OpSummary
	returned     json.RawMessage
	completion   json.RawMessage
	pendingAtEnd []OpSummary
}

// run executes code against tools in ToolMode, as the codemode tool does.
func run(ctx context.Context, code string, tools []boundTool, opts Options) runResult {
	s, err := toolScript(ctx, code, tools, opts)
	if err != nil {
		return runResult{err: err}
	}
	r, err := executeScript(ctx, s)
	if err != nil {
		return runResult{err: err}
	}
	return r
}

// executeScript validates s and runs it. The error reports an invalid script or a
// VM that could not be set up; script failures are in runResult.err.
func executeScript(ctx context.Context, s Script) (runResult, error) {
	switch s.Mode {
	case ToolMode, AgentMode:
	default:
		return runResult{}, fmt.Errorf("codemode: unknown mode %d", s.Mode)
	}
	limits, err := normalizeRuntimeLimits(s.Manifest.Limits)
	if err != nil {
		return runResult{}, err
	}
	if err := validateBindings(s.Mode, s.Bindings); err != nil {
		return runResult{}, err
	}
	if err := validateBlobBindings(s.Bindings); err != nil {
		return runResult{}, err
	}
	if s.KV == nil && s.Manifest.StateRevision != 0 {
		return runResult{}, errors.New("codemode: a manifest with a StateRevision needs a KV")
	}
	rec := recorder{journal: s.Journal, stream: s.Stream, execID: s.Manifest.CodeExecutionID, clock: s.Clock}
	var records []journal.Record
	if rec.clock == nil {
		rec.clock = time.Now
	}
	if rec.durable() {
		switch {
		case s.Mode != AgentMode:
			return runResult{}, errors.New("codemode: only AgentMode scripts can be journaled")
		case !journal.ValidStream(s.Stream):
			return runResult{}, fmt.Errorf("codemode: invalid code stream %q", s.Stream)
		case s.Manifest.CodeExecutionID == "":
			return runResult{}, errors.New("codemode: a journaled script needs a CodeExecutionID")
		}
		h, err := rec.open(ctx)
		if err != nil {
			return runResult{}, err
		}
		switch {
		case h.completed != nil:
			return h.completed.run(), nil
		case h.cancelled != nil:
			return runResult{}, h.cancelled.err()
		case len(h.records) > 0:
			if err := checkCompatible(s); err != nil {
				return runResult{}, err
			}
		}
		records = h.records
	}
	var kv *kvState
	if s.KV != nil {
		// Read only for a run that executes the script, so a closed stream
		// stays readable after old revisions are gone.
		id, err := kvCommitID(s.Mode, s.Manifest.CodeExecutionID)
		if err != nil {
			return runResult{}, err
		}
		if kv, err = openKV(ctx, s.KV, s.Manifest.StateRevision, id, limits); err != nil {
			return runResult{}, err
		}
	}
	// The blob bindings are installed with the host's but never hashed: the
	// manifest's catalog hash covers them through its blobs flag, and
	// checkCompatible has already compared it.
	s.Bindings = append(slices.Clone(s.Bindings), blobBindings(s.Blobs, limits)...)
	return runBindings(ctx, s, limits, rec, records, kv)
}

// runBindings runs the manifest source in a fresh VM. The VM, every promise and the op
// table are touched only by the calling goroutine; binding calls run on
// their own goroutines and report back over a channel. records is the code
// stream an AgentMode run replays before it continues live. Replay runs
// under parent alone, so the history it reproduces does not depend on wall
// time; the script deadline bounds the run from the point it goes live (see
// goLive). It returns when the script is done (see runTool and runAgent),
// when nothing can settle it, or when parent or the deadline ends. Calls
// still running then are cancelled and every live admission is finished.
func runBindings(parent context.Context, sc Script, limits RuntimeLimits, rec recorder, records []journal.Record, kv *kvState) (runResult, error) {
	vm, err := quickjs.NewVM()
	if err != nil {
		return runResult{}, fmt.Errorf("start VM: %w", err)
	}
	defer func() { _ = vm.Close() }()
	vm.SetMemoryLimit(limits.MemoryLimit)
	vm.SetMaxStackSize(limits.MaxStackSize)

	s := &scriptState{
		vm:       vm,
		opts:     Options{ClassificationLimits: limits.Classification},
		limits:   limits,
		catalog:  sc.Catalog,
		bindings: slices.Clone(sc.Bindings),
		byPath:   make(map[string]*Binding, len(sc.Bindings)),
		ops:      map[int]*op{},
		reserved: map[int]struct{}{},
		results:  make(chan settlement),
		mode:     sc.Mode,
		parent:   parent,
		deadline: sc.Manifest.Deadline,
		schema:   sc.Output,
		cancel:   sc.Cancel,
		stop:     make(chan struct{}),
		rec:      rec,
		kv:       kv,
		blobs:    sc.Blobs != nil,
		now:      sc.Manifest.ClockStart,
	}
	for i := range s.bindings {
		b := &s.bindings[i]
		s.byPath[b.Path] = b
		s.hasClassify = s.hasClassify || b.Kind == kindClassify
	}
	defer s.releasePending()

	// Interrupt must never race VM.Close, so wait for the watchers to exit
	// before the deferred Close runs.
	defer func() {
		for _, cancel := range s.cancels {
			cancel()
		}
		close(s.stop)
		for _, stop := range s.watchers {
			stop()
		}
	}()
	if s.mode == AgentMode && s.cancel != nil {
		s.watchCancel()
	}
	if len(records) == 0 {
		s.goLive()
	} else {
		s.bind(parent)
	}

	if err := s.register(); err != nil {
		return runResult{}, err
	}
	preludes := []string{prelude, eagerPrelude}
	if s.catalog != nil {
		preludes[1] = catalogPrelude
	}
	if s.kv != nil || s.blobs {
		statePrelude, err := s.statePrelude()
		if err != nil {
			return runResult{}, err
		}
		preludes = append(preludes, statePrelude)
	}
	returnHandler := printReturn
	if s.mode == AgentMode {
		agent, err := s.agentPrelude()
		if err != nil {
			return runResult{}, err
		}
		preludes = append(preludes, agent, determinismPrelude(sc.Manifest.Seed))
		returnHandler = agentReturn
	}
	var evalErr error
	for _, p := range preludes {
		if err := s.eval(s.ctx, p); err != nil {
			evalErr = fmt.Errorf("install globals: %w", err)
			break
		}
	}
	if evalErr == nil {
		evalErr = s.eval(s.ctx, fmt.Sprintf(scriptWrapper, sc.Manifest.Source, maxErrorChars, returnHandler))
	}
	if s.mode == AgentMode {
		return s.runAgent(evalErr, records)
	}
	if evalErr != nil {
		return s.result(s.ctx, evalErr), nil
	}
	return s.runTool(s.ctx)
}

// bind runs the script under ctx from here on: the VM is interrupted once
// ctx ends, and binding calls dequeued from here on run under a context
// that cancelCalls ends. In ToolMode that context is a child of ctx. In
// AgentMode it is a child of parent, so the script deadline never cuts a
// dequeue or an admission short: the deadline is enforced at record
// boundaries, keeping every record's dequeue a function of the script's
// state alone, and bounds each call from its launch (see launchStarts).
func (s *scriptState) bind(ctx context.Context) {
	s.ctx = ctx
	calls := ctx
	if s.mode == AgentMode {
		calls = s.parent
	}
	s.callCtx, s.cancelCalls = context.WithCancel(calls)
	s.cancels = append(s.cancels, s.cancelCalls)
	stop, done := make(chan struct{}), make(chan struct{})
	go watchContext(ctx, s.vm, stop, done)
	s.watchers = append(s.watchers, func() {
		close(stop)
		<-done
	})
}

// goLive binds the run to parent bounded by the script deadline, at the
// point where it starts making new history: before the first evaluation of
// a fresh run, or at the frontier of a replayed one, before the drain after
// its last recorded outcome (see deliverRecord). A deadline that has
// already passed ends a resumed script as a live deadline expiry would,
// once the ops interrupted at the frontier are recovered and before any new
// op starts (see recoverFrontier).
func (s *scriptState) goLive() {
	if s.live {
		return
	}
	s.live = true
	ctx := s.parent
	if !s.deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, s.deadline)
		s.cancels = append(s.cancels, cancel)
	}
	s.bind(ctx)
}

// runTool is the ToolMode loop: ops start as soon as they are called, and
// the run ends as soon as the script settles, committing its kv writes if
// it succeeded. The error is a kv commit failure (*StateError).
func (s *scriptState) runTool(ctx context.Context) (runResult, error) {
	for {
		if err := s.drain(ctx); err != nil {
			return s.result(ctx, err), nil
		}
		if s.settled {
			res := s.result(ctx, nil)
			if err := s.commitKV(s.parent, &res); err != nil {
				return runResult{}, err
			}
			return res, nil
		}
		if len(s.ops) == 0 {
			return s.result(ctx, errNeverSettles), nil
		}
		select {
		case r := <-s.results:
			s.deliver(r)
		case <-ctx.Done():
			return s.result(ctx, ctx.Err()), nil
		}
	}
}

// watchContext interrupts vm once ctx ends, repeating until stop closes.
func watchContext(ctx context.Context, vm *quickjs.VM, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	select {
	case <-ctx.Done():
	case <-stop:
		return
	}
	ticker := time.NewTicker(interruptInterval)
	defer ticker.Stop()
	for {
		vm.Interrupt()
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// scriptState is the VM goroutine's view of one script run.
type scriptState struct {
	// opts carries the normalized classification limits.
	opts                   Options
	limits                 RuntimeLimits
	catalog                *catalog.Catalog
	bindings               []Binding
	byPath                 map[string]*Binding
	hasClassify            bool
	classificationActive   int
	classificationAdmitted int
	vm                     *quickjs.VM
	mode                   Mode
	phase                  phase
	// parent is the caller's context. ctx is what the run is bound to: parent
	// while replaying, parent bounded by deadline once live (see goLive).
	parent, ctx context.Context
	deadline    time.Time
	callCtx     context.Context
	cancelCalls context.CancelFunc
	// cancels and watchers release every context and VM watcher bind
	// created, when the run exits.
	cancels  []context.CancelFunc
	watchers []func()
	// stop closes when the run exits; binding returns after it are discarded.
	stop   chan struct{}
	cancel <-chan CancelRequest
	schema *OutputSchema
	// rec writes the code stream (AgentMode).
	rec recorder
	// kv is the script's view of its KV; nil without one.
	kv *kvState
	// blobs reports that the blob bindings are installed.
	blobs bool
	// now is the AgentMode virtual clock: Manifest.ClockStart, then the
	// stamp of each record whose outcomes were delivered.
	now time.Time
	// recordAt is the stamp of the last committed record.
	recordAt time.Time
	// cancelReq is a CancelRequest taken from cancel and not yet acted on.
	cancelReq *CancelRequest
	// live reports that the run is bound to the script deadline (see
	// goLive).
	live bool
	// replaying reports that replay is applying recorded history; a
	// CancelRequest then abandons the run (see ErrReplayCancelled).
	replaying bool
	// replayFrontier reports that replay is applying the stream's last
	// record (see deliverRecord).
	replayFrontier bool
	// cancelWatch hands cancel to a watcher while JavaScript runs, so a
	// CancelRequest can interrupt it (AgentMode).
	cancelWatch *cancelWatch
	// arrivals holds settlements received and not yet recorded.
	arrivals []settlement
	// completion is the encoded agent.complete intent; returned is the
	// encoded return value.
	completion, returned json.RawMessage
	// latched holds the ops the script was waiting on when it ended, in
	// ordinal order (AgentMode).
	latched []latchedOp
	// cleanedUp and cancelCleanedUp record that the first TERMINAL or
	// CANCELLING record was built.
	cleanedUp, cancelCleanedUp bool
	// grace fires at the cancel grace deadline (CANCELLING).
	grace        *time.Timer
	graceExpired bool
	// ops holds live ops (queued or started, not yet delivered) by ordinal.
	ops map[int]*op
	// done holds the summaries of delivered and denied ops.
	done []OpSummary
	// reserved holds ordinals reserved at JS call time whose call has not
	// reached the host yet.
	reserved    map[int]struct{}
	queue       []queuedCall
	inFlight    int
	lastOrdinal int
	results     chan settlement
	output      []string
	outputBytes int
	overflowed  bool
	settled     bool
	failed      bool
	scriptErr   string
	fatal       error
}

// register installs the Go functions the preludes build on.
func (s *scriptState) register() error {
	type bindingEntry struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	}
	type listEntry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	entries := make([]bindingEntry, len(s.bindings))
	list := []listEntry{}
	for i, b := range s.bindings {
		entries[i] = bindingEntry{Path: b.Path, Kind: b.Kind}
		if b.Kind == kindTool {
			list = append(list, listEntry{Name: b.Target, Description: bindingDescription(&b)})
		}
	}
	entriesJSON, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encode bindings: %w", err)
	}
	listJSON, err := json.Marshal(list)
	if err != nil {
		return fmt.Errorf("encode tool list: %w", err)
	}
	type hostFunc struct {
		name string
		fn   any
	}
	funcs := []hostFunc{
		{"__call", s.call},
		{"__callReserved", s.callReserved},
		{"__ordinal", s.reserveOrdinal},
		{"__unreserve", s.unreserve},
		{"__emit", s.emit},
		{"__settle", s.settleScript},
		{"__bindings", func() string { return string(entriesJSON) }},
	}
	if s.kv != nil {
		funcs = append(funcs,
			hostFunc{"__kvStore", func(key, encoded string, remove bool) string { return s.kv.store(s.parent, key, encoded, remove) }},
			hostFunc{"__kvLoad", s.kv.load})
	}
	if s.mode == AgentMode {
		funcs = append(funcs,
			hostFunc{"__completed", s.completed},
			hostFunc{"__complete", s.complete},
			hostFunc{"__return", s.recordReturn},
			hostFunc{"__validate", s.validate},
			hostFunc{"__outputSchema", s.outputSchema},
			hostFunc{"__now", s.virtualNow})
	}
	if s.catalog == nil {
		funcs = append(funcs,
			hostFunc{"__describe", s.describe},
			hostFunc{"__toolList", func() string { return string(listJSON) }})
	} else {
		d := newDiscovery(s.catalog)
		funcs = append(funcs,
			hostFunc{"__searchTools", d.search},
			hostFunc{"__describeTools", d.describe})
	}
	for _, f := range funcs {
		if err := s.vm.RegisterFunc(f.name, f.fn, false); err != nil {
			return fmt.Errorf("register %s: %w", f.name, err)
		}
	}
	return nil
}

// reserveOrdinal assigns the next ordinal to a binding call at JS call
// time, before its arguments are serialized, so ordinals follow call order
// even when serialization makes further calls or fails. A held reservation
// takes a pending slot; when none is free the ordinal is consumed but not
// held, and is returned negated so the call rejects as over-pending.
func (s *scriptState) reserveOrdinal() int {
	s.lastOrdinal++
	if len(s.ops)+len(s.reserved) >= s.limits.MaxPending {
		return -s.lastOrdinal
	}
	s.reserved[s.lastOrdinal] = struct{}{}
	return s.lastOrdinal
}

// unreserve releases a reservation whose call was rejected before reaching
// the host. The ordinal stays consumed.
func (s *scriptState) unreserve(ordinal int) { delete(s.reserved, ordinal) }

// call is a binding call that reserves its ordinal itself; see
// callReserved.
func (s *scriptState) call(path, argsJSON string) quickjs.Value {
	return s.callReserved(s.reserveOrdinal(), path, argsJSON)
}

// callReserved is a binding call under an ordinal from reserveOrdinal. A
// negated ordinal, reserved without a pending slot, rejects as over-pending
// once the other call-time checks pass. An ordinal that is not reserved, or
// was already used, rejects.
func (s *scriptState) callReserved(ordinal int, path, argsJSON string) quickjs.Value {
	if ordinal < 0 {
		return s.callAt(-ordinal, path, argsJSON, false)
	}
	if _, ok := s.reserved[ordinal]; !ok {
		pc, err := s.vm.NewPromiseCapability()
		if err != nil {
			s.fatal = fmt.Errorf("create promise: %w", err)
			return quickjs.UndefinedValue
		}
		return rejectNow(pc, fmt.Sprintf("ordinal %d is not reserved", ordinal), "")
	}
	delete(s.reserved, ordinal)
	return s.callAt(ordinal, path, argsJSON, true)
}

// callAt runs the call-time checks for the binding call under ordinal,
// queues the op and returns the promise its outcome settles. hasSlot reports
// whether the reservation held a pending slot. Calls that fail a check
// reject at once and are not queued.
func (s *scriptState) callAt(ordinal int, path, argsJSON string, hasSlot bool) quickjs.Value {
	pc, err := s.vm.NewPromiseCapability()
	if err != nil {
		s.fatal = fmt.Errorf("create promise: %w", err)
		return quickjs.UndefinedValue
	}
	if s.completion != nil {
		return rejectNow(pc, completionRequestedMessage, codeCompletionAlreadyRequested)
	}
	b, ok := s.byPath[path]
	if !ok {
		return rejectNow(pc, fmt.Sprintf("unknown tool %q", path), "")
	}
	kind := toolCall
	var decision core.DecisionInput
	if b.Kind == kindClassify {
		kind = classificationCall
		var msg string
		if decision, msg = s.checkClassification(argsJSON); msg != "" {
			return rejectNow(pc, msg, "")
		}
	}
	canonical, err := CanonicalJSON(s.callCtx, json.RawMessage(argsJSON), s.limits.Value)
	if err != nil {
		if errors.Is(err, ErrInvalidValue) {
			return rejectNow(pc, "unsupported or over-limit transport value", codeInvalidValue)
		}
		return rejectNow(pc, err.Error(), "")
	}
	// Shared capacity takes precedence even when the class budget is exhausted.
	if !hasSlot {
		noun := "tool calls"
		if s.hasClassify {
			noun = "calls"
		}
		return rejectNow(pc, fmt.Sprintf("too many %s pending (limit %d)", noun, s.limits.MaxPending), "")
	}
	if kind == classificationCall {
		if s.classificationAdmitted >= s.opts.ClassificationLimits.MaxCalls {
			return rejectNow(pc, "classification call limit exceeded", "")
		}
		s.classificationAdmitted++
	}
	o := &op{
		binding: b,
		args:    json.RawMessage(argsJSON),
		kind:    kind,
		pc:      pc,
		summary: OpSummary{Ordinal: ordinal, Kind: b.Kind, Target: b.Target, ArgsHash: canonicalHash(canonical)},
	}
	if s.rec.durable() && !b.OmitArgs && len(canonical) <= s.limits.Value.Bytes {
		o.canonical = canonical
	}
	s.ops[ordinal] = o
	// Reentrant serialization can queue a later ordinal first; keep the
	// queue in ordinal order.
	q := queuedCall{id: ordinal, kind: kind, decision: decision}
	i, _ := slices.BinarySearchFunc(s.queue, ordinal, func(c queuedCall, id int) int { return cmp.Compare(c.id, id) })
	s.queue = slices.Insert(s.queue, i, q)
	// AgentMode dequeues at the next record boundary instead; see runAgent.
	if s.mode == ToolMode {
		s.startQueued()
	}
	return pc.Promise
}

// rejectNow rejects a call that never became an op.
func rejectNow(pc *quickjs.PromiseCapability, message, code string) quickjs.Value {
	_, _ = pc.Reject.Call(quickjs.UndefinedValue, encodeRejection(message, code))
	pc.Resolve.Free()
	pc.Reject.Free()
	return pc.Promise
}

// startQueued is the ToolMode dequeue: in ordinal order, each eligible op
// is admitted and launched at once, taking a slot, or denied and rejected,
// taking none. It stops when no queued op is eligible.
func (s *scriptState) startQueued() {
	for {
		i := s.nextEligible()
		if i < 0 {
			return
		}
		q := s.queue[i]
		s.queue = slices.Delete(s.queue, i, i+1)
		o := s.ops[q.id]
		s.prepare(o)
		if o.binding.Admit != nil {
			a, err := o.binding.Admit(o.ctx, o.args)
			if err != nil {
				s.deny(q.id, o, err)
				continue
			}
			o.admission = &a
		}
		o.state = opStarted
		s.inFlight++
		if q.kind == classificationCall {
			s.classificationActive++
		}
		go s.launch(o.ctx, q.id, o.binding, o.args)
	}
}

// prepare gives a dequeued op the context its Admit and Call run under,
// which carries its operation ID.
func (s *scriptState) prepare(o *op) {
	id := s.rec.operationID(o.summary.Ordinal)
	o.ctx, o.cancel = context.WithCancel(context.WithValue(s.callCtx, operationIDKey{}, id))
}

// rejection is what a script receives for a failed op: its message, bounded
// like successful text, and e.code.
type rejection struct {
	message, code string
	// truncated reports that message was cut to the result limit; original
	// is then the size of the message before the cut.
	truncated bool
	original  int
}

// boundRejection bounds message to limit bytes as truncateResult bounds
// successful text. Error messages are external data too, so the bound
// applies before they are journaled or delivered.
func boundRejection(message, code string, limit int) rejection {
	if len(message) <= limit {
		return rejection{message: message, code: code}
	}
	return rejection{message: truncateResult(message, limit), code: code, truncated: true, original: len(message)}
}

// denial is the bounded rejection of an op whose admission failed with err.
func denial(err error, limit int) rejection {
	var code string
	var be *BindingError
	switch {
	case errors.As(err, &be):
		code = be.Code
	case errors.Is(err, budget.ErrExceeded):
		code = codeBudgetExceeded
	}
	return boundRejection(err.Error(), code, limit)
}

// deny rejects an op whose admission failed (ToolMode).
func (s *scriptState) deny(ordinal int, o *op, err error) {
	rj := denial(err, s.limits.MaxOpResultBytes)
	delete(s.ops, ordinal)
	o.state = opDeniedState
	o.summary.Status = opDenied
	o.summary.ErrorCode = rj.code
	o.summary.Truncated, o.summary.OriginalBytes = rj.truncated, rj.original
	_, _ = o.pc.Reject.Call(quickjs.UndefinedValue, encodeRejection(rj.message, rj.code))
	o.pc.Resolve.Free()
	o.pc.Reject.Free()
	s.retire(o)
}

// retire keeps only the summary of a finished op and drops its arguments
// and promise, so settled payloads are not held until exit.
func (s *scriptState) retire(o *op) {
	if o.cancel != nil {
		o.cancel()
	}
	s.done = append(s.done, o.summary)
	o.args, o.pc = nil, nil
}

// launch runs one binding call and reports its settlement unless the script
// has ended. It touches no VM or op table state.
func (s *scriptState) launch(ctx context.Context, ordinal int, b *Binding, args json.RawMessage) {
	out, err := b.Call(ctx, args)
	r := newSettlement(ordinal, b.Kind, b.Resolve != nil, out, err, s.limits)
	select {
	case s.results <- r:
	case <-s.stop:
	}
}

// newSettlement turns a binding's return into the settlement JS will
// observe, applying result limits to successful text and error messages
// alike. An external outcome needs a Value and a binding that can resolve
// it (hasResolve), and is rejected rather than truncated over the limit.
func newSettlement(ordinal int, kind string, hasResolve bool, out Outcome, err error, limits RuntimeLimits) settlement {
	r := settlement{ordinal: ordinal, usage: out.Usage, charge: out.Charge}
	if err != nil {
		var code string
		var be *BindingError
		if errors.As(err, &be) {
			code = be.Code
		}
		rj := boundRejection(err.Error(), code, limits.MaxOpResultBytes)
		r.code, r.truncated, r.original = rj.code, rj.truncated, rj.original
		r.rejection = encodeRejection(rj.message, rj.code)
		return r
	}
	switch {
	case out.External != nil:
		switch {
		case !hasResolve || out.Value == nil:
			r.rejection = encodeRejection("binding returned an external outcome without a resolver", "")
		case len(out.Value) > limits.MaxOpResultBytes:
			r.rejection = encodeRejection("result too large", "")
		default:
			r.resolved = tagJSON + string(out.Value)
			r.external = out.External
		}
	case out.Text != "":
		if len(out.Text) > limits.MaxOpResultBytes {
			r.resolved = tagString + truncateResult(out.Text, limits.MaxOpResultBytes)
			r.truncated, r.original = true, len(out.Text)
		} else {
			r.resolved = tagText + out.Text
		}
	case out.Value != nil:
		if kind == kindClassify && len(out.Value) > limits.Classification.MaxResultBytes {
			r.rejection = encodeRejection("classification result exceeds limit", "")
			return r
		}
		r.resolved = tagJSON + string(out.Value)
	default:
		r.resolved = tagText
	}
	return r
}

// truncateResult cuts text to at most limit bytes on a UTF-8 boundary and
// appends a marker with the omitted and original sizes.
func truncateResult(text string, limit int) string {
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + fmt.Sprintf("\n[... truncated: %d of %d bytes omitted]", len(text)-cut, len(text))
}

// deliver settles the promise of a finished op, finishes its admission and
// frees its slot.
func (s *scriptState) deliver(r settlement) {
	o := s.resolve(r)
	if o == nil {
		return
	}
	if r.rejection != "" {
		_, _ = o.pc.Reject.Call(quickjs.UndefinedValue, r.rejection)
	} else {
		_, _ = o.pc.Resolve.Call(quickjs.UndefinedValue, r.resolved)
	}
	o.pc.Resolve.Free()
	o.pc.Reject.Free()
	s.retire(o)
	if s.mode == ToolMode {
		s.startQueued()
	}
}

// resolve records the outcome of a finished op: it takes the op out of the
// op table, frees its slot, finishes its admission and sets its summary. It
// returns nil when the op is no longer live, e.g. abandoned.
func (s *scriptState) resolve(r settlement) *op {
	o, ok := s.ops[r.ordinal]
	if !ok {
		return nil
	}
	delete(s.ops, r.ordinal)
	s.inFlight--
	if o.binding.Kind == kindClassify {
		s.classificationActive--
	}
	o.state = opDelivered
	o.summary.Usage = r.usage
	if o.admission != nil {
		charge := budget.Charge{Units: o.admission.Reservation}
		if r.charge != nil {
			charge = *r.charge
		}
		s.finish(o, charge)
	}
	o.summary.Truncated, o.summary.OriginalBytes = r.truncated, r.original
	if r.rejection != "" {
		o.summary.Status = opSettledError
		o.summary.ErrorCode = r.code
	} else {
		o.summary.Status = opSettledOK
	}
	return o
}

// finish finishes o's admission unless it already was.
func (s *scriptState) finish(o *op, c budget.Charge) {
	if o.admission == nil || o.finished {
		return
	}
	o.finished = true
	if o.admission.Finish != nil {
		o.admission.Finish(c)
	}
}

// encodeRejection encodes a binding rejection for the prelude, which turns
// it into an Error with an optional code.
func encodeRejection(message, code string) string {
	b, err := json.Marshal(struct {
		Message string `json:"message"`
		Code    string `json:"code,omitempty"`
	}{message, code})
	if err != nil {
		return `{"message":"tool call failed"}`
	}
	return string(b)
}

// emit adds one output item. It returns the overflow message when the
// output would exceed the output limit, otherwise "". Items added after the
// script settled are dropped.
func (s *scriptState) emit(text string) string {
	if s.settled {
		return ""
	}
	if s.overflowed {
		return s.overflowMessage()
	}
	// Each item after the first is joined with a newline.
	size := len(text)
	if len(s.output) > 0 {
		size++
	}
	if s.outputBytes+size > s.limits.MaxOutputBytes {
		s.overflowed = true
		return s.overflowMessage()
	}
	s.outputBytes += size
	s.output = append(s.output, text)
	return ""
}

// overflowMessage reports output over the output limit.
func (s *scriptState) overflowMessage() string {
	n := s.limits.MaxOutputBytes
	if n%(1<<20) == 0 {
		return fmt.Sprintf("script output exceeds %d MiB", n>>20)
	}
	return fmt.Sprintf("script output exceeds %d bytes", n)
}

// settleScript is how the script wrapper reports the script's end. A
// failure while ctx has ended is the interrupt ctx triggered surfacing as
// the script's own rejection, as when a continuation is cut off by the
// deadline, so it is reported as fail reports ctx ending.
func (s *scriptState) settleScript(ok bool, msg string) {
	if !ok && s.ctx.Err() != nil {
		s.fail(errors.New(msg))
		return
	}
	s.settle(ok, msg)
}

// settle records how the script ended. The first call wins. It interrupts
// the VM so code still running after exit() stops at once.
func (s *scriptState) settle(ok bool, msg string) {
	if s.settled {
		return
	}
	s.settled = true
	s.failed = !ok
	s.scriptErr = msg
	if s.failed && msg == "" {
		s.scriptErr = emptyThrowMessage
	}
	s.vm.Interrupt()
}

// describe returns a tool's name, description, and schema as JSON, or ""
// when no tool binding has that identifier or name.
func (s *scriptState) describe(name string) string {
	var found *Binding
	for _, match := range []func(*Binding) bool{
		func(b *Binding) bool { return toolID(b) == name },
		func(b *Binding) bool { return b.Target == name },
	} {
		for i := range s.bindings {
			if b := &s.bindings[i]; found == nil && b.Kind == kindTool && match(b) {
				found = b
			}
		}
	}
	if found == nil {
		return ""
	}
	var schema json.RawMessage
	if found.tool != nil {
		schema = found.tool.Schema()
	}
	b, err := json.Marshal(struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
	}{found.Target, bindingDescription(found), schema})
	if err != nil {
		return ""
	}
	return string(b)
}

// bindingDescription is the description of the tool behind b, if known.
func bindingDescription(b *Binding) string {
	if b.tool == nil {
		return ""
	}
	return b.tool.Description()
}

// eval runs source unless ctx has already ended or a CancelRequest was
// taken.
func (s *scriptState) eval(ctx context.Context, source string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.cancelReq != nil {
		return errCancelInterrupted
	}
	if err := s.runJS(func() error { _, err := s.vm.Eval(source, quickjs.EvalGlobal); return err }); err != nil {
		return err
	}
	return s.fatal
}

// drain runs queued promise jobs unless ctx has already ended or a
// CancelRequest was taken.
func (s *scriptState) drain(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.cancelReq != nil {
		return errCancelInterrupted
	}
	if err := s.runJS(func() error { _, err := s.vm.ExecutePendingJobs(); return err }); err != nil {
		return err
	}
	return s.fatal
}

// result reports how the run ended. A settled script reports its own
// outcome. Any other error after ctx ended is reported as a timeout or
// cancellation, since the interrupt ctx triggers surfaces as a VM error or
// as the script's own rejection.
func (s *scriptState) result(ctx context.Context, err error) runResult {
	if s.settled {
		err = nil
		if s.failed {
			err = errors.New(s.scriptErr)
		}
	}
	if s.overflowed {
		err = errors.New(s.overflowMessage())
	}
	if err != nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			err = errors.New("script timed out")
		case ctx.Err() != nil:
			err = errors.New("script cancelled")
		}
	}
	return runResult{output: strings.Join(s.output, "\n"), err: err, ops: s.summaries()}
}

// summaries reports every queued op, in ordinal order, by its state when
// the script ended.
func (s *scriptState) summaries() []OpSummary {
	out := slices.Clone(s.done)
	for _, o := range s.ops {
		sum := o.summary
		switch {
		case o.resolved:
			// The summary already holds the op's final status.
		case o.state == opQueued:
			sum.Status = opDropped
		case o.state == opStarted && !o.launched && s.mode == AgentMode:
			sum.Status = opDropped
		case o.state == opStarted:
			sum.Status = opUnknown
			if o.binding.Effects.ReadOnly {
				sum.Status = opAbandoned
			}
		}
		out = append(out, sum)
	}
	slices.SortFunc(out, func(a, b OpSummary) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return out
}

// releasePending is the exit finalizer: it drops queued ops, frees the
// resolving functions of ops that never finished, and finishes every
// still-live admission with its reservation as an incomplete charge.
// Binding returns after this are discarded.
func (s *scriptState) releasePending() {
	s.queue = nil
	for ordinal, o := range s.ops {
		if o.pc != nil {
			o.pc.Resolve.Free()
			o.pc.Reject.Free()
		}
		if o.admission != nil {
			s.finish(o, budget.Charge{Units: o.admission.Reservation})
		}
		delete(s.ops, ordinal)
	}
}

// maxConcurrent is the execution slot count.
func (s *scriptState) maxConcurrent() int {
	return cmp.Or(s.limits.MaxConcurrent, DefaultMaxConcurrent)
}

// nextEligible returns the queue index of the first op that may start, or
// -1. Only classifications blocked by their active sublimit are skipped.
func (s *scriptState) nextEligible() int {
	// A settled or cancelled script must not start queued work.
	if s.settled || s.phase != phaseRunning {
		return -1
	}
	// Cancellation also prevents dispatch when no VM settlement has occurred.
	if s.callCtx.Err() != nil {
		return -1
	}
	if s.inFlight >= s.maxConcurrent() || len(s.queue) == 0 {
		return -1
	}
	for i, q := range s.queue {
		if q.kind == toolCall || s.classificationActive < s.opts.ClassificationLimits.MaxActive {
			return i
		}
	}
	return -1
}
