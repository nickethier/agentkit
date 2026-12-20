package inproc_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// fixedEstimates estimates every completion and decision at fixed sizes, so
// a test can place an execution's limits between calls.
type fixedEstimates struct {
	budget.Accounting
	completion, decision int64
}

func (a fixedEstimates) EstimateCompletion(core.CompleteParams) (int64, error) {
	return a.completion, nil
}

func (a fixedEstimates) EstimateDecision(core.DecisionInput) (int64, error) {
	return a.decision, nil
}

// withInputTokens makes r report n input tokens.
func withInputTokens(r reply, n int) reply {
	r.resp.Usage.InputTokens = n
	return r
}

// copyStream writes every record of stream in src into dst.
func copyStream(t *testing.T, src, dst *journal.Memory, stream string) {
	t.Helper()
	ctx := context.Background()
	recs, err := src.Range(ctx, stream, 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	for _, r := range recs {
		if _, err := dst.Append(ctx, stream, r.Seq-1, r.Events); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
}

// An input cap below the first call's estimate refuses that call, even
// though the output cap would cover it many times over.
func TestInputLimitRefusesCallOverEstimate(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `return 0;`), script("call_2", `agent.complete(1)`)))
	id := "input-limit-estimate"
	_, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 1, MaxOutputTokens: 100000}))
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(f.completer.Requests()); n != 0 {
		t.Fatalf("model requests = %d, want 0", n)
	}
}

// Reported input usage counts against the input cap: the second call's
// estimate no longer fits after the first reported its input.
func TestInputLimitCountsReportedUsage(t *testing.T) {
	f := newFixture(newCompleter(
		withInputTokens(script("call_1", `return 0;`), 100),
		script("call_2", `agent.complete(1)`)))
	f.cfg.Accounting = fixedEstimates{Accounting: f.cfg.Accounting, completion: 100, decision: 100}
	id := "input-limit-usage"
	_, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 150, MaxOutputTokens: 100000}))
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1", n)
	}
}

// A request's call limit holds inside a shared tree with room to spare:
// classify counts as a model call and is refused once the execution's own
// limit is spent.
func TestCallLimitInsideSharedTree(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete(1)`)))
	decider := &countingDecider{}
	f.cfg.Decider = decider
	f.cfg.Budget = budget.NewTree(budget.Limits{MaxModelCalls: 100})
	id := "call-limit-shared"
	_, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 3, MaxModelCalls: 1}))
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := decider.calls.Load(); n != 0 {
		t.Fatalf("decider calls = %d, want 0 once the call limit is spent", n)
	}
	wantTurn(t, turns(t, f, id)[0], "observation", false, `"BUDGET_EXCEEDED"`)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1", n)
	}
}

// classify is refused when its input estimate does not fit the input cap.
func TestInputLimitRefusesClassify(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete(1)`)))
	decider := &countingDecider{}
	f.cfg.Decider = decider
	f.cfg.Accounting = fixedEstimates{Accounting: f.cfg.Accounting, completion: 100, decision: 1000}
	f.cfg.Budget = budget.NewTree(budget.Limits{})
	id := "input-limit-classify"
	if _, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 500})); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if n := decider.calls.Load(); n != 0 {
		t.Fatalf("decider calls = %d, want 0", n)
	}
	wantTurn(t, turns(t, f, id)[0], "observation", false, `"BUDGET_EXCEEDED"`)
}

