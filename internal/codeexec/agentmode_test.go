package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// checkAgentGolden compares r with testdata/agentmode/<name>.golden.json.
func checkAgentGolden(t *testing.T, name string, r codeexec.Result) {
	t.Helper()
	checkGoldenIn(t, "agentmode", name, r)
}

// callTool is a tool that counts its calls and runs fn.
func callTool(name string, calls *atomic.Int32, fn func(ctx context.Context) (string, error)) core.Tool {
	return core.NewTool(name, "Test tool "+name+".", func(ctx context.Context, _ json.RawMessage) (string, error) {
		if calls != nil {
			calls.Add(1)
		}
		return fn(ctx)
	})
}

// constTool returns out at once.
func constTool(name string, calls *atomic.Int32, out string) core.Tool {
	return callTool(name, calls, func(context.Context) (string, error) { return out, nil })
}

// onFinish admits every call of b and closes done when the first admission
// finishes, which happens as its outcome is delivered to the script.
func onFinish(b *codeexec.Binding, done chan struct{}) {
	var once sync.Once
	b.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		return codeexec.Admission{Finish: func(budget.Charge) { once.Do(func() { close(done) }) }}, nil
	}
}

func agentScript(source string, bindings ...codeexec.Binding) codeexec.Script {
	return codeexec.Script{Manifest: codeexec.Manifest{Source: source}, Mode: codeexec.AgentMode, Bindings: bindings}
}

func TestAgentCompleteSetsCompletionAndReturn(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`return agent.complete({a: 1});`))
	if !r.OK || string(r.Completion) != `{"a":1}` || string(r.Return) != `{"a":1}` {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "first_complete", r)
}

func TestAgentCompleteReturnsFrozenSnapshot(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`
const input = {a: [1]};
const snap = agent.complete(input);
input.a.push(2);
try { snap.a.push(3); } catch {}
return [Object.isFrozen(snap), Object.isFrozen(snap.a), snap.a.length];`))
	if !r.OK || string(r.Return) != `[true,true,1]` || string(r.Completion) != `{"a":[1]}` {
		t.Fatalf("result = %+v", r)
	}
}

func TestAgentScriptEndsSuccessfully(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`console.log("progress"); return {x: [1, "y"]};`))
	if !r.OK || string(r.Return) != `{"x":[1,"y"]}` || r.Console != "progress" || r.Completion != nil {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "script_ends", r)
}

func TestAgentUndefinedReturnIsNil(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`agent.complete(1);`))
	if !r.OK || r.Return != nil || string(r.Completion) != `1` {
		t.Fatalf("result = %+v", r)
	}
}

func TestAgentCompleteTwiceThrows(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`
agent.complete(1);
try { agent.complete(2); } catch (e) { return e.code; }
return "no throw";`))
	if !r.OK || string(r.Return) != `"COMPLETION_ALREADY_REQUESTED"` || string(r.Completion) != `1` {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "second_complete", r)
}

func TestHostCallAfterCompleteRejects(t *testing.T) {
	var calls atomic.Int32
	r := execute(t, executeContext(t), agentScript(`
agent.complete(1);
try { await tools.a({}); } catch (e) { return [e.code, agent.output.validate(1).valid]; }
return "resolved";`, toolBindings(t, constTool("a", &calls, `"a"`))...))
	if !r.OK || string(r.Return) != `["COMPLETION_ALREADY_REQUESTED",true]` || calls.Load() != 0 {
		t.Fatalf("result = %+v, calls = %d", r, calls.Load())
	}
	checkAgentGolden(t, "host_call_after_complete", r)
}

func TestThrowAfterCompleteDiscardsIntent(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`agent.complete(1); throw new Error("boom");`))
	if r.OK || r.Completion != nil || r.Error != "Error: boom" {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "throw_after_complete", r)
}

func TestExitKeepsIntent(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`agent.complete(1); exit(); return 2;`))
	if !r.OK || string(r.Completion) != `1` || r.Return != nil {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "exit_keeps_intent", r)
}

func TestQueuedEffectfulAtEndFailsNotRun(t *testing.T) {
	var calls atomic.Int32
	r := execute(t, executeContext(t), agentScript(`tools.write({}); return agent.complete({});`,
		toolBindings(t, constTool("write", &calls, `"written"`))...))
	if r.OK || r.Completion != nil || len(r.PendingAtEnd) != 1 || r.PendingAtEnd[0].Status != "dropped" || calls.Load() != 0 {
		t.Fatalf("result = %+v, calls = %d", r, calls.Load())
	}
	checkAgentGolden(t, "queued_effectful_at_end", r)
}

