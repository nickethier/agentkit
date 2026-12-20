package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

const (
	kindCodeStarted     = "agent.code.started.v1"
	kindCancelRequested = "agent.cancel_requested.v1"
	kindCompleted       = "agent.completed.v1"
	kindCancelled       = "agent.cancelled.v1"
)

const summarySchema = `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`

// funcTool is an executable catalog tool backed by fn.
type funcTool struct {
	name, description string
	fn                func(ctx context.Context, args json.RawMessage) (string, error)
}

func (t funcTool) Name() string        { return t.name }
func (t funcTool) Description() string { return t.description }
func (t funcTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)
}
func (t funcTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return t.fn(ctx, args)
}

// searchTool returns a fixed JSON result naming the query it received.
func searchTool() funcTool {
	return funcTool{name: "search", description: "Search incidents by query.", fn: func(_ context.Context, args json.RawMessage) (string, error) {
		var in struct{ Q string }
		_ = json.Unmarshal(args, &in)
		return fmt.Sprintf(`{"hits":["svc-%s"]}`, in.Q), nil
	}}
}

func newCatalog(t *testing.T, tools ...core.Tool) *catalog.Catalog {
	t.Helper()
	c, err := catalog.New([]catalog.Group{{Name: "incidents", Description: "Incident tools.", Tools: tools}})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	return c
}

// script is a model reply making one codemode call with code.
func script(id, code string) reply {
	input, _ := json.Marshal(map[string]string{"code": code})
	return calls("tool_use", &core.ToolCallBlock{ID: id, Name: "codemode", Input: input})
}

func schemaRequest(id string, l harness.Limits) harness.Request {
	req := request(id, l)
	req.Tools = harness.ToolGrant{All: true}
	req.Output.Schema = json.RawMessage(summarySchema)
	return req
}

// turns decodes every committed turn.
func turns(t *testing.T, f *fixture, id string) []inproc.TurnCommitted {
	t.Helper()
	var out []inproc.TurnCommitted
	for _, e := range f.events(t, id, kindTurn) {
		out = append(out, decode[inproc.TurnCommitted](t, e))
	}
	return out
}

func wantTurn(t *testing.T, got inproc.TurnCommitted, kind string, isError bool, contains ...string) {
	t.Helper()
	if got.Kind != kind || got.IsError != isError || !got.Executed {
		t.Fatalf("turn = %+v, want executed %s turn with isError=%v", got, kind, isError)
	}
	for _, c := range contains {
		if !strings.Contains(got.Feedback, c) {
			t.Fatalf("feedback lacks %q:\n%s", c, got.Feedback)
		}
	}
}

func TestTwoTurnObservationThenCompletion(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `return await tools.search({q:"x"})`),
		script("call_2", `return agent.complete({summary:"s"})`),
	))
	f.cfg.Catalog = newCatalog(t, searchTool())
	id := "two-turn"
	result, err := runToEnd(t, f, schemaRequest(id, harness.Limits{MaxTurns: 5, MaxCorrections: 2}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"summary":"s"}` || result.Metadata.Turns != 2 {
		t.Fatalf("result = %s turns %d, want {\"summary\":\"s\"} in 2 turns", result.Output, result.Metadata.Turns)
	}
	ts := turns(t, f, id)
	if len(ts) != 1 {
		t.Fatalf("committed turns = %d, want 1", len(ts))
	}
	wantTurn(t, ts[0], "observation", false, "Script completed.", `{"hits":["svc-x"]}`, "Turns left: 4. Corrections left: 2.")
	started := decode[inproc.CodeStarted](t, f.events(t, id, kindCodeStarted)[0])
	if started.CodeExecutionID != id+"/t1" || started.Source != `return await tools.search({q:"x"})` || !strings.HasPrefix(started.SourceSHA256, "sha256:") {
		t.Fatalf("code.started = %+v", started)
	}
	st, err := f.harness(t).Status(context.Background(), id)
	if err != nil || st.State != harness.StateCompleted || st.Turn != 2 {
		t.Fatalf("Status = %+v, %v; want COMPLETED at turn 2", st, err)
	}
	checkGolden(t, f, id, result, err)
}

func TestDiscoveryThenCall(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `const found = await searchTools("incidents"); const docs = await describeTools(["search"]); return {found, docs}`),
		script("call_2", `return await tools.search({q:"y"})`),
		script("call_3", `return agent.complete({summary:"svc-y"})`),
	))
	f.cfg.Catalog = newCatalog(t, searchTool())
	id := "discovery"
	result, err := runToEnd(t, f, schemaRequest(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"summary":"svc-y"}` || result.Metadata.Turns != 3 {
		t.Fatalf("result = %s turns %d", result.Output, result.Metadata.Turns)
	}
	ts := turns(t, f, id)
	if len(ts) != 2 {
		t.Fatalf("committed turns = %d, want 2", len(ts))
	}
	wantTurn(t, ts[0], "observation", false, "Search incidents by query.")
	wantTurn(t, ts[1], "observation", false, `{"hits":["svc-y"]}`, "Corrections left: unlimited.")
	checkGolden(t, f, id, result, err)
}