// After a restart, the call limit is rebuilt from the journal, classify
// admissions included, so a fresh shared tree does not reset it.
func TestCallLimitSurvivesResume(t *testing.T) {
	live := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete(1)`)))
	live.cfg.Decider = &countingDecider{}
	id := "call-limit-resume"
	req := request(id, harness.Limits{MaxTurns: 3, MaxModelCalls: 2})
	_, _ = runToEnd(t, live, req)

	resumed := newFixture(newCompleter(script("call_2", `agent.complete(1)`)))
	resumed.cfg.Decider = live.cfg.Decider
	resumed.cfg.Budget = budget.NewTree(budget.Limits{MaxModelCalls: 100})
	copySession(t, live.journal, resumed.journal, id, kindTurn)
	copyStream(t, live.journal, resumed.journal, id+"/t1/code")
	e, err := resumed.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(resumed.completer.Requests()); n != 0 {
		t.Fatalf("model requests after resume = %d, want 0", n)
	}
	failed := decode[struct{ Message string }](t, resumed.events(t, id, kindFailed)[0])
	if !strings.Contains(failed.Message, "call limit") {
		t.Fatalf("agent.failed message = %q, want the call limit", failed.Message)
	}
}

// unbilledDecider fails every call without reporting usage.
type unbilledDecider struct{ calls atomic.Int32 }

func (d *unbilledDecider) Decide(context.Context, core.DecisionInput) (core.DecisionResult, error) {
	d.calls.Add(1)
	return core.DecisionResult{}, errors.New("provider unavailable")
}

// repeatedClassifyCode classifies three times in a row and returns each
// call's outcome.
const repeatedClassifyCode = `const q = {state: "s", questions: {review: {type: "noul", instructions: "Review?"}}};
const out = [];
for (let i = 0; i < 3; i++) {
  try { await classify(q); out.push("ok"); } catch (e) { out.push(e.code ?? "failed"); }
}
return out;`

// A classify call that fails without reporting usage keeps its input
// estimate against the input cap, so repeated failures cannot spend more
// input than the cap allows.
func TestInputLimitCountsUnreportedFailures(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", repeatedClassifyCode), script("call_2", `agent.complete(1)`)))
	decider := &unbilledDecider{}
	f.cfg.Decider = decider
	f.cfg.Accounting = fixedEstimates{Accounting: f.cfg.Accounting, completion: 10, decision: 100}
	id := "input-limit-failures"
	if _, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 250})); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if n := decider.calls.Load(); n != 2 {
		t.Fatalf("decider calls = %d, want 2 before the input cap refuses the third", n)
	}
	wantTurn(t, turns(t, f, id)[0], "observation", false, `"BUDGET_EXCEEDED"`)
}

// ctxDecider signals each call and blocks until its context ends.
type ctxDecider struct{ started chan struct{} }

func (d *ctxDecider) Decide(ctx context.Context, _ core.DecisionInput) (core.DecisionResult, error) {
	d.started <- struct{}{}
	<-ctx.Done()
	return core.DecisionResult{}, ctx.Err()
}

// A classify call interrupted by a restart keeps its input estimate against
// the input cap after resume, so its retry is admitted only if both fit.
func TestInputLimitCountsInterruptedClassify(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete(1)`)))
	blocking := &ctxDecider{started: make(chan struct{}, 1)}
	f.cfg.Decider = blocking
	f.cfg.Accounting = fixedEstimates{Accounting: f.cfg.Accounting, completion: 10, decision: 100}
	id := "input-limit-interrupted-classify"
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 150}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the classify call", blocking.started)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := wait(t, e); !errors.Is(err, inproc.ErrClosed) {
		t.Fatalf("Wait after Close = %v, want ErrClosed", err)
	}
	if got := eventKinds(codeEvents(t, f.journal, id+"/t1")); got != codeexec.KindOpStarted {
		t.Fatalf("code stream after Close = %s, want the classify call started only", got)
	}

	decider := &countingDecider{}
	f.cfg.Decider = decider
	resumed, err := f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if _, err := wait(t, resumed); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if n := decider.calls.Load(); n != 0 {
		t.Fatalf("decider calls after resume = %d, want 0: the retry does not fit beside the interrupted call", n)
	}
	wantTurn(t, turns(t, f, id)[0], "observation", false, `"BUDGET_EXCEEDED"`)
}

// A model call interrupted by a restart keeps its input estimate against
// the input cap after resume, so its reissue is admitted only if both fit.
func TestInputLimitCountsInterruptedModelCall(t *testing.T) {
	f := newFixture(newCompleter(text("prose after restart")))
	f.cfg.Accounting = fixedEstimates{Accounting: f.cfg.Accounting, completion: 100, decision: 100}
	id := "input-limit-interrupted-model"
	interrupt(t, f, request(id, harness.Limits{MaxTurns: 3, MaxInputTokens: 150}))

	e, err := f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1: the reissue does not fit beside the interrupted call", n)
	}
}