func TestQueuedReadOnlyAtEndDropped(t *testing.T) {
	var calls atomic.Int32
	decider := deciderFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		calls.Add(1)
		return noulResult(in), nil
	})
	r := execute(t, executeContext(t), agentScript(noulQuestion+`classify(q); return 1;`, codeexec.ClassifyBinding(decider, nil)))
	if !r.OK || len(r.Ops) != 1 || r.Ops[0].Status != "dropped" || len(r.PendingAtEnd) != 0 || calls.Load() != 0 {
		t.Fatalf("result = %+v, calls = %d", r, calls.Load())
	}
	checkAgentGolden(t, "queued_read_only_at_end", r)
}

func TestPendingReadOnlyAtEndAbandoned(t *testing.T) {
	cancelled := make(chan struct{})
	decider := deciderFunc(func(ctx context.Context, _ core.DecisionInput) (core.DecisionResult, error) {
		<-ctx.Done()
		close(cancelled)
		return core.DecisionResult{}, ctx.Err()
	})
	bindings := append(toolBindings(t, constTool("fast", nil, `"fast"`)), codeexec.ClassifyBinding(decider, nil))
	r := execute(t, executeContext(t), agentScript(noulQuestion+`const c = classify(q); await tools.fast({}); return 1;`, bindings...))
	if !r.OK || string(r.Return) != `1` || len(r.PendingAtEnd) != 0 {
		t.Fatalf("result = %+v", r)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned classification was not cancelled")
	}
	checkAgentGolden(t, "pending_read_only_at_end", r)
}

func TestPendingEffectfulAtEndFailsAfterWaiting(t *testing.T) {
	var slowCalls atomic.Int32
	fastDelivered := make(chan struct{})
	slow := callTool("slow", &slowCalls, func(context.Context) (string, error) {
		<-fastDelivered
		time.Sleep(50 * time.Millisecond)
		return `"slow"`, nil
	})
	bindings := toolBindings(t, slow, constTool("fast", nil, `"fast"`))
	onFinish(&bindings[1], fastDelivered)
	r := execute(t, executeContext(t), agentScript(`const s = tools.slow({}); await tools.fast({}); return agent.complete({});`, bindings...))
	if r.OK || r.Completion != nil || len(r.PendingAtEnd) != 1 || r.PendingAtEnd[0].Target != "slow" ||
		r.PendingAtEnd[0].Status != "settled_ok" || slowCalls.Load() != 1 {
		t.Fatalf("result = %+v, slow calls = %d", r, slowCalls.Load())
	}
	checkAgentGolden(t, "pending_effectful_at_end", r)
}

// TestPendingEffectfulUnknownAtDeadline runs in a synctest bubble, whose
// fake clock advances only while every goroutine is blocked: the deadline
// cannot pass before fast is delivered and the script returns, only while
// it then waits on hang. Hang ignores its context and returns only after
// Execute, so it is certainly still running when the deadline passes; a
// tool that returned on its context's end would race the deadline.
func TestPendingEffectfulUnknownAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release, returned := make(chan struct{}), make(chan struct{})
		defer func() { close(release); <-returned }()
		hang := callTool("hang", nil, func(context.Context) (string, error) {
			defer close(returned)
			<-release
			return "", errors.New("released after the script ended")
		})
		s := agentScript(`tools.hang({}); await tools.fast({}); return agent.complete({});`,
			toolBindings(t, hang, constTool("fast", nil, `"fast"`))...)
		s.Manifest.Deadline = time.Now().Add(200 * time.Millisecond)
		r := execute(t, executeContext(t), s)
		if r.OK || len(r.PendingAtEnd) != 1 || r.PendingAtEnd[0].Status != "unknown" {
			t.Fatalf("result = %+v", r)
		}
		if want := "tools.hang (#1): unknown"; !strings.Contains(r.Error, want) {
			t.Fatalf("error %q does not contain %q", r.Error, want)
		}
	})
}

