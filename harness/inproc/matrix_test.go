package inproc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
	"github.com/nickethier/agentkit/state"
)

// The crash-injection matrix (spec §8.2). Each scenario runs once
// uncrashed, counting its K journal appends. Then, for every append k and
// for a crash before and after it is written, a fresh run crashes there,
// everything in memory is dropped, and a new harness resumes from the
// journal to the end. Level two repeats this inside each recovery: the
// recovery run's own K' appends are each crashed before and after, and the
// execution resumed again. Every crash path yields one golden row.
//
// Determinism: the clock steps one second per reading and continues across
// restarts within a path, the seed is fixed, the completer answers by turn,
// and tools release in ordinal order (a call returns only once every
// lower-ordinal call of its script has an outcome in the journal), so each
// path journals the same records on every run.
//
// External events that a crash cannot undo, such as an operator's Cancel,
// are triggers: one fires when the run reaches its point (an append is
// attempted, a tool or the model is called), at most once per path. A
// trigger that fired while the process was dead, or whose effect never
// became durable, is retried by the operator after the restart: Cancel is
// called on the new harness before Resume.

const matrixID = "matrix"

// toolMode is how a matrix tool behaves when called.
type toolMode int

const (
	// toolOrdered returns {"q": q} once every lower ordinal has an outcome.
	toolOrdered toolMode = iota
	// toolImmediate returns {"q": q} at once.
	toolImmediate
	// toolBlocker ignores its context and returns only when the path ends,
	// so its effect stays unknown.
	toolBlocker
	// toolHonoursCtx returns an error once its context ends.
	toolHonoursCtx
	// toolCancels fires the cancel trigger, then blocks like toolBlocker.
	toolCancels
)

// deciderMode is how the matrix Decider behaves.
type deciderMode int

const (
	deciderNone deciderMode = iota
	// deciderOrdered answers once every lower ordinal has an outcome.
	deciderOrdered
	// deciderHonoursCtx blocks until its context ends.
	deciderHonoursCtx
	// deciderClosesOnce closes the harness the first time it is called in a
	// path, as a process stop would, then blocks until its context ends;
	// later calls answer at once.
	deciderClosesOnce
)

type matrixTool struct {
	name string
	mode toolMode
}

// appendHook is a trigger on an append attempt: match picks the attempt,
// and action runs once it has been written. A cancelling hook's action is
// the operator's Cancel, which a restart retries if it never became
// durable.
type appendHook struct {
	match   func(stream string, events []journal.Event) bool
	action  func(p *matrixPath) error
	cancels bool
}

type scenario struct {
	name  string
	turns []string // script per turn; the last repeats
	tools []matrixTool
	// effects declares effects for the named tools; the rest declare none.
	effects map[string]core.ToolEffects
	decider deciderMode
	schema  string
	// quota bounds the budget tree; 0 is unlimited.
	quota int64
	grace time.Duration
	hook  *appendHook
	// cancelOnModelCall makes the turn 1 model call fire the cancel trigger
	// before it returns its response.
	cancelOnModelCall bool
	// flaky fails the first matching append once, after writing it, so the
	// identical retry succeeds.
	flaky func(stream string, events []journal.Event) bool
	// outage fails the first matching append and every later one until the
	// harness stops, without writing.
	outage func(stream string, events []journal.Event) bool
	// check asserts what the scenario proves across its crash paths.
	check func(t *testing.T, rows []matrixRow)
	// shape checks the uncrashed run's journal, so the scenario exercises
	// the history it names.
	shape func(t *testing.T, s *store)
	// children enables agents.* and scripts each child by the route token
	// its task contains; childOrder releases children (see childReleased).
	children   map[string][]string
	childOrder []string
	// maxActive bounds each parent's active children; 0 is unlimited.
	maxActive int
	// seed, when set, builds the journal prefix every path of the scenario
	// starts from, and the row of the live run it was derived from. The
	// matrix then resumes from that prefix and crashes only its
	// continuation.
	seed func(t *testing.T, sc *scenario) (*matrixPath, matrixRow)
	// state gives the execution a matrixState provider and adds the state
	// columns to every row.
	state bool
}

// matrixRow is one crash path's outcome.
type matrixRow struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Output string `json:"output"`
	// InvokedAfterCommit counts op attempts whose op.started record and
	// whose live outcome (settled or abandoned after launch) are both
	// journaled; a recovery's OPERATION_INTERRUPTED or BUDGET_EXCEEDED
	// settlement is not a live outcome.
	InvokedAfterCommit int `json:"invokedAfterCommit"`
	// InFlightBound counts op attempts started without an outcome the
	// journal establishes: interrupted by a crash, superseded by a retry,
	// or left open by a cancel. Each ran its binding at most once, possibly
	// never; whether it did is a race the journal does not record.
	InFlightBound int   `json:"inFlightBound"`
	Reissues      int   `json:"reissues"`
	LedgerUnits   int64 `json:"ledgerUnits"`
	// PendingAtCrash lists ops started without an outcome when a crash
	// hit; only such paths may end differently from the uncrashed run.
	PendingAtCrash []string `json:"pendingAtCrash,omitempty"`
	// MaxClassifyAttempt is the highest classify attempt journaled.
	MaxClassifyAttempt int `json:"maxClassifyAttempt,omitempty"`
	// MaxToolAttempt is the highest tool attempt journaled, when recovery
	// retried a tool.
	MaxToolAttempt int `json:"maxToolAttempt,omitempty"`
	// KV is the execution scope's final map as canonical JSON, and KVHead
	// its revision.
	KV     string `json:"kv,omitempty"`
	KVHead uint64 `json:"kvHead,omitempty"`
	// Blobs counts the blobs readable in the scope.
	Blobs int `json:"blobs,omitempty"`
	// OrphanBlobs counts stored blobs that neither a kv value nor a settled
	// blob.write names.
	OrphanBlobs int `json:"orphanBlobs,omitempty"`
	// DanglingRefs counts blob ids named by a kv value or a settled
	// blob.write with no stored bytes.
	DanglingRefs int `json:"danglingRefs,omitempty"`
}

// store is the durable journal shared by the runs of one path. It tracks
// stream names so a path can be copied, and signals every append so
// ordered tools can wait for outcomes.
type store struct {
	mu      sync.Mutex
	mem     *journal.Memory
	streams []string
	changed chan struct{}
	// log is every append in global order, for failure reports.
	log []string
}

func newStore() *store {
	return &store{mem: journal.NewMemory(), changed: make(chan struct{})}
}

func (s *store) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	rec, err := s.mem.Append(ctx, stream, expected, events)
	if err == nil {
		s.mu.Lock()
		if !slices.Contains(s.streams, stream) {
			s.streams = append(s.streams, stream)
		}
		for _, e := range events {
			s.log = append(s.log, stream+" "+e.Kind+" "+e.OperationID)
		}
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
	}
	return rec, err
}

func (s *store) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	return s.mem.Range(ctx, stream, after, limit)
}