func TestValidationCorrection(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `agent.complete({summary: 1})`),
		script("call_2", `agent.complete({summary: "fixed"})`),
	))
	id := "validation"
	result, err := runToEnd(t, f, schemaRequest(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"summary":"fixed"}` {
		t.Fatalf("output = %s", result.Output)
	}
	ts := turns(t, f, id)
	if len(ts) != 1 {
		t.Fatalf("committed turns = %d, want 1", len(ts))
	}
	wantTurn(t, ts[0], "validation", true, "Completion rejected: output does not match the schema.", "Issues:", "/summary", "Corrections left: 0.")
	checkGolden(t, f, id, result, err)
}

func TestValidationExhaustsCorrections(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `agent.complete({})`), script("call_2", `agent.complete({})`)))
	id := "validation-exhausted"
	result, err := runToEnd(t, f, schemaRequest(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeOutputValidation)
	checkGolden(t, f, id, result, err)
}

func TestScriptErrorTurn(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `console.log("checking"); throw new Error("boom")`),
		script("call_2", `agent.complete("ok")`),
	))
	id := "script-error"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `"ok"` {
		t.Fatalf("output = %s", result.Output)
	}
	ts := turns(t, f, id)
	wantTurn(t, ts[0], "script_error", true, "Script failed:", "boom", "Console:\nchecking", "Corrections left: 0.")
	checkGolden(t, f, id, result, err)
}

func TestReturnWithoutCompleteIsObservation(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `return {a: 1}`),
		script("call_2", `return {a: 2}`),
		script("call_3", `agent.complete({a: 3})`),
	))
	id := "return-observation"
	// Observations never count as corrections, even with none allowed.
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"a":3}` || result.Metadata.Turns != 3 {
		t.Fatalf("result = %s turns %d", result.Output, result.Metadata.Turns)
	}
	ts := turns(t, f, id)
	wantTurn(t, ts[0], "observation", false, "Return value:\n{\"a\":1}", "Corrections left: 1.")
	wantTurn(t, ts[1], "observation", false, "Return value:\n{\"a\":2}", "Turns left: 3.")
	checkGolden(t, f, id, result, err)
}

func TestCompleteWithoutSchemaAllowsNull(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `agent.complete()`)))
	id := "complete-null"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `null` || result.Metadata.Turns != 1 {
		t.Fatalf("result = %s turns %d, want null in 1 turn", result.Output, result.Metadata.Turns)
	}
	if n := len(f.events(t, id, kindCompleted)); n != 1 {
		t.Fatalf("agent.completed events = %d", n)
	}
	checkGolden(t, f, id, result, err)
}

func TestOversizedObservationCorrection(t *testing.T) {
	big := `return "x".repeat(10240)`
	f := newFixture(newCompleter(script("call_1", big), script("call_2", big)))
	f.cfg.Session.MaxObservationBytes = 256
	id := "oversized-observation"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	ts := turns(t, f, id)
	if len(ts) != 1 {
		t.Fatalf("committed turns = %d, want 1", len(ts))
	}
	wantTurn(t, ts[0], "correction", true)
	if !strings.HasPrefix(ts[0].Feedback, "Observation too large (") || !strings.HasSuffix(ts[0].Feedback, " bytes, limit 256); return a smaller value.") {
		t.Fatalf("feedback = %q", ts[0].Feedback)
	}
	if strings.Contains(ts[0].Feedback, "xxxx") {
		t.Fatalf("feedback carries a truncated observation: %q", ts[0].Feedback)
	}
	checkGolden(t, f, id, result, err)
}