func TestRaceLoserPendingFails(t *testing.T) {
	aDelivered := make(chan struct{})
	b := callTool("b", nil, func(context.Context) (string, error) {
		<-aDelivered
		return `"b"`, nil
	})
	bindings := toolBindings(t, constTool("a", nil, `"a"`), b)
	onFinish(&bindings[0], aDelivered)
	r := execute(t, executeContext(t), agentScript(`await Promise.race([tools.a({}), tools.b({})]); return agent.complete({});`, bindings...))
	if r.OK || len(r.PendingAtEnd) != 1 || r.PendingAtEnd[0].Target != "b" {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "race_loser_pending", r)
}

func TestOutputValidateIntrinsic(t *testing.T) {
	ctx := executeContext(t)
	schema, err := codeexec.CompileOutputSchema(ctx, json.RawMessage(`{"type":"object","properties":{"n":{"type":"number"}},"required":["n"]}`), defaultSchemaLimits)
	if err != nil {
		t.Fatal(err)
	}
	s := agentScript(`return [agent.output.validate({n: "x"}), agent.output.schema, Object.isFrozen(agent.output.schema)];`)
	s.Output = schema
	r := execute(t, ctx, s)
	want, err := json.Marshal([]any{schema.Validate(ctx, json.RawMessage(`{"n":"x"}`)), schema.Schema(), true})
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK || string(r.Return) != string(want) {
		t.Fatalf("return = %s, want %s (result %+v)", r.Return, want, r)
	}

	r = execute(t, ctx, agentScript(`return [agent.output.schema === undefined, agent.output.validate(1)];`))
	if !r.OK || string(r.Return) != `[true,{"valid":true,"issues":[]}]` {
		t.Fatalf("result = %+v", r)
	}
}

// TestCancelWaitsGraceThenReports runs in a synctest bubble, so the grace
// and stubborn's sleep are fake time: the grace always expires first.
func TestCancelWaitsGraceThenReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 2)
		stubbornReturned := make(chan struct{})
		stubborn := callTool("stubborn", nil, func(context.Context) (string, error) {
			defer close(stubbornReturned)
			started <- "stubborn"
			time.Sleep(200 * time.Millisecond)
			return `"late"`, nil
		})
		polite := callTool("polite", nil, func(ctx context.Context) (string, error) {
			started <- "polite"
			<-ctx.Done()
			return "", ctx.Err()
		})
		cancel := make(chan codeexec.CancelRequest, 1)
		s := agentScript(`await Promise.all([tools.stubborn({}), tools.polite({})]); return 1;`, toolBindings(t, stubborn, polite)...)
		s.Cancel = cancel
		type outcome struct {
			r   codeexec.Result
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			r, err := codeexec.Execute(executeContext(t), s)
			done <- outcome{r, err}
		}()
		<-started
		<-started
		cancelledAt := time.Now()
		cancel <- codeexec.CancelRequest{GraceDeadline: cancelledAt.Add(50 * time.Millisecond)}
		out := <-done
		if elapsed := time.Since(cancelledAt); elapsed >= 190*time.Millisecond {
			t.Fatalf("Execute returned %v after cancel, want about the 50ms grace", elapsed)
		}
		var ce *codeexec.CancelledError
		if !errors.As(out.err, &ce) {
			t.Fatalf("err = %v, want *CancelledError", out.err)
		}
		if len(ce.Unsettled) != 1 || ce.Unsettled[0].Target != "stubborn" || ce.Unsettled[0].Ordinal != 1 {
			t.Fatalf("unsettled = %+v", ce.Unsettled)
		}
		<-stubbornReturned // the bubble must not end with stubborn still running
	})
}

func TestAgentContextEndReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(executeContext(t))
	started := make(chan struct{})
	block := callTool("block", nil, func(callCtx context.Context) (string, error) {
		close(started)
		<-callCtx.Done()
		return "", callCtx.Err()
	})
	go func() { <-started; cancel() }()
	_, err := codeexec.Execute(ctx, agentScript(`await tools.block({}); return 1;`, toolBindings(t, block)...))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// A context that ended before the script started is reported the same way.
	if _, err := codeexec.Execute(ctx, agentScript(`return 1;`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// denyAll makes every admission of b fail with a budget denial, counting
// the attempts.
func denyAll(b *codeexec.Binding, admits *atomic.Int32) {
	b.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		if admits != nil {
			admits.Add(1)
		}
		return codeexec.Admission{}, budget.ErrExceeded
	}
}

func TestAgentAdmissionDenialIsDelivered(t *testing.T) {
	var calls atomic.Int32
	bindings := toolBindings(t, constTool("no", &calls, `"ran"`))
	denyAll(&bindings[0], nil)
	r := execute(t, executeContext(t), agentScript(`try { await tools.no({}); } catch (e) { return ["caught", e.code]; } return "resolved";`, bindings...))
	if !r.OK || string(r.Return) != `["caught","BUDGET_EXCEEDED"]` || calls.Load() != 0 {
		t.Fatalf("result = %+v, calls = %d", r, calls.Load())
	}

	// A denial is delivered at once even while another call is still running.
	hang := deciderFunc(func(ctx context.Context, _ core.DecisionInput) (core.DecisionResult, error) {
		<-ctx.Done()
		return core.DecisionResult{}, ctx.Err()
	})
	bindings = append(toolBindings(t, constTool("no", nil, `"ran"`)), codeexec.ClassifyBinding(hang, nil))
	denyAll(&bindings[0], nil)
	s := agentScript(noulQuestion+`classify(q); try { await tools.no({}); } catch (e) { return "caught"; } return "resolved";`, bindings...)
	s.Manifest.Deadline = time.Now().Add(5 * time.Second)
	r = execute(t, executeContext(t), s)
	if !r.OK || string(r.Return) != `"caught"` {
		t.Fatalf("result = %+v", r)
	}
}

func TestCancelInterruptedByParentShutdown(t *testing.T) {
	started := make(chan struct{})
	stubborn := callTool("stubborn", nil, func(context.Context) (string, error) {
		close(started)
		time.Sleep(3 * time.Second)
		return `"late"`, nil
	})
	ctx, stop := context.WithCancel(executeContext(t))
	defer stop()
	cancel := make(chan codeexec.CancelRequest, 1)
	s := agentScript(`await tools.stubborn({}); return 1;`, toolBindings(t, stubborn)...)
	s.Cancel = cancel
	done := make(chan error, 1)
	go func() {
		_, err := codeexec.Execute(ctx, s)
		done <- err
	}()
	<-started
	cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(10 * time.Second)}
	time.Sleep(50 * time.Millisecond) // let the grace wait begin
	stoppedAt := time.Now()
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(stoppedAt); elapsed > time.Second {
			t.Fatalf("Execute returned %v after shutdown", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parent shutdown did not interrupt the cancel grace")
	}
}

func TestCancelWaitingBeforeStartLaunchesNothing(t *testing.T) {
	var admits, calls atomic.Int32
	bindings := toolBindings(t, constTool("a", &calls, `"a"`))
	bindings[0].Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		admits.Add(1)
		return codeexec.Admission{}, nil
	}
	cancel := make(chan codeexec.CancelRequest, 1)
	cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(time.Second)}
	s := agentScript(`await tools.a({}); return 1;`, bindings...)
	s.Cancel = cancel
	_, err := codeexec.Execute(executeContext(t), s)
	var ce *codeexec.CancelledError
	if !errors.As(err, &ce) || len(ce.Unsettled) != 0 {
		t.Fatalf("err = %v, want *CancelledError with nothing unsettled", err)
	}
	if admits.Load() != 0 || calls.Load() != 0 {
		t.Fatalf("admits = %d, calls = %d, want 0 and 0", admits.Load(), calls.Load())
	}
}

func TestCancelWaitingBeforeDeliveryDeliversNothing(t *testing.T) {
	cancel := make(chan codeexec.CancelRequest, 1)
	var calls atomic.Int32
	// The tool queues the cancel before returning, so the cancel is waiting
	// when its outcome reaches the run loop.
	a := callTool("a", nil, func(context.Context) (string, error) {
		cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(time.Second)}
		return `"a"`, nil
	})
	s := agentScript(`await tools.a({}); await tools.b({}); return 1;`, toolBindings(t, a, constTool("b", &calls, `"b"`))...)
	s.Cancel = cancel
	r, err := codeexec.Execute(executeContext(t), s)
	var ce *codeexec.CancelledError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CancelledError", err)
	}
	if calls.Load() != 0 || len(r.Ops) != 1 || r.Ops[0].Status != "settled_ok" {
		t.Fatalf("result = %+v, b calls = %d", r, calls.Load())
	}
}