// copy returns an independent store holding the same records.
func (s *store) copy(t *testing.T) *store {
	t.Helper()
	c := newStore()
	s.mu.Lock()
	streams := slices.Clone(s.streams)
	s.mu.Unlock()
	for _, name := range streams {
		recs, err := s.mem.Range(context.Background(), name, 0, 0)
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		for _, r := range recs {
			if _, err := c.Append(context.Background(), name, r.Seq-1, r.Events); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
	}
	return c
}

// await blocks until cond holds or ctx ends.
func (s *store) await(ctx context.Context, cond func() bool) error {
	for {
		s.mu.Lock()
		ch := s.changed
		s.mu.Unlock()
		if cond() {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *store) codeStreams() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, name := range s.streams {
		if strings.HasSuffix(name, "/code") {
			out = append(out, name)
		}
	}
	return out
}

func (s *store) events(stream string) []journal.Event {
	recs, _ := s.mem.Range(context.Background(), stream, 0, 0)
	var out []journal.Event
	for _, r := range recs {
		out = append(out, r.Events...)
	}
	return out
}

// lowerOrdinalsSettled reports whether every op of opID's script with a
// lower ordinal that has started also has an outcome.
func (s *store) lowerOrdinalsSettled(opID string) bool {
	i := strings.LastIndexByte(opID, '#')
	n, _ := strconv.Atoi(opID[i+1:])
	open := map[int]bool{}
	for _, e := range s.events(opID[:i] + "/code") {
		ordinal := ordinalOf(e)
		switch e.Kind {
		case codeexec.KindOpStarted:
			open[ordinal] = true
		case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
			delete(open, ordinal)
		}
	}
	for o := range open {
		if o < n {
			return false
		}
	}
	return true
}

// ordinalOf returns an op event's ordinal from its operation ID.
func ordinalOf(e journal.Event) int {
	i := strings.LastIndexByte(e.OperationID, '#')
	if i < 0 {
		return 0
	}
	n, _ := strconv.Atoi(e.OperationID[i+1:])
	return n
}

// openOps lists the ops started without an outcome in every code stream
// not closed by code.completed or code.cancelled.
func (s *store) openOps() []string {
	var out []string
	for _, name := range s.codeStreams() {
		open := map[string]bool{}
		closed := false
		for _, e := range s.events(name) {
			switch e.Kind {
			case codeexec.KindOpStarted:
				open[e.OperationID] = true
			case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
				delete(open, e.OperationID)
			case codeexec.KindCodeCompleted, codeexec.KindCodeCancelled:
				closed = true
			}
		}
		if !closed {
			for op := range open {
				out = append(out, op)
			}
		}
	}
	slices.Sort(out)
	return out
}

// terminal reports whether the session holds a terminal event.
func (s *store) terminal() bool {
	return s.sessionHas(kindCompleted) || s.sessionHas(kindCancelled) || s.sessionHas(kindFailed)
}

func (s *store) sessionHas(kind string) bool {
	for _, e := range s.events(matrixID + "/session") {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

// matrixPath is one crash path: the durable store and what survives a
// restart (the clock, the counters of external effects and which triggers
// fired). Everything else is rebuilt on each run.
type matrixPath struct {
	t  *testing.T
	sc *scenario

	mu      sync.Mutex
	store   *store
	now     time.Time
	tools   map[string]int // tool invocations by operation ID
	decides map[string]int // decider invocations by operation ID
	fired   map[string]bool
	pending []string
	// blobs holds the stored bytes by scope and blob ID, and stateCalls
	// the blob store calls by operation ID: one per blob.write or blob.read
	// invocation.
	blobs      map[string]map[string][]byte
	stateCalls map[string]int
	// release unblocks blocker tools when the path ends.
	release chan struct{}

	// Per run.
	h *inproc.Harness
	// waiting counts, per child, the parent bindings waiting on it;
	// cancelled marks children a Cancel reached.
	waiting   map[string]int
	cancelled map[string]bool
	// parked counts, per child, appends held at the gate.
	parked  map[string]int
	tree    *budget.Tree
	outage  bool
	crashed chan struct{}
	calls   int
	// retrieved records that the run found the execution already
	// terminal, so it ran nothing and only retrieved the outcome.
	retrieved bool
}

var errOutage = errors.New("matrix: journal outage")

func newMatrixPath(t *testing.T, sc *scenario) *matrixPath {
	return &matrixPath{
		t: t, sc: sc, store: newStore(), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		tools: map[string]int{}, decides: map[string]int{}, fired: map[string]bool{}, release: make(chan struct{}),
		blobs: map[string]map[string][]byte{}, stateCalls: map[string]int{},
	}
}

// fork copies the path at this point, so several continuations can be run
// from one crash.
func (p *matrixPath) fork() *matrixPath {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := newMatrixPath(p.t, p.sc)
	c.store = p.store.copy(p.t)
	c.now = p.now
	for k, v := range p.tools {
		c.tools[k] = v
	}
	for k, v := range p.decides {
		c.decides[k] = v
	}
	for k, v := range p.fired {
		c.fired[k] = v
	}
	for scope, stored := range p.blobs {
		c.blobs[scope] = map[string][]byte{}
		for id, data := range stored {
			c.blobs[scope][id] = bytes.Clone(data)
		}
	}
	for k, v := range p.stateCalls {
		c.stateCalls[k] = v
	}
	c.pending = slices.Clone(p.pending)
	return c
}

// end releases every tool still blocked in this path's runs.
func (p *matrixPath) end() {
	close(p.release)
}

func (p *matrixPath) clock() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = p.now.Add(time.Second)
	return p.now
}

// fire marks trigger name fired, reporting whether it had not fired yet.
func (p *matrixPath) fire(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fired[name] {
		return false
	}
	p.fired[name] = true
	return true
}

func (p *matrixPath) hasFired(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fired[name]
}

func (p *matrixPath) isCrashed() bool {
	select {
	case <-p.crashed:
		return true
	default:
		return false
	}
}

func (p *matrixPath) markCrashed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.crashed:
	default:
		close(p.crashed)
	}
}

// cancel delivers the operator's Cancel to the running harness and waits
// until it is accepted or the process crashes.
func (p *matrixPath) cancel() error {
	done := make(chan struct{})
	p.mu.Lock()
	h := p.h
	p.mu.Unlock()
	go func() {
		_ = h.Cancel(context.Background(), matrixID, "operator stop")
		close(done)
	}()
	select {
	case <-done:
		if p.isCrashed() {
			return journaltest.ErrCrashed
		}
		return nil
	case <-p.crashed:
		return journaltest.ErrCrashed
	}
}

// triggers names the triggers the scenario's uncrashed run must fire.
func (sc *scenario) triggers() []string {
	var out []string
	if sc.hook != nil {
		out = append(out, sc.hook.trigger())
	}
	if sc.cancelOnModelCall || slices.ContainsFunc(sc.tools, func(t matrixTool) bool { return t.mode == toolCancels }) {
		out = append(out, "cancel")
	}
	if sc.flaky != nil {
		out = append(out, "flaky")
	}
	if sc.outage != nil {
		out = append(out, "outage")
	}
	if sc.decider == deciderClosesOnce {
		out = append(out, "close")
	}
	return out
}

// hookJournal sits above the crash point: it counts append attempts and
// runs triggers, reporting a crash that happens while a trigger runs as the
// failure of the append that triggered it.
type hookJournal struct {
	p     *matrixPath
	inner journal.Journal
}

func (j hookJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	p := j.p
	if err := p.gateChild(ctx, stream, events); err != nil {
		return journal.Record{}, err
	}
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	hook := p.sc.hook
	triggered := hook != nil && hook.match(stream, events) && p.fire(hook.trigger())
	rec, err := j.inner.Append(ctx, stream, expected, events)
	if errors.Is(err, journaltest.ErrCrashed) {
		p.markCrashed()
	}
	if err != nil || !triggered {
		return rec, err
	}
	if err := hook.action(p); err != nil {
		if !errors.Is(err, journaltest.ErrCrashed) {
			p.t.Errorf("%s: trigger: %v", p.sc.name, err)
		}
		return journal.Record{}, err
	}
	return rec, nil
}

func (j hookJournal) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	recs, err := j.inner.Range(ctx, stream, after, limit)
	if errors.Is(err, journaltest.ErrCrashed) {
		j.p.markCrashed()
	}
	return recs, err
}

// faultJournal sits below the crash point and injects the scenario's
// transient append failures.
type faultJournal struct{ p *matrixPath }

func (j faultJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	p, sc := j.p, j.p.sc
	if sc.outage != nil {
		p.mu.Lock()
		down := p.outage
		p.mu.Unlock()
		if down || (sc.outage(stream, events) && p.fire("outage")) {
			p.mu.Lock()
			p.outage = true
			p.mu.Unlock()
			return journal.Record{}, errOutage
		}
	}
	if sc.flaky != nil && sc.flaky(stream, events) && p.fire("flaky") {
		if _, err := p.store.Append(ctx, stream, expected, events); err != nil {
			return journal.Record{}, err
		}
		return journal.Record{}, errors.New("matrix: reply lost")
	}
	return p.store.Append(ctx, stream, expected, events)
}