func TestToolGrantEnforced(t *testing.T) {
	var bCalled atomic.Bool
	a := funcTool{name: "a", description: "Tool a.", fn: func(context.Context, json.RawMessage) (string, error) { return `"a"`, nil }}
	b := funcTool{name: "b", description: "Tool b.", fn: func(context.Context, json.RawMessage) (string, error) {
		bCalled.Store(true)
		return `"b"`, nil
	}}

	t.Run("unbound_tool", func(t *testing.T) {
		f := newFixture(newCompleter(
			script("call_1", `return await tools.b({})`),
			script("call_2", `agent.complete(await tools.a({}))`),
		))
		f.cfg.Catalog = newCatalog(t, a, b)
		id := "tool-grant"
		req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1})
		req.Tools = harness.ToolGrant{Names: []string{"a"}}
		result, err := runToEnd(t, f, req)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if string(result.Output) != `"a"` {
			t.Fatalf("output = %s", result.Output)
		}
		if bCalled.Load() {
			t.Fatal("ungranted tool b was called")
		}
		wantTurn(t, turns(t, f, id)[0], "script_error", true, "Script failed:")
		checkGolden(t, f, id, result, err)
	})

	t.Run("unknown_name", func(t *testing.T) {
		f := newFixture(newCompleter())
		f.cfg.Catalog = newCatalog(t, a, b)
		req := request("tool-grant-unknown", harness.Limits{MaxTurns: 5})
		req.Tools = harness.ToolGrant{Names: []string{"a", "missing"}}
		_, err := f.harness(t).Start(context.Background(), req)
		wantCode(t, err, harness.CodeInvalidRequest)
		if n := len(f.records(t, req.ExecutionID)); n != 0 {
			t.Fatalf("session records = %d, want none for a refused request", n)
		}
	})
}

func TestInvalidOutputSchemaRejectedAtStart(t *testing.T) {
	f := newFixture(newCompleter())
	req := request("bad-schema", harness.Limits{MaxTurns: 5})
	req.Output.Schema = json.RawMessage(`{"type":"object","$ref":"#/elsewhere"}`)
	_, err := f.harness(t).Start(context.Background(), req)
	wantCode(t, err, harness.CodeInvalidRequest)
	if n := len(f.records(t, req.ExecutionID)); n != 0 {
		t.Fatalf("session records = %d, want none for a refused request", n)
	}
}

// countingDecider answers every question and counts calls.
type countingDecider struct{ calls atomic.Int32 }

func (d *countingDecider) Decide(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
	d.calls.Add(1)
	answers := map[string]core.DecisionAnswer{}
	for id := range in.Questions {
		answers[id] = &core.NoulAnswer{Noul: 1}
	}
	return core.DecisionResult{Model: "decider", Answers: answers, Usage: &core.DecisionUsage{InputTokens: 20, OutputTokens: 2}}, nil
}

// fixedDecisionEstimate estimates every decision at a fixed size.
type fixedDecisionEstimate struct {
	budget.Accounting
	units int64
}

func (a fixedDecisionEstimate) EstimateDecision(core.DecisionInput) (int64, error) {
	return a.units, nil
}

// Decision reports reported usage as a complete charge, which the shipped
// conservative adapters never do.
func (a fixedDecisionEstimate) Decision(u *core.DecisionUsage, err error) budget.Charge {
	if u == nil || err != nil {
		return a.Accounting.Decision(u, err)
	}
	return budget.Charge{Units: u.InputTokens + u.OutputTokens, Complete: true}
}

const classifyCode = `const q = {state: "s", questions: {review: {type: "noul", instructions: "Review?"}}};
try { const r = await classify(q); return r.answers.review.noul; } catch (e) { return e.code; }`