func TestCancelQueuedDuringAdmissionLaunchesNothing(t *testing.T) {
	cancel := make(chan codeexec.CancelRequest, 1)
	var admits, calls atomic.Int32
	var charges []budget.Charge
	bindings := toolBindings(t, constTool("a", &calls, `"a"`), constTool("b", &calls, `"b"`))
	// a's admission succeeds but queues a cancel, which must stop a's launch
	// and every later admission.
	bindings[0].Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		admits.Add(1)
		cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(time.Second)}
		return codeexec.Admission{Reservation: 7, Finish: func(c budget.Charge) { charges = append(charges, c) }}, nil
	}
	bindings[1].Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		admits.Add(1)
		return codeexec.Admission{}, nil
	}
	s := agentScript(`await Promise.all([tools.a({}), tools.b({})]); return 1;`, bindings...)
	s.Cancel = cancel
	_, err := codeexec.Execute(executeContext(t), s)
	var ce *codeexec.CancelledError
	if !errors.As(err, &ce) || len(ce.Unsettled) != 0 {
		t.Fatalf("err = %v, want *CancelledError with nothing unsettled", err)
	}
	if calls.Load() != 0 || admits.Load() != 1 {
		t.Fatalf("calls = %d, admits = %d, want 0 and 1", calls.Load(), admits.Load())
	}
	if want := []budget.Charge{{Units: 0, Complete: true}}; !slices.Equal(charges, want) {
		t.Fatalf("a's admission finished with %v, want %v", charges, want)
	}
}

func TestCancelQueuedDuringDenialDeliversNothing(t *testing.T) {
	cancel := make(chan codeexec.CancelRequest, 1)
	bindings := toolBindings(t, constTool("no", nil, `"no"`))
	bindings[0].Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(time.Second)}
		return codeexec.Admission{}, budget.ErrExceeded
	}
	s := agentScript(`try { await tools.no({}); } catch (e) { console.log("denial delivered"); return "caught"; }`, bindings...)
	s.Cancel = cancel
	r, err := codeexec.Execute(executeContext(t), s)
	var ce *codeexec.CancelledError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CancelledError", err)
	}
	if r.Console != "" {
		t.Fatalf("Console = %q, want empty: the denial reached the script after cancel", r.Console)
	}
}

func TestAgentCompleteWithoutOutputIsNull(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`const v = agent.complete(); return [v === null, Object.isFrozen(v)];`))
	if !r.OK || string(r.Return) != `[true,true]` || string(r.Completion) != `null` {
		t.Fatalf("result = %+v", r)
	}
	r = execute(t, executeContext(t), agentScript(`return agent.complete();`))
	if !r.OK || string(r.Return) != `null` || string(r.Completion) != `null` {
		t.Fatalf("result = %+v", r)
	}
}

func TestInterruptedRunReportsSettledOps(t *testing.T) {
	decider := deciderFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return noulResult(in), nil
	})
	run := func(t *testing.T, interrupt func(ctx context.CancelFunc, cancel chan<- codeexec.CancelRequest)) (codeexec.Result, error) {
		started := make(chan struct{})
		block := callTool("block", nil, func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		})
		ctx, stop := context.WithCancel(executeContext(t))
		defer stop()
		cancel := make(chan codeexec.CancelRequest, 1)
		s := agentScript(noulQuestion+`await classify(q); await tools.block({}); return agent.complete(1);`,
			append(toolBindings(t, block), codeexec.ClassifyBinding(decider, nil))...)
		s.Cancel = cancel
		go func() { <-started; interrupt(stop, cancel) }()
		return codeexec.Execute(ctx, s)
	}
	check := func(t *testing.T, r codeexec.Result) {
		t.Helper()
		if r.OK || r.Completion != nil || len(r.PendingAtEnd) != 0 || len(r.Ops) < 1 {
			t.Fatalf("result = %+v", r)
		}
		c := r.Ops[0]
		if c.Kind != "classify" || c.Status != "settled_ok" || c.Usage == nil || c.Usage.InputTokens != 2 || c.Usage.OutputTokens != 1 {
			t.Fatalf("classification summary = %+v", c)
		}
	}
	t.Run("cancel", func(t *testing.T) {
		r, err := run(t, func(_ context.CancelFunc, cancel chan<- codeexec.CancelRequest) {
			cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(time.Second)}
		})
		var ce *codeexec.CancelledError
		if !errors.As(err, &ce) {
			t.Fatalf("err = %v, want *CancelledError", err)
		}
		check(t, r)
	})
	t.Run("context", func(t *testing.T) {
		r, err := run(t, func(stop context.CancelFunc, _ chan<- codeexec.CancelRequest) { stop() })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		check(t, r)
	})
}