func (j faultJournal) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	return j.p.store.Range(ctx, stream, after, limit)
}

// matrixCompleter answers each turn with that turn's script, whatever the
// attempt, so a reissued call gets the same response.
type matrixCompleter struct{ p *matrixPath }

func (c matrixCompleter) Stream(ctx context.Context, params core.CompleteParams) (*core.StreamIter, error) {
	turn := 1
	for _, m := range params.Messages {
		if m.Role == core.RoleAssistant {
			turn++
		}
	}
	turns := c.p.sc.turns
	if route := c.p.routeOfParams(params); route != "" {
		turns = c.p.sc.children[route]
		if !slices.Contains(c.p.sc.childOrder, route) {
			// An unreleased child runs only to be cancelled.
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	code := turns[min(turn, len(turns))-1]
	if c.p.sc.cancelOnModelCall && turn == 1 && c.p.fire("cancel") {
		_ = c.p.cancel()
	}
	input, _ := json.Marshal(map[string]string{"code": code})
	resp := core.CompleteResponse{
		Content:    []core.ContentBlock{&core.ToolCallBlock{ID: fmt.Sprintf("call_%d", turn), Name: "codemode", Input: input}},
		StopReason: "tool_use",
		Usage:      core.Usage{InputTokens: 10, OutputTokens: 3},
	}
	return core.NewStreamIter(nil, resp, nil), nil
}

// matrixAccounting makes every model call reserve and cost 20 units and
// every decision reserve 100 units (100000 for state "big") and cost 22, so
// ledger arithmetic is easy to follow.
type matrixAccounting struct{}

func (matrixAccounting) EstimateCompletion(core.CompleteParams) (int64, error) { return 10, nil }
func (matrixAccounting) EstimateDecision(in core.DecisionInput) (int64, error) {
	if in.State == "big" {
		return 100000, nil
	}
	return 100, nil
}
func (matrixAccounting) Completion(core.Usage, error) budget.Charge {
	return budget.Charge{Units: 20, Complete: true}
}
func (matrixAccounting) Decision(u *core.DecisionUsage, err error) budget.Charge {
	if u == nil || err != nil {
		return budget.Charge{}
	}
	return budget.Charge{Units: 22, Complete: true}
}

type matrixDecider struct{ p *matrixPath }

func (d matrixDecider) Decide(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
	p := d.p
	p.mu.Lock()
	p.decides[codeexec.OperationID(ctx)]++
	p.mu.Unlock()
	answer := func() (core.DecisionResult, error) {
		answers := map[string]core.DecisionAnswer{}
		for id := range in.Questions {
			answers[id] = &core.NoulAnswer{Noul: 1}
		}
		return core.DecisionResult{Model: "decider", Answers: answers, Usage: &core.DecisionUsage{InputTokens: 20, OutputTokens: 2}}, nil
	}
	switch p.sc.decider {
	case deciderOrdered:
		if err := p.store.await(ctx, func() bool { return p.store.lowerOrdinalsSettled(codeexec.OperationID(ctx)) }); err != nil {
			return core.DecisionResult{}, err
		}
		return answer()
	case deciderClosesOnce:
		if !p.fire("close") {
			return answer()
		}
		p.mu.Lock()
		h := p.h
		p.mu.Unlock()
		go func() { _ = h.Close() }()
	}
	<-ctx.Done()
	return core.DecisionResult{}, ctx.Err()
}

// tool builds the scenario's tool spec. A tool declaring the scenario's
// effects for it may run once per journaled attempt (see checkInvocations);
// any other runs at most once per op. An idempotent tool also returns the
// operation ID it ran under, its idempotency key.
func (p *matrixPath) tool(spec matrixTool) core.Tool {
	effects := p.sc.effects[spec.name]
	retryable := effects.ReadOnly || effects.Idempotent
	t := funcTool{name: spec.name, description: "Matrix tool " + spec.name + ".", fn: func(ctx context.Context, args json.RawMessage) (string, error) {
		op := codeexec.OperationID(ctx)
		p.mu.Lock()
		p.tools[op]++
		n := p.tools[op]
		p.mu.Unlock()
		if n > 1 && !retryable {
			p.t.Errorf("%s: tool op %s invoked %d times", p.sc.name, op, n)
		}
		var in struct {
			Q  string `json:"q"`
			Op string `json:"op,omitempty"`
		}
		_ = json.Unmarshal(args, &in)
		if effects.Idempotent {
			in.Op = op
		}
		out, _ := json.Marshal(in)
		switch spec.mode {
		case toolOrdered:
			if err := p.store.await(ctx, func() bool { return p.store.lowerOrdinalsSettled(op) }); err != nil {
				return "", err
			}
		case toolBlocker:
			<-p.release
			return "", errors.New("released at path end")
		case toolHonoursCtx:
			<-ctx.Done()
			return "", ctx.Err()
		case toolCancels:
			if p.fire("cancel") {
				_ = p.cancel()
			}
			<-p.release
			return "", errors.New("released at path end")
		}
		return string(out), nil
	}}
	if effects == (core.ToolEffects{}) {
		return t
	}
	return core.WithEffects(t, effects)
}

// level is how one process lifetime of a path ended: crashed, or with the
// execution's terminal outcome; appends counts the appends it attempted.
type level struct {
	result  harness.Result
	err     error
	crashed bool
	appends int
}

// runLevel runs the execution from the path's journal until it is
// terminal or the append crashAt crashes (0 never crashes).
func (p *matrixPath) runLevel(crashAt int, before bool) level {
	t := p.t
	cj := &journaltest.Crashing{Inner: faultJournal{p}, At: crashAt, Before: before}
	p.calls = 0
	p.crashed = make(chan struct{})
	tools := make([]core.Tool, len(p.sc.tools))
	for i, spec := range p.sc.tools {
		tools[i] = p.tool(spec)
	}
	var cat *catalog.Catalog
	if len(tools) > 0 {
		cat = newCatalog(t, tools...)
	}
	req := request(matrixID, harness.Limits{MaxTurns: 4, MaxCorrections: 3})
	req.Tools = harness.ToolGrant{All: true}
	if p.sc.schema != "" {
		req.Output.Schema = json.RawMessage(p.sc.schema)
	}
	first := len(p.store.events(matrixID+"/session")) == 0 && !p.isCrashed()
	for {
		p.tree = budget.NewTree(budget.Limits{TokenQuota: p.sc.quota, MaxActiveChildrenPerParent: p.sc.maxActive})
		p.mu.Lock()
		p.waiting, p.cancelled, p.parked = map[string]int{}, map[string]bool{}, map[string]int{}
		p.mu.Unlock()
		tracker := &waitTracker{p: p}
		cfg := inproc.Config{
			Completer:         matrixCompleter{p},
			Model:             "test-model",
			Journal:           hookJournal{p: p, inner: cj},
			Accounting:        matrixAccounting{},
			Budget:            p.tree,
			Catalog:           cat,
			MaxResponseTokens: 10,
			CancelGrace:       p.sc.grace,
			Clock:             p.clock,
			Seed:              func() [16]byte { return [16]byte{7} },
		}
		if p.sc.decider != deciderNone {
			cfg.Decider = matrixDecider{p}
		}
		if p.sc.children != nil {
			cfg.Children = &inproc.ChildConfig{Harness: tracker}
		}
		if p.sc.state {
			cfg.State = matrixState{p: p, j: cfg.Journal}
		}
		h, err := inproc.New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		tracker.h = h
		inproc.SetTeardownHooks(h, nil, p.markCancelled)
		p.mu.Lock()
		p.h = h
		p.outage = false
		p.mu.Unlock()
		result, err := p.runOnce(h, req, first)
		first = false
		_ = h.Close()
		p.checkReservations()
		switch {
		case p.isCrashed():
			p.pending = append(p.pending, p.store.openOps()...)
			return level{crashed: true, appends: p.calls}
		case errors.Is(err, inproc.ErrClosed), errors.Is(err, errOutage):
			continue
		case err == nil:
			return level{result: result, appends: p.calls}
		}
		var ae *harness.ExecutionError
		if !errors.As(err, &ae) {
			t.Fatalf("%s: run ended with %v", p.sc.name, err)
		}
		return level{result: result, err: err, appends: p.calls}
	}
}

// runOnce starts or resumes the execution on h and waits for it. A cancel
// trigger that fired without its request becoming durable is retried first.
func (p *matrixPath) runOnce(h *inproc.Harness, req harness.Request, first bool) (harness.Result, error) {
	ctx := context.Background()
	var e harness.Execution
	var err error
	p.retrieved = false
	if first {
		e, err = h.Start(ctx, req)
	} else {
		if p.hasFired("cancel") && !p.store.sessionHas(kindCancelRequested) && p.store.sessionHas(kindCreated) {
			ownerless := !p.store.terminal()
			if err := h.Cancel(ctx, matrixID, "operator stop"); err != nil {
				return harness.Result{}, err
			}
			// No owner ran: Cancel itself made the execution terminal
			// and must have restored its ledger.
			if ownerless && !p.isCrashed() {
				p.checkLedger("ownerless Cancel")
			}
		}
		p.retrieved = p.store.terminal()
		e, err = h.Resume(ctx, matrixID)
		if errors.Is(err, harness.ErrNotFound) {
			e, err = h.Start(ctx, req)
		}
	}
	if err != nil {
		return harness.Result{}, err
	}
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := e.Wait(wctx)
	if errors.Is(err, context.DeadlineExceeded) {
		p.t.Fatalf("%s: execution hung", p.sc.name)
	}
	return result, err
}

// checkReservations requires every reservation of the stopped run to be
// finished: the tree holds no reserved units.
func (p *matrixPath) checkReservations() {
	deadline := time.Now().Add(5 * time.Second)
	for {
		units, _ := p.tree.Total()
		var charged int64
		for _, id := range p.store.executions() {
			c, _ := p.tree.Usage(id)
			charged += c
		}
		if units == charged {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: %d units still reserved after the harness stopped", p.sc.name, units-charged)
		}
		time.Sleep(time.Millisecond)
	}
}

// checkLedger requires the run's budget tree to hold exactly the ledger
// recomputed from the journal.
func (p *matrixPath) checkLedger(when string) {
	t := p.t
	t.Helper()
	for _, id := range p.store.executions() {
		units, calls := journalLedger(t, p.store, id)
		if charged, treeCalls := p.tree.Usage(id); charged != units || treeCalls != calls {
			t.Errorf("%s %s: %s budget tree (%d units, %d calls), journal ledger (%d, %d)", p.sc.name, when, id, charged, treeCalls, units, calls)
		}
	}
}

// row summarises the path once its execution is terminal.
func (p *matrixPath) row(name string, result harness.Result, err error) matrixRow {
	t := p.t
	r := matrixRow{Path: name}
	var ae *harness.ExecutionError
	switch {
	case err == nil:
		r.Status, r.Output = string(harness.StateCompleted), string(result.Output)
	case errors.As(err, &ae) && ae.Code == harness.CodeCancelled:
		r.Status = string(harness.StateCancelled)
		st, sErr := newStatusReader(t, p).Status(context.Background(), matrixID)
		if sErr != nil {
			t.Fatalf("Status: %v", sErr)
		}
		ids := []string{}
		for _, op := range st.UncertainOps {
			ids = append(ids, op.ID)
		}
		r.Output = "uncertain " + strings.Join(ids, ",")
	default:
		r.Status, r.Output = string(harness.StateFailed), string(ae.Code)
	}
	r.InvokedAfterCommit, r.InFlightBound = p.checkInvocations(name)
	for _, e := range p.store.events(matrixID + "/session") {
		if e.Kind == kindRequested && decode[inproc.ModelRequested](t, e).Reissue {
			r.Reissues++
		}
	}
	r.LedgerUnits, _ = journalLedger(t, p.store, matrixID)
	if p.retrieved {
		p.checkLedger(name + " (outcome retrieved)")
	} else {
		p.checkLedger(name + " (recovered)")
	}
	slices.Sort(p.pending)
	p.pending = slices.Compact(p.pending)
	r.PendingAtCrash = p.pending
	for _, name := range p.store.codeStreams() {
		for _, e := range p.store.events(name) {
			if e.Kind == codeexec.KindOpStarted {
				switch s := decode[codeexec.OpStarted](t, e); {
				case s.Kind == "classify":
					r.MaxClassifyAttempt = max(r.MaxClassifyAttempt, s.Attempt)
				case s.Attempt > 1:
					r.MaxToolAttempt = max(r.MaxToolAttempt, s.Attempt)
				}
			}
		}
	}
	if p.sc.state {
		p.stateColumns(&r)
	}
	p.checkStreams(name)
	p.checkChildren(name)
	return r
}

// stateColumns fills r's state columns from the path's kv stream, blob
// store and code streams.
func (p *matrixPath) stateColumns(r *matrixRow) {
	t := p.t
	ctx := context.Background()
	kv, err := state.NewKV(p.store, kvStream(matrixID))
	if err != nil {
		t.Fatalf("NewKV: %v", err)
	}
	head, err := kv.Head(ctx)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	m, err := kv.At(ctx, head)
	if err != nil {
		t.Fatalf("At: %v", err)
	}
	// encoding/json sorts map keys, and kv values are canonical already.
	enc, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encode kv: %v", err)
	}
	r.KV, r.KVHead = string(enc), head
	refs := map[string]bool{}
	for _, v := range m {
		var id string
		if json.Unmarshal(v, &id) == nil && state.ValidID(id) {
			refs[id] = true
		}
	}
	for _, stream := range p.store.codeStreams() {
		writes := map[string]bool{}
		for _, e := range p.store.events(stream) {
			switch e.Kind {
			case codeexec.KindOpStarted:
				if decode[codeexec.OpStarted](t, e).Kind == "blob.write" {
					writes[e.OperationID] = true
				}
			case codeexec.KindOpSettled:
				if s := decode[codeexec.OpSettled](t, e); writes[e.OperationID] && s.OK {
					var ref state.Ref
					if err := json.Unmarshal(s.Value, &ref); err != nil {
						t.Fatalf("blob.write value %s: %v", s.Value, err)
					}
					refs[ref.ID] = true
				}
			}
		}
	}
	p.mu.Lock()
	stored := p.blobs[matrixID]
	p.mu.Unlock()
	r.Blobs = len(stored)
	for id := range stored {
		if !refs[id] {
			r.OrphanBlobs++
		}
	}
	for id := range refs {
		if _, ok := stored[id]; !ok {
			r.DanglingRefs++
		}
	}
}

// checkInvocations derives the path's invocation facts from the journal
// and asserts the external-effect invariants of §8.2 against the bindings'
// actual invocations across the whole crash path: an external tool runs at
// most once per op unless it declares itself read-only or idempotent, a
// tool runs at most once per journaled attempt, a classify ordinal runs its decider at most once per
// journaled attempt, and no binding runs without a journaled op.started.
// Whether a call in flight at a crash reached its binding is a race, so
// only the journal's facts go into the row.
func (p *matrixPath) checkInvocations(name string) (afterCommit, inFlight int) {
	t := p.t
	attempts := map[string]int{}
	retryable := map[string]bool{}
	// Agent ops are host operations, not external effects; their children
	// are checked by checkChildren.
	agentOps := map[string]bool{}
	settled := 0 // attempts settled by their binding's own result
	for _, stream := range p.store.codeStreams() {
		open := map[string]bool{}
		for _, e := range p.store.events(stream) {
			op := e.OperationID
			if e.Kind == codeexec.KindOpStarted && strings.HasPrefix(decode[codeexec.OpStarted](t, e).Kind, "agent.") {
				agentOps[op] = true
			}
			if agentOps[op] {
				continue
			}
			switch e.Kind {
			case codeexec.KindOpStarted:
				attempts[op]++
				if fx := decode[codeexec.OpStarted](t, e).Effects; fx.ReadOnly || fx.Idempotent {
					retryable[op] = true
				}
				if open[op] {
					inFlight++
				}
				open[op] = true
			case codeexec.KindOpSettled:
				if !open[op] {
					continue
				}
				// Recovery settles an attempt interrupted by a crash
				// OPERATION_INTERRUPTED, or BUDGET_EXCEEDED when its
				// re-admission is refused; neither says whether the
				// interrupted attempt ran its binding.
				if s := decode[codeexec.OpSettled](t, e); s.Error != nil && (s.Error.Code == "OPERATION_INTERRUPTED" || s.Error.Code == "BUDGET_EXCEEDED") {
					inFlight++
				} else {
					afterCommit++
					settled++
				}
				open[op] = false
			case codeexec.KindOpAbandoned:
				// A not-launched op never ran its binding: the journal
				// establishes zero invocations, so it counts in neither.
				if open[op] && decode[codeexec.OpAbandoned](t, e).Reason != codeexec.AbandonNotLaunched {
					afterCommit++
				}
				open[op] = false
			}
		}
		for _, o := range open {
			if o {
				inFlight++
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for op, n := range p.tools {
		if n > 1 && !retryable[op] {
			t.Errorf("%s %s: tool op %s invoked %d times", p.sc.name, name, op, n)
		}
		if n > attempts[op] {
			t.Errorf("%s %s: tool op %s invoked %d times, %d attempts journaled", p.sc.name, name, op, n, attempts[op])
		}
	}
	total := 0
	for _, n := range p.tools {
		total += n
	}
	for op, n := range p.decides {
		total += n
		if n > attempts[op] {
			t.Errorf("%s %s: classify %s invoked %d times, %d attempts journaled", p.sc.name, name, op, n, attempts[op])
		}
	}
	for op, n := range p.stateCalls {
		total += n
		if n > attempts[op] {
			t.Errorf("%s %s: blob op %s invoked %d times, %d attempts journaled", p.sc.name, name, op, n, attempts[op])
		}
	}
	if total < settled || total > afterCommit+inFlight {
		t.Errorf("%s %s: %d binding invocations, journal establishes %d settled and at most %d", p.sc.name, name, total, settled, afterCommit+inFlight)
	}
	return afterCommit, inFlight
}

// newStatusReader is a harness over the path's store for reading Status.
func newStatusReader(t *testing.T, p *matrixPath) *inproc.Harness {
	t.Helper()
	h, err := inproc.New(inproc.Config{Completer: matrixCompleter{p}, Model: "test-model", Journal: p.store, Accounting: matrixAccounting{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// checkStreams asserts the code stream invariants of §3.4 on every
// stream: at most one terminal event per op, at most one closing event,
// and code.cancelled lists as unsettled only ops without an outcome.
func (p *matrixPath) checkStreams(name string) {
	t := p.t
	for _, stream := range p.store.codeStreams() {
		terminal := map[int]int{}
		closing := 0
		for _, e := range p.store.events(stream) {
			switch e.Kind {
			case codeexec.KindOpSettled, codeexec.KindOpAbandoned, codeexec.KindOpDenied:
				terminal[ordinalOf(e)]++
				if terminal[ordinalOf(e)] > 1 {
					t.Errorf("%s %s: %s has a second terminal event for #%d", p.sc.name, name, stream, ordinalOf(e))
				}
			case codeexec.KindCodeCompleted:
				closing++
			case codeexec.KindCodeCancelled:
				closing++
				for _, u := range decode[codeexec.CodeCancelled](t, e).Unsettled {
					if terminal[u.Ordinal] > 0 {
						t.Errorf("%s %s: code.cancelled lists resolved op #%d as unsettled", p.sc.name, name, u.Ordinal)
					}
				}
			}
		}
		if closing > 1 {
			t.Errorf("%s %s: %s closed %d times", p.sc.name, name, stream, closing)
		}
	}
}

// interruptionVisible reports whether every external op pending at a crash
// is journaled as interrupted, retried, refused or uncertain.
func (p *matrixPath) interruptionVisible() bool {
	recovered := map[string]bool{}
	for _, stream := range p.store.codeStreams() {
		for _, e := range p.store.events(stream) {
			switch e.Kind {
			case codeexec.KindOpSettled:
				if s := decode[codeexec.OpSettled](p.t, e); s.Error != nil && (s.Error.Code == "OPERATION_INTERRUPTED" || s.Error.Code == "BUDGET_EXCEEDED") {
					recovered[e.OperationID] = true
				}
			case codeexec.KindOpStarted:
				if decode[codeexec.OpStarted](p.t, e).Attempt > 1 {
					recovered[e.OperationID] = true
				}
			case codeexec.KindOpAbandoned:
				recovered[e.OperationID] = true
			case codeexec.KindCodeCancelled:
				prefix := strings.TrimSuffix(stream, "/code")
				for _, u := range decode[codeexec.CodeCancelled](p.t, e).Unsettled {
					recovered[fmt.Sprintf("%s#%d", prefix, u.Ordinal)] = true
				}
			}
		}
	}
	for _, op := range p.pending {
		if !recovered[op] {
			return false
		}
	}
	return true
}

// dump renders the path's journal for failure reports.
func (p *matrixPath) dump() string {
	var b strings.Builder
	p.store.mu.Lock()
	streams := slices.Clone(p.store.streams)
	p.store.mu.Unlock()
	for _, name := range streams {
		for _, e := range p.store.events(name) {
			fmt.Fprintf(&b, "%s %s %s %s\n", name, e.Kind, e.OperationID, e.Payload)
		}
	}
	return b.String()
}

// matrixGolden is the artifact of one scenario's matrix.
type matrixGolden struct {
	Scenario string `json:"scenario"`
	// LevelTwo records how recovery appends were enumerated.
	LevelTwo string      `json:"levelTwo"`
	Appends  int         `json:"appends"`
	Baseline matrixRow   `json:"baseline"`
	Rows     []matrixRow `json:"rows"`
}

func runMatrix(t *testing.T, sc *scenario) {
	var paths []*matrixPath
	defer func() {
		for _, p := range paths {
			p.end()
		}
	}()
	track := func(p *matrixPath) *matrixPath {
		paths = append(paths, p)
		return p
	}

	newPath := func() *matrixPath { return newMatrixPath(t, sc) }
	var live matrixRow
	if sc.seed != nil {
		var seeded *matrixPath
		seeded, live = sc.seed(t, sc)
		newPath = seeded.fork
	}

	base := track(newPath())
	l := base.runLevel(0, false)
	if l.crashed {
		t.Fatal("uncrashed run crashed")
	}
	k := l.appends
	baseline := base.row("uncrashed", l.result, l.err)
	if sc.shape != nil {
		sc.shape(t, base.store)
	}
	// Replay accepts a seeded history only if resuming it ends as the live
	// run it was derived from did.
	if sc.seed != nil && (baseline.Status != live.Status || baseline.Output != live.Output) {
		t.Fatalf("resuming the seeded history ended %s %s, live run %s %s", baseline.Status, baseline.Output, live.Status, live.Output)
	}
	if len(baseline.PendingAtCrash) != 0 {
		t.Fatal("uncrashed run recorded a crash")
	}
	for _, name := range sc.triggers() {
		if !base.hasFired(name) {
			t.Fatalf("uncrashed run never fired trigger %q", name)
		}
	}
	g := matrixGolden{Scenario: sc.name, LevelTwo: "exhaustive", Appends: k, Baseline: baseline}
	check := func(p *matrixPath, r matrixRow) {
		if r.Status == baseline.Status && r.Output == baseline.Output {
			return
		}
		if len(r.PendingAtCrash) == 0 {
			t.Errorf("%s %s: ended %s %s, uncrashed run %s %s, with no op pending at a crash", sc.name, r.Path, r.Status, r.Output, baseline.Status, baseline.Output)
		} else if !p.interruptionVisible() {
			t.Errorf("%s %s: ops %v pending at a crash are not journaled as interrupted; row %+v; journal:\n%s", sc.name, r.Path, r.PendingAtCrash, r, p.dump())
		}
	}
	for i := 1; i <= k; i++ {
		for _, before := range []bool{true, false} {
			label := fmt.Sprintf("%d/%s", i, beforeAfter(before))
			crashedPath := track(newPath())
			if !crashedPath.runLevel(i, before).crashed {
				t.Fatalf("%s: run did not crash at append %s", sc.name, label)
			}
			final := track(crashedPath.fork())
			l := final.runLevel(0, false)
			if l.crashed {
				t.Fatalf("%s %s: recovery crashed", sc.name, label)
			}
			r := final.row(label, l.result, l.err)
			check(final, r)
			g.Rows = append(g.Rows, r)
			for j := 1; j <= l.appends; j++ {
				for _, before2 := range []bool{true, false} {
					label2 := fmt.Sprintf("%s/%d/%s", label, j, beforeAfter(before2))
					second := track(crashedPath.fork())
					if !second.runLevel(j, before2).crashed {
						t.Fatalf("%s: recovery did not crash at append %s", sc.name, label2)
					}
					last := track(second.fork())
					l := last.runLevel(0, false)
					if l.crashed {
						t.Fatalf("%s %s: second recovery crashed", sc.name, label2)
					}
					r := last.row(label2, l.result, l.err)
					check(last, r)
					g.Rows = append(g.Rows, r)
				}
			}
			for _, p := range paths {
				p.end()
			}
			paths = paths[:0]
		}
	}
	if sc.check != nil {
		sc.check(t, g.Rows)
	}
	writeMatrixGolden(t, sc.name, g)
}

func beforeAfter(before bool) string {
	if before {
		return "before"
	}
	return "after"
}

// writeMatrixGolden compares g with testdata/recovery/<name>.matrix.golden.json,
// one row per line.
func writeMatrixGolden(t *testing.T, name string, g matrixGolden) {
	t.Helper()
	var b bytes.Buffer
	head, _ := json.Marshal(struct {
		Scenario string    `json:"scenario"`
		LevelTwo string    `json:"levelTwo"`
		Appends  int       `json:"appends"`
		Baseline matrixRow `json:"baseline"`
	}{g.Scenario, g.LevelTwo, g.Appends, g.Baseline})
	b.Write(head[:len(head)-1])
	b.WriteString(",\n\"rows\":[\n")
	for i, r := range g.Rows {
		line, _ := json.Marshal(r)
		b.Write(line)
		if i < len(g.Rows)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]}\n")
	path := filepath.Join("testdata", "recovery", name+".matrix.golden.json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if !bytes.Equal(want, b.Bytes()) {
		t.Fatalf("matrix differs from %s (run with -update to accept):\n%s", path, b.Bytes())
	}
}

// Matcher helpers for scenario hooks.

func codeRecordHas(turn int, pred func(journal.Event) bool) func(string, []journal.Event) bool {
	stream := fmt.Sprintf("%s/t%d/code", matrixID, turn)
	return func(s string, events []journal.Event) bool {
		if s != stream {
			return false
		}
		return slices.ContainsFunc(events, pred)
	}
}

func kindFor(kind string, ordinal int) func(journal.Event) bool {
	return func(e journal.Event) bool {
		return e.Kind == kind && (ordinal == 0 || ordinalOf(e) == ordinal)
	}
}

// trigger names the hook's trigger; every cancel shares "cancel", which a
// restart retries.
func (h *appendHook) trigger() string {
	if h.cancels {
		return "cancel"
	}
	return "hook"
}

// cancelHook cancels once the matching append is written.
func cancelHook(match func(string, []journal.Event) bool) *appendHook {
	return &appendHook{match: match, action: func(p *matrixPath) error { return p.cancel() }, cancels: true}
}

const classifyQ = `{state: "s", questions: {review: {type: "noul", instructions: "Review?"}}}`

func matrixScenarios() []*scenario {
	return append(baseScenarios(), childScenarios()...)
}

func baseScenarios() []*scenario {
	after := `return agent.complete("after")`
	return []*scenario{
		{
			name:  "01_sequential_tools",
			turns: []string{`const a = await tools.a({q: "1"}); const b = await tools.b({q: a.q + "2"}); return agent.complete({a: a.q, b: b.q})`, after},
			tools: []matrixTool{{"a", toolOrdered}, {"b", toolOrdered}},
		},
		{
			name:    "02_promise_all_with_classify",
			turns:   []string{`const [a, b, c, k] = await Promise.all([tools.a({q: "1"}), tools.b({q: "2"}), tools.c({q: "3"}), classify(` + classifyQ + `)]); return agent.complete({a: a.q, b: b.q, c: c.q, k: k.answers.review.noul})`, after},
			tools:   []matrixTool{{"a", toolOrdered}, {"b", toolOrdered}, {"c", toolOrdered}},
			decider: deciderOrdered,
		},
		{
			name:  "03_race_loser_pending_at_end",
			turns: []string{`const w = await Promise.race([tools.fast({q: "f"}), tools.slow({q: "s"})]); return agent.complete(w.q)`, after},
			tools: []matrixTool{{"fast", toolOrdered}, {"slow", toolOrdered}},
		},
		{
			name:  "04_catch_interrupted",
			turns: []string{`let r; try { r = (await tools.deploy({q: "d"})).q } catch (e) { r = e.code } return agent.complete(r)`, after},
			tools: []matrixTool{{"deploy", toolOrdered}},
		},
		{
			name:   "05_observation_then_schema_completion",
			turns:  []string{`return await tools.search({q: "x"})`, `return agent.complete({summary: "s"})`},
			tools:  []matrixTool{{"search", toolOrdered}},
			schema: summarySchema,
		},
		{
			name:  "06a_cancel_during_grace",
			turns: []string{`return await tools.deploy({q: "d"})`, after},
			tools: []matrixTool{{"deploy", toolCancels}},
			grace: time.Nanosecond,
		},
		{
			name:  "06b_cancel_between_commit_and_launch",
			turns: []string{`return await Promise.all([tools.a({q: "1"}), tools.b({q: "2"})])`, after},
			tools: []matrixTool{{"a", toolOrdered}, {"b", toolOrdered}},
			grace: time.Hour,
			hook:  cancelHook(codeRecordHas(1, kindFor(codeexec.KindOpStarted, 1))),
		},
		{
			name:    "07_classify_retried",
			turns:   []string{`const r = await classify(` + classifyQ + `); return agent.complete(r.answers.review.noul)`, after},
			decider: deciderOrdered,
			check: func(t *testing.T, rows []matrixRow) {
				if !slices.ContainsFunc(rows, func(r matrixRow) bool { return r.MaxClassifyAttempt == 3 && r.Output == "1" }) {
					t.Error("no crash path retried classify to attempt 3 and settled it")
				}
			},
		},
		{
			name:  "08a_race_settled_in_one_record",
			turns: []string{`const pg = tools.g({q: "g"}), pa = tools.a({q: "a"}), pb = tools.b({q: "b"}); await pg; const w = await Promise.race([pa, pb]); return agent.complete(w.q)`, after},
			tools: []matrixTool{{"g", toolOrdered}, {"a", toolOrdered}, {"b", toolOrdered}},
			seed:  seedBatchedSettlement,
			shape: func(t *testing.T, s *store) { wantRaceRecords(t, s, 1, 2, 3) },
		},
		{
			name:  "08b_race_settled_in_two_records",
			turns: []string{`const w = await Promise.race([tools.a({q: "a"}), tools.b({q: "b"})]); return agent.complete(w.q)`, after},
			tools: []matrixTool{{"a", toolOrdered}, {"b", toolOrdered}},
			shape: func(t *testing.T, s *store) { wantRaceRecords(t, s, 2, 1, 2) },
		},
		{
			name:              "09_cancel_during_model_call",
			turns:             []string{`return agent.complete("too late")`},
			grace:             time.Hour,
			cancelOnModelCall: true,
		},
		{
			name: "10_classify_denied_then_readmission_denied",
			turns: []string{`let r1, r2;
try { r1 = (await classify(` + classifyQ + `)).answers.review.noul } catch (e) { r1 = e.code }
try { r2 = (await classify({state: "big", questions: {review: {type: "noul", instructions: "Review?"}}})).answers.review.noul } catch (e) { r2 = e.code }
return agent.complete([r1, r2])`, after},
			decider: deciderOrdered,
			// Up to three model calls (20 each) and one decision reservation
			// (100) fit; a decision retried after a crash does not, because
			// the interrupted attempt keeps its reservation.
			quota: 200,
			check: func(t *testing.T, rows []matrixRow) {
				for _, r := range rows {
					retried := r.MaxClassifyAttempt > 1
					want := `[1,"BUDGET_EXCEEDED"]`
					if retried {
						t.Errorf("10 %s: classify re-admitted under the quota; its interrupted attempt's charge was lost", r.Path)
					}
					if len(r.PendingAtCrash) > 0 && r.Output != want {
						want = `["BUDGET_EXCEEDED","BUDGET_EXCEEDED"]`
					}
					if r.Output != want {
						t.Errorf("10 %s: output %s, want %s", r.Path, r.Output, want)
					}
				}
			},
		},
		{
			name:  "11_cancel_while_code_completed_appended",
			turns: []string{`const a = await tools.a({q: "1"}); return agent.complete(a.q)`},
			tools: []matrixTool{{"a", toolOrdered}},
			grace: time.Hour,
			hook:  cancelHook(codeRecordHas(1, kindFor(codeexec.KindCodeCompleted, 0))),
		},
		{
			name:    "12_append_retried_after_lost_reply",
			turns:   []string{`const r = await classify(` + classifyQ + `); return agent.complete(r.answers.review.noul)`, after},
			decider: deciderOrdered,
			flaky:   codeRecordHas(1, kindFor(codeexec.KindOpSettled, 1)),
		},
		{
			name:    "13a_outage_with_classify_in_flight",
			turns:   []string{`const k = classify(` + classifyQ + `); const a = await tools.a({q: "1"}); return agent.complete([(await k).answers.review.noul, a.q])`, after},
			tools:   []matrixTool{{"a", toolImmediate}},
			decider: deciderHonoursCtx,
			outage:  codeRecordHas(1, kindFor(codeexec.KindOpSettled, 2)),
		},
		{
			name:    "13b_stop_with_classify_in_flight",
			turns:   []string{`const r = await classify(` + classifyQ + `); return agent.complete(r.answers.review.noul)`, after},
			decider: deciderClosesOnce,
		},
		{
			name:    "14a_cancel_while_script_ended_record_appended",
			turns:   []string{`const g = tools.g({q: "g"}); classify(` + classifyQ + `); tools.slow({q: "s"}); await g; return agent.complete("x")`, after},
			tools:   []matrixTool{{"g", toolOrdered}, {"slow", toolBlocker}},
			decider: deciderHonoursCtx,
			grace:   time.Nanosecond,
			hook: cancelHook(codeRecordHas(1, func(e journal.Event) bool {
				return e.Kind == codeexec.KindOpAbandoned && strings.Contains(string(e.Payload), codeexec.AbandonScriptEnded)
			})),
		},
		{
			name:  "15_tool_effects",
			turns: []string{`const rs = await Promise.allSettled([tools.lookup({q: "l"}), tools.put({q: "p"}), tools.deploy({q: "d"})]); return agent.complete(rs.map(r => r.status === "fulfilled" ? (r.value.op ?? r.value.q) : r.reason.code))`, after},
			tools: []matrixTool{{"lookup", toolOrdered}, {"put", toolOrdered}, {"deploy", toolOrdered}},
			effects: map[string]core.ToolEffects{
				"lookup": {ReadOnly: true},
				"put":    {Idempotent: true},
			},
			check: checkToolEffects,
		},
		{
			name:  "14b_cancel_while_settled_record_appended",
			turns: []string{`const pa = tools.a({q: "a"}); const pb = tools.b({q: "b"}); await pa; return agent.complete("x")`, after},
			tools: []matrixTool{{"a", toolOrdered}, {"b", toolHonoursCtx}},
			grace: time.Hour,
			hook:  cancelHook(codeRecordHas(1, kindFor(codeexec.KindOpSettled, 1))),
		},
		{
			name:  "30_state_kv_and_blob",
			turns: []string{stateTurn1, stateTurn2},
			state: true,
			check: checkStateKVAndBlob,
		},
	}
}

// The state scenario's scripts: turn 1 writes a blob and keeps its id and a
// counter in kv; turn 2 reads the blob's head and bumps the counter.
const (
	stateTurn1  = `const r = await blob.write("payload-" + "y".repeat(5000)); store("ref", r.id); store("count", (load("count") ?? 0) + 1); return "ok"`
	stateTurn2  = `const t = await blob.read(load("ref"), {offset: 0, length: 16}); store("count", load("count") + 1); return agent.complete({head: t.data, count: load("count")})`
	stateOutput = `{"head":"payload-yyyyyyyy","count":2}`
)

// statePayloadID is the id of the blob the state scenario writes.
var statePayloadID = state.RefOf([]byte("payload-" + strings.Repeat("y", 5000))).ID

// checkStateKVAndBlob asserts scenario 30 on every crash path: a completed
// run has the uncrashed output and kv, each turn's commit applied once, and
// no path leaves a blob id without its bytes.
func checkStateKVAndBlob(t *testing.T, rows []matrixRow) {
	wantKV := `{"count":2,"ref":"` + statePayloadID + `"}`
	for _, r := range rows {
		if r.DanglingRefs != 0 {
			t.Errorf("30 %s: %d blob ids without stored bytes", r.Path, r.DanglingRefs)
		}
		if r.KVHead > 2 {
			t.Errorf("30 %s: kv head %d; a commit was applied twice", r.Path, r.KVHead)
		}
		if r.Status != string(harness.StateCompleted) {
			continue
		}
		if r.Output != stateOutput || r.KV != wantKV || r.KVHead != 2 {
			t.Errorf("30 %s: completed with output %s, kv %s at head %d; want %s, %s at head 2", r.Path, r.Output, r.KV, r.KVHead, stateOutput, wantKV)
		}
	}
}

// kvStream is the journal stream that holds scope's kv.
func kvStream(scope string) string { return "kv/" + scope }

// matrixState is the state provider of a matrix run. A kv commit is an
// append to the run's journal, so the matrix crashes at and forks it like
// any record. Blobs live in the path, which fork copies.
type matrixState struct {
	p *matrixPath
	j journal.Journal
}

func (s matrixState) KV(_ context.Context, scope string) (state.KV, error) {
	return state.NewKV(s.j, kvStream(scope))
}

func (s matrixState) Blobs(_ context.Context, scope string) (state.Blobs, error) {
	return matrixBlobs{p: s.p, scope: scope}, nil
}

func (matrixState) Grant(context.Context, string, string) error {
	return errors.New("matrix: Grant is not used")
}

// matrixBlobs is one scope of the path's blob store. A crashed process
// stores nothing.
type matrixBlobs struct {
	p     *matrixPath
	scope string
}

func (b matrixBlobs) Put(ctx context.Context, data []byte) (state.Ref, error) {
	p := b.p
	if p.isCrashed() {
		return state.Ref{}, journaltest.ErrCrashed
	}
	ref := state.RefOf(data)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.countStateCall(ctx)
	if p.blobs[b.scope] == nil {
		p.blobs[b.scope] = map[string][]byte{}
	}
	p.blobs[b.scope][ref.ID] = bytes.Clone(data)
	return ref, nil
}

func (b matrixBlobs) Get(_ context.Context, id string, off, n int64) ([]byte, error) {
	data, err := b.lookup(id)
	if err != nil {
		return nil, err
	}
	size := int64(len(data))
	if off < 0 || n <= 0 || off > size {
		return nil, fmt.Errorf("%w: offset %d, length %d, size %d", state.ErrRange, off, n, size)
	}
	return bytes.Clone(data[off : off+min(n, size-off)]), nil
}

// Stat is the first store call of every blob.read, so it counts the read.
func (b matrixBlobs) Stat(ctx context.Context, id string) (state.Ref, error) {
	b.p.mu.Lock()
	b.p.countStateCall(ctx)
	b.p.mu.Unlock()
	data, err := b.lookup(id)
	if err != nil {
		return state.Ref{}, err
	}
	return state.Ref{ID: id, Size: int64(len(data))}, nil
}

func (b matrixBlobs) lookup(id string) ([]byte, error) {
	if !state.ValidID(id) {
		return nil, fmt.Errorf("%w: %q", state.ErrInvalidID, id)
	}
	b.p.mu.Lock()
	defer b.p.mu.Unlock()
	data, ok := b.p.blobs[b.scope][id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", state.ErrNotFound, id)
	}
	return data, nil
}

// countStateCall counts a blob store call made by a binding; replay's
// resolver reads outside any op and is not an invocation. Callers hold
// p.mu.
func (p *matrixPath) countStateCall(ctx context.Context) {
	if op := codeexec.OperationID(ctx); op != "" {
		p.stateCalls[op]++
	}
}

// wantRaceRecords asserts that the run settled the raced ops x and y of
// turn 1 in the given number of records, and that the script failed with
// the loser pending at end.
func wantRaceRecords(t *testing.T, s *store, records, x, y int) {
	t.Helper()
	recs, err := s.Range(context.Background(), matrixID+"/t1/code", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	holding := 0
	var completed *codeexec.CodeCompleted
	for _, r := range recs {
		has := false
		for _, e := range r.Events {
			if e.Kind == codeexec.KindOpSettled && (ordinalOf(e) == x || ordinalOf(e) == y) {
				has = true
			}
			if e.Kind == codeexec.KindCodeCompleted {
				c := decode[codeexec.CodeCompleted](t, e)
				completed = &c
			}
		}
		if has {
			holding++
		}
	}
	if holding != records {
		t.Errorf("a and b settled across %d records, want %d", holding, records)
	}
	if completed == nil || completed.OK || len(completed.PendingAtEnd) != 1 {
		t.Errorf("code.completed = %+v, want a failure with the loser pending at end", completed)
	}
}

// seedBatchedSettlement builds scenario 08a's history: a record that holds
// both raced settlements. The live run settles them in two records, because
// each ordered tool returns only once the lower ordinals have outcomes in
// the journal. Both raced promises are pending when the first of those
// records is delivered, so the record merging the two settlements is the
// history the live loop journals when both results arrive before that
// commit. The prefix ends with the merged record; the matrix resumes from
// it.
func seedBatchedSettlement(t *testing.T, sc *scenario) (*matrixPath, matrixRow) {
	t.Helper()
	livePath := newMatrixPath(t, sc)
	defer livePath.end()
	l := livePath.runLevel(0, false)
	if l.crashed {
		t.Fatal("seed run crashed")
	}
	live := livePath.row("live", l.result, l.err)
	wantRaceRecords(t, livePath.store, 2, 2, 3)

	ctx := context.Background()
	seeded := newMatrixPath(t, sc)
	copyUntil := func(stream string, last func(journal.Record) bool) {
		recs, err := livePath.store.Range(ctx, stream, 0, 0)
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		for i, r := range recs {
			if _, err := seeded.store.Append(ctx, stream, uint64(i), r.Events); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if last(r) {
				return
			}
		}
		t.Fatalf("%s has no record ending the seed prefix", stream)
	}
	copyUntil(matrixID+"/session", func(r journal.Record) bool {
		return slices.ContainsFunc(r.Events, func(e journal.Event) bool { return e.Kind == kindCodeStarted })
	})

	code := matrixID + "/t1/code"
	recs, err := livePath.store.Range(ctx, code, 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	settledOnly := func(e journal.Event, ordinal int) bool {
		return e.Kind == codeexec.KindOpSettled && ordinalOf(e) == ordinal
	}
	first := slices.IndexFunc(recs, func(r journal.Record) bool { return len(r.Events) == 1 && settledOnly(r.Events[0], 2) })
	if first < 0 || first+1 >= len(recs) || !settledOnly(recs[first+1].Events[0], 3) {
		t.Fatalf("live run did not settle #2 alone and then #3 in the next record")
	}
	for i, r := range recs[:first] {
		if _, err := seeded.store.Append(ctx, code, uint64(i), r.Events); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	// One commit stamps every event with one clock reading; the later
	// settlement's time keeps the clock monotonic across the history.
	merged := []journal.Event{recs[first].Events[0], recs[first+1].Events[0]}
	merged[0].At = merged[1].At
	if _, err := seeded.store.Append(ctx, code, uint64(first), merged); err != nil {
		t.Fatalf("Append merged record: %v", err)
	}

	wantOneCommitTimePerRecord(t, seeded.store)

	seeded.now = livePath.now
	seeded.tools = livePath.tools
	return seeded, live
}

// wantOneCommitTimePerRecord asserts that every record in s stamps all its
// events with one time, as a live recorder commit does, so a seeded history
// is one the live loop could have journaled.
func wantOneCommitTimePerRecord(t *testing.T, s *store) {
	t.Helper()
	s.mu.Lock()
	streams := slices.Clone(s.streams)
	s.mu.Unlock()
	for _, name := range streams {
		recs, err := s.Range(context.Background(), name, 0, 0)
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		for _, r := range recs {
			for _, e := range r.Events[1:] {
				if !e.At.Equal(r.Events[0].At) {
					t.Fatalf("%s record %d: %s at %s differs from %s at %s; a commit stamps one time per record",
						name, r.Seq, e.Kind, e.At, r.Events[0].Kind, r.Events[0].At)
				}
			}
		}
	}
}

// TestCrashMatrix runs the crash-injection matrix over every scenario.
func TestCrashMatrix(t *testing.T) {
	if raceEnabled {
		t.Skip("instrumented QuickJS makes the matrix's thousands of script runs too slow under -race")
	}
	for _, sc := range matrixScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			runMatrix(t, sc)
		})
	}
}

// checkToolEffects asserts scenario 15 on every crash path: the read-only
// lookup and the idempotent put always succeed, the put under its original
// operation ID, and the undeclared deploy either ran uncrashed or rejects
// OPERATION_INTERRUPTED. Some path must retry a tool and interrupt deploy.
func checkToolEffects(t *testing.T, rows []matrixRow) {
	retried, interrupted := false, false
	for _, r := range rows {
		var out []string
		if r.Status != string(harness.StateCompleted) || json.Unmarshal([]byte(r.Output), &out) != nil || len(out) != 3 {
			t.Errorf("15 %s: ended %s %s", r.Path, r.Status, r.Output)
			continue
		}
		if out[0] != "l" || out[1] != matrixID+"/t1#2" || (out[2] != "d" && out[2] != "OPERATION_INTERRUPTED") {
			t.Errorf("15 %s: output %s", r.Path, r.Output)
		}
		retried = retried || r.MaxToolAttempt > 1
		interrupted = interrupted || out[2] == "OPERATION_INTERRUPTED"
	}
	if !retried || !interrupted {
		t.Errorf("15: no crash path retried a tool (%v) or interrupted deploy (%v)", retried, interrupted)
	}
}