func TestClassifyBudgetDenied(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete("done")`)))
	decider := &countingDecider{}
	f.cfg.Decider = decider
	f.cfg.Accounting = fixedDecisionEstimate{Accounting: f.cfg.Accounting, units: 1 << 40}
	f.cfg.Budget = budget.NewTree(budget.Limits{TokenQuota: 1 << 30})
	id := "classify-denied"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if decider.calls.Load() != 0 {
		t.Fatalf("decider called %d times after a denied admission", decider.calls.Load())
	}
	wantTurn(t, turns(t, f, id)[0], "observation", false, `"BUDGET_EXCEEDED"`)
	checkGolden(t, f, id, result, err)
}

func TestClassifyChargedReportedUsage(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete("done")`)))
	decider := &countingDecider{}
	f.cfg.Decider = decider
	f.cfg.Accounting = fixedDecisionEstimate{Accounting: f.cfg.Accounting, units: 5000}
	tree := budget.NewTree(budget.Limits{})
	f.cfg.Budget = tree
	id := "classify-charge"
	if _, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5})); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if decider.calls.Load() != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls.Load())
	}
	var model int64
	for _, e := range f.events(t, id, kindCommitted) {
		model += decode[inproc.ModelCommitted](t, e).Charge.Units
	}
	charged, calls := tree.Usage(id)
	// The classify call is charged its reported 22 tokens, not its 5000-unit
	// reservation.
	if calls != 3 || charged != model+22 {
		t.Fatalf("tree usage = (%d, %d), want (%d, 3)", charged, calls, model+22)
	}
	ts := turns(t, f, id)
	if ts[0].DecisionUsage == nil || ts[0].DecisionUsage.InputTokens != 20 || ts[0].DecisionUsage.OutputTokens != 2 {
		t.Fatalf("turn decision usage = %+v", ts[0].DecisionUsage)
	}
	wantTurn(t, ts[0], "observation", false, "Return value:\n1")
}

// blockingTool signals when called and returns only when released,
// ignoring its context, so its effect stays unknown past the grace period.
type blockingTool struct {
	started chan struct{}
	release chan struct{}
}

func newBlockingTool(t *testing.T) *blockingTool {
	b := &blockingTool{started: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(b.release) })
	return b
}

func (b *blockingTool) tool() funcTool {
	return funcTool{name: "deploy", description: "Deploy a change.", fn: func(context.Context, json.RawMessage) (string, error) {
		b.started <- struct{}{}
		<-b.release
		return `"deployed"`, nil
	}}
}

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitForEvent polls the session journal until an event of kind appears.
func waitForEvent(t *testing.T, f *fixture, id, kind string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(f.events(t, id, kind)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", kind)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCancelWithGrace(t *testing.T) {
	deploy := newBlockingTool(t)
	f := newFixture(newCompleter(script("call_1", `return await tools.deploy({q: "v2"})`)))
	f.cfg.Catalog = newCatalog(t, deploy.tool())
	f.cfg.CancelGrace = 50 * time.Millisecond
	id := "cancel-grace"
	h := f.harness(t)
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the tool call", deploy.started)
	if err := h.Cancel(context.Background(), id, "operator stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	cancelled := decode[inproc.Cancelled](t, f.events(t, id, kindCancelled)[0])
	if cancelled.Reason != "operator stop" || len(cancelled.UncertainOps) != 1 {
		t.Fatalf("agent.cancelled = %+v, want one uncertain op", cancelled)
	}
	op := cancelled.UncertainOps[0]
	if op.ID != id+"/t1#1" || op.Kind != "tool" || op.Target != "deploy" || !strings.HasPrefix(op.ArgsHash, "sha256:") {
		t.Fatalf("uncertain op = %+v", op)
	}
	requested := decode[inproc.CancelRequested](t, f.events(t, id, kindCancelRequested)[0])
	if requested.Reason != "operator stop" || requested.GraceDeadline.IsZero() {
		t.Fatalf("cancel_requested = %+v", requested)
	}
	st, err := h.Status(context.Background(), id)
	if err != nil || st.State != harness.StateCancelled || len(st.UncertainOps) != 1 || st.UncertainOps[0] != op {
		t.Fatalf("Status = %+v, %v; want CANCELLED with the uncertain op", st, err)
	}
	if err := h.Cancel(context.Background(), id, "again"); err != nil {
		t.Fatalf("Cancel after terminal: %v", err)
	}
	if n := len(f.events(t, id, kindCancelled)); n != 1 {
		t.Fatalf("agent.cancelled events = %d, want 1", n)
	}
	_, err = wait(t, e)
	checkGolden(t, f, id, result, err)
}

func TestCancelDuringModelCallThenCommit(t *testing.T) {
	late, release := held(script("call_1", `agent.complete("too late")`))
	late.ignoreCtx = true
	f := newFixture(newCompleter(late))
	id := "cancel-model"
	h := f.harness(t)
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	if err := h.Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	waitForEvent(t, f, id, kindCancelRequested)
	close(release)
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	want := strings.Join([]string{kindCreated, kindRequested, kindCancelRequested, kindCommitted, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	c := decode[inproc.ModelCommitted](t, f.events(t, id, kindCommitted)[0])
	if c.Status != "ok" || len(c.Content) != 1 {
		t.Fatalf("late commit = %+v, want the response recorded", c)
	}
	checkGolden(t, f, id, result, err)
}

func TestCancelNotRunning(t *testing.T) {
	f := newFixture(newCompleter())
	id := "cancel-stored"
	interrupt(t, f, request(id, harness.Limits{MaxTurns: 5}))
	h := f.harness(t)
	if err := h.Cancel(context.Background(), id, "after crash"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	want := strings.Join([]string{kindCreated, kindRequested, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	st, err := h.Status(context.Background(), id)
	if err != nil || st.State != harness.StateCancelled || len(st.UncertainOps) != 0 {
		t.Fatalf("Status = %+v, %v; want CANCELLED", st, err)
	}
	e, err := h.Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want only the interrupted one", n)
	}
	if err := h.Cancel(context.Background(), "never-created", "x"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("Cancel of an unknown execution = %v, want ErrNotFound", err)
	}
	checkGolden(t, f, id, result, err)
}

// TestResumeFinishesRequestedCancel checks the sticky cancel row: a journal
// ending in cancel_requested resumes straight to agent.cancelled, without
// another model call or script.
func TestResumeFinishesRequestedCancel(t *testing.T) {
	deploy := newBlockingTool(t)
	live := newFixture(newCompleter(script("call_1", `return await tools.deploy({})`)))
	live.cfg.Catalog = newCatalog(t, deploy.tool())
	live.cfg.CancelGrace = 10 * time.Millisecond
	id := "resume-cancel"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}
	h := live.harness(t)
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the tool call", deploy.started)
	if err := h.Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := wait(t, e); err == nil {
		t.Fatal("cancelled execution succeeded")
	}

	resumed := newFixture(newCompleter())
	resumed.cfg.Catalog = live.cfg.Catalog
	copySession(t, live.journal, resumed.journal, id, kindCancelRequested)
	e, err = resumed.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	want := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindCodeStarted, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, resumed, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	if n := len(resumed.completer.Requests()); n != 0 {
		t.Fatalf("model requests on resume = %d, want 0", n)
	}
}

// TestCancelDuringClose delivers a Cancel while Close is tearing the owner
// down: the owner has stopped but is still registered as running. The
// accepted cancel must still end CANCELLED in the journal.
func TestCancelDuringClose(t *testing.T) {
	waiting, _ := held(script("call_1", `agent.complete(null)`))
	f := newFixture(newCompleter(waiting))
	id := "cancel-during-close"
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	stopped, resume := make(chan struct{}), make(chan struct{})
	delivered := make(chan struct{}, 1)
	inproc.SetTeardownHooks(h,
		func(string) { close(stopped); <-resume },
		func(string) { delivered <- struct{}{} })
	if _, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5})); err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	closed := make(chan error, 1)
	go func() { closed <- h.Close() }()
	waitFor(t, "the owner to stop", stopped)
	cancelled := make(chan error, 1)
	go func() { cancelled <- h.Cancel(context.Background(), id, "operator cancel") }()
	waitFor(t, "cancel delivery", delivered)
	close(resume)
	select {
	case err := <-cancelled:
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Cancel did not return")
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := strings.Join([]string{kindCreated, kindRequested, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	if r := decode[inproc.CancelRequested](t, f.events(t, id, kindCancelRequested)[0]); r.Reason != "operator cancel" {
		t.Fatalf("cancel_requested = %+v", r)
	}
	st, err := f.harness(t).Status(context.Background(), id)
	if err != nil || st.State != harness.StateCancelled {
		t.Fatalf("Status = %+v, %v; want CANCELLED", st, err)
	}
}

// slowCancelJournal moves the clock by delay while cancel_requested is
// appended, as a slow journal write would, so the recorded grace deadline
// has passed by the time the append returns.
type slowCancelJournal struct {
	journal.Journal
	clock *stepClock
	delay time.Duration
}

func (j slowCancelJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	rec, err := j.Journal.Append(ctx, stream, expected, events)
	for _, ev := range events {
		if ev.Kind == kindCancelRequested {
			j.clock.Advance(j.delay)
		}
	}
	return rec, err
}

// waitWithin runs Wait, failing the test if it takes longer than d.
func waitWithin(t *testing.T, e harness.Execution, d time.Duration) (harness.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	result, err := e.Wait(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("execution still running %v after Cancel; the expired grace deadline was extended", d)
	}
	return result, err
}

// The grace deadline is the one journaled in cancel_requested: once a slow
// append has consumed it, a blocked tool gets no further grace.
func TestCancelGraceDeadlineExpiredDuringScript(t *testing.T) {
	deploy := newBlockingTool(t)
	f := newFixture(newCompleter(script("call_1", `return await tools.deploy({})`)))
	f.cfg.Catalog = newCatalog(t, deploy.tool())
	f.cfg.CancelGrace = 10 * time.Second
	f.cfg.Journal = slowCancelJournal{Journal: f.journal, clock: f.clock, delay: time.Minute}
	id := "cancel-grace-expired-script"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}
	h := f.harness(t)
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the tool call", deploy.started)
	if err := h.Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, err = waitWithin(t, e, 3*time.Second)
	wantCode(t, err, harness.CodeCancelled)
	cancelled := decode[inproc.Cancelled](t, f.events(t, id, kindCancelled)[0])
	if len(cancelled.UncertainOps) != 1 || cancelled.UncertainOps[0].Target != "deploy" {
		t.Fatalf("agent.cancelled = %+v, want the blocked deploy uncertain", cancelled)
	}
}

// As above for a model call: an expired grace deadline abandons the call
// at once.
func TestCancelGraceDeadlineExpiredDuringModelCall(t *testing.T) {
	stuck, release := held(script("call_1", `agent.complete(null)`))
	stuck.ignoreCtx = true
	t.Cleanup(func() { close(release) })
	f := newFixture(newCompleter(stuck))
	f.cfg.CancelGrace = 10 * time.Second
	f.cfg.Journal = slowCancelJournal{Journal: f.journal, clock: f.clock, delay: time.Minute}
	id := "cancel-grace-expired-model"
	h := f.harness(t)
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	if err := h.Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, err = waitWithin(t, e, 3*time.Second)
	wantCode(t, err, harness.CodeCancelled)
	want := strings.Join([]string{kindCreated, kindRequested, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
}

// A Cancel reaches a script spinning in the VM: the execution ends
// CANCELLED in the journal within the grace period, not when the process
// stops.
func TestCancelInterruptsCPUBoundScript(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `while (true) {}`)))
	f.cfg.CancelGrace = 10 * time.Millisecond
	id := "cancel-cpu-bound"
	h := f.harness(t)
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForEvent(t, f, id, kindCodeStarted)
	time.Sleep(50 * time.Millisecond) // let the script spin
	if err := h.Cancel(context.Background(), id, "operator stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, err = waitWithin(t, e, 3*time.Second)
	wantCode(t, err, harness.CodeCancelled)
	want := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindCodeStarted, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	code := codeEvents(t, f.journal, id+"/t1")
	if k := code[len(code)-1].Kind; k != codeexec.KindCodeCancelled {
		t.Fatalf("code stream ends with %s, want %s", k, codeexec.KindCodeCancelled)
	}
}

// A Cancel reaches a resumed script while it replays a continuation that
// spins, as one a restart cut off can: the execution ends CANCELLED, and
// the code stream is closed by code.cancelled.
func TestCancelInterruptsReplayedCPUBoundScript(t *testing.T) {
	const spin = `const q = {state: "s", questions: {review: {type: "noul", instructions: "Review?"}}};
await classify(q);
while (true) {}`
	f := newFixture(newCompleter(script("call_1", spin)))
	f.cfg.Decider = &countingDecider{}
	f.cfg.CancelGrace = 10 * time.Millisecond
	id := "cancel-replayed-cpu-bound"
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(eventKinds(codeEvents(t, f.journal, id+"/t1")), codeexec.KindOpSettled) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for classify to settle")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the script spin
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := wait(t, e); !errors.Is(err, inproc.ErrClosed) {
		t.Fatalf("Wait after Close = %v, want ErrClosed", err)
	}

	resumed := f.harness(t)
	e, err = resumed.Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // let the replay reach the spin
	if err := resumed.Cancel(context.Background(), id, "operator stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, err = waitWithin(t, e, 3*time.Second)
	wantCode(t, err, harness.CodeCancelled)
	want := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindCodeStarted, kindCancelRequested, kindCancelled}, ",")
	if got := kinds(t, f, id); got != want {
		t.Fatalf("journal = %s, want %s", got, want)
	}
	code := codeEvents(t, f.journal, id+"/t1")
	if k := code[len(code)-1].Kind; k != codeexec.KindCodeCancelled {
		t.Fatalf("code stream = %s, want it closed by %s", eventKinds(code), codeexec.KindCodeCancelled)
	}
}
