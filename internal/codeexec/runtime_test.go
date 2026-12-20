package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/quickjs"

	"github.com/nickethier/agentkit/core"
)

// failTool always fails with "tool exploded".
func failTool() core.Tool {
	return core.NewTool("fail", "Always fails.", func(context.Context, noArgs) (string, error) {
		return "", errors.New("tool exploded")
	})
}

// countingTool tracks tool starts and peak concurrency, ignoring cancellation.
type countingTool struct {
	delay   time.Duration
	active  atomic.Int32
	started atomic.Int32
	peak    atomic.Int32
}

func (*countingTool) Name() string            { return "counted" }
func (*countingTool) Description() string     { return "Counts starts." }
func (*countingTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t *countingTool) Execute(context.Context, json.RawMessage) (string, error) {
	t.started.Add(1)
	n := t.active.Add(1)
	for peak := t.peak.Load(); n > peak; peak = t.peak.Load() {
		if t.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	defer t.active.Add(-1)
	time.Sleep(t.delay)
	return `"ok"`, nil
}

// testMemoryLimit is the VM memory limit for tests that do not test it.
const testMemoryLimit uintptr = 256 << 20

func runScript(t *testing.T, ctx context.Context, code string, tools ...core.Tool) runResult {
	t.Helper()
	return run(ctx, code, bind(t, tools...), Options{MemoryLimit: testMemoryLimit})
}

func TestRunReturnValueAndText(t *testing.T) {
	r := runScript(t, context.Background(), `text("first"); console.log("a", 1, {b: 2}); return {done: true};`)
	if r.err != nil {
		t.Fatalf("err = %v", r.err)
	}
	want := "first\na 1 {\"b\":2}\n{\"done\":true}"
	if r.output != want {
		t.Fatalf("output = %q, want %q", r.output, want)
	}
}

func TestRunConsoleLevels(t *testing.T) {
	r := runScript(t, context.Background(), `console.info("i"); console.warn("w"); console.error("e"); console.debug("d");`)
	if r.err != nil || r.output != "i\nw\ne\nd" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunToolCallsRunInParallel(t *testing.T) {
	start := time.Now()
	r := runScript(t, context.Background(),
		`const rs = await Promise.all([1,2,3,4,5].map((i) => tools.sleep({ms: 200, value: String(i)})));
		 return rs.map((x) => x.echo).join(",");`,
		sleepTool(nil))
	if r.err != nil {
		t.Fatalf("err = %v", r.err)
	}
	if r.output != "1,2,3,4,5" {
		t.Fatalf("output = %q", r.output)
	}
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Fatalf("5 parallel 200ms calls took %v; they did not overlap", d)
	}
}

func TestRunToolCallsConcurrencyLimit(t *testing.T) {
	tool := &countingTool{delay: 20 * time.Millisecond}
	r := runScript(t, context.Background(), `return (await Promise.all(Array.from({length: 50}, () => tools.counted({})))).length;`, tool)
	if r.err != nil || r.output != "50" || tool.started.Load() != 50 || tool.peak.Load() != 16 {
		t.Fatalf("output = %q, err = %v, started = %d, peak = %d", r.output, r.err, tool.started.Load(), tool.peak.Load())
	}
}

func TestRunToolCallsPendingLimit(t *testing.T) {
	tool := &countingTool{delay: 5 * time.Millisecond}
	r := runScript(t, context.Background(), `const results = await Promise.allSettled(Array.from({length: 1100}, () => tools.counted({})));
	  return [results.filter(x => x.status === "fulfilled").length,
	    results.filter(x => x.status === "rejected").length,
	    [...new Set(results.filter(x => x.status === "rejected").map(x => x.reason.message))]];`, tool)
	want := `[1024,76,["too many tool calls pending (limit 1024)"]]`
	if r.err != nil || r.output != want || tool.started.Load() != 1024 {
		t.Fatalf("output = %q, err = %v, started = %d", r.output, r.err, tool.started.Load())
	}
}

func TestRunUnawaitedQueuedCallsDoNotStartAfterReturn(t *testing.T) {
	tool := &countingTool{delay: 300 * time.Millisecond}
	r := runScript(t, context.Background(), `for (let i = 0; i < 100; i++) tools.counted({}); return "done";`, tool)
	if r.err != nil || r.output != "done" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := tool.started.Load(); n != 16 {
		t.Fatalf("started = %d, want 16", n)
	}
}

func TestRunToolOutputNotJSONResolvesToString(t *testing.T) {
	r := runScript(t, context.Background(), `const s = await tools.plain({}); return typeof s + ":" + s;`, plainTool())
	if r.err != nil || r.output != "string:hello, not json" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunToolReceivesArgsAsJSON(t *testing.T) {
	r := runScript(t, context.Background(),
		`const a = await tools.echo_args({n: 1, s: "x"}); const b = await tools.echo_args(); return [a, b];`,
		rawTool{})
	if r.err != nil || r.output != `[{"n":1,"s":"x"},{}]` {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunToolErrorRejects(t *testing.T) {
	r := runScript(t, context.Background(),
		`try { await tools.fail({}); } catch (e) { text("caught: " + e.message + " " + (e instanceof Error)); }
		 const rs = await Promise.allSettled([tools.sleep({ms: 1, value: "ok"}), tools.fail({})]);
		 return rs.map((x) => x.status);`,
		sleepTool(nil), failTool())
	if r.err != nil {
		t.Fatalf("err = %v", r.err)
	}
	want := "caught: tool exploded true\n[\"fulfilled\",\"rejected\"]"
	if r.output != want {
		t.Fatalf("output = %q, want %q", r.output, want)
	}
}

func TestRunUnserializableToolArgsRejectPromises(t *testing.T) {
	r := runScript(t, context.Background(), `const rs = await Promise.allSettled([tools.echo_args({big: 1n}), tools.echo_args(() => 1)]);
	  return rs.map(x => [x.status, x.reason instanceof TypeError, x.reason.message]);`, rawTool{})
	if r.err != nil || !strings.Contains(r.output, `[["rejected",true,`) || !strings.HasSuffix(r.output, `["rejected",true,"tool arguments must be JSON-serializable"]]`) {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunLongErrorMessageIsCapped(t *testing.T) {
	r := runScript(t, context.Background(), `throw "x".repeat(100000);`)
	want := strings.Repeat("x", maxErrorChars) + " [... 91808 characters omitted]"
	if r.err == nil || r.err.Error() != want {
		t.Fatalf("err has %d bytes", len(fmt.Sprint(r.err)))
	}
}

func TestRunUnconvertibleThrowFails(t *testing.T) {
	r := runScript(t, context.Background(), `text("before"); throw { toString() { throw new Error("no"); } };`)
	if r.err == nil || r.err.Error() != "script threw a value that cannot be converted to a string" || r.output != "before" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunThrowKeepsPartialOutput(t *testing.T) {
	r := runScript(t, context.Background(),
		`text("before"); await tools.sleep({ms: 1}); throw new Error("bad thing");`, sleepTool(nil))
	if r.err == nil || r.err.Error() != "Error: bad thing" {
		t.Fatalf("err = %v", r.err)
	}
	if r.output != "before" {
		t.Fatalf("output = %q", r.output)
	}
}

func TestRunSyntaxError(t *testing.T) {
	r := runScript(t, context.Background(), `text("x"); return (;`)
	if r.err == nil || !strings.Contains(r.err.Error(), "SyntaxError") {
		t.Fatalf("err = %v", r.err)
	}
}

func TestRunNeverSettlingPromiseFailsImmediately(t *testing.T) {
	start := time.Now()
	r := runScript(t, context.Background(), `text("waiting"); await new Promise(() => {}); return "unreachable";`)
	if r.err != errNeverSettles {
		t.Fatalf("err = %v, want errNeverSettles", r.err)
	}
	if r.output != "waiting" {
		t.Fatalf("output = %q", r.output)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestRunUnknownToolIsTypeError(t *testing.T) {
	r := runScript(t, context.Background(), `return await tools.nope({});`)
	if r.err == nil || !strings.Contains(r.err.Error(), "TypeError") {
		t.Fatalf("err = %v", r.err)
	}
}

func TestRunExit(t *testing.T) {
	r := runScript(t, context.Background(),
		`text("a"); await tools.sleep({ms: 1}); exit(); text("after exit");`, sleepTool(nil))
	if r.err != nil || r.output != "a" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunExitInsideTryStillEnds(t *testing.T) {
	r := runScript(t, context.Background(), `try { exit(); } catch (e) { text("caught"); } throw new Error("later");`)
	if r.err != nil || r.output != "" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

// TestRunCtxDeadlineStopsCPULoop lets the deadline pass only after the
// sleep call has returned, so text and the call always run first; the
// loop is then running or about to run.
func TestRunCtxDeadlineStopsCPULoop(t *testing.T) {
	ctx := newExpiringContext()
	defer ctx.expire()
	slept := core.NewTool("sleep", "Returns, then lets the deadline pass.", func(context.Context, sleepArgs) (string, error) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			ctx.expire()
		}()
		return `{}`, nil
	})
	start := time.Now()
	r := runScript(t, ctx, `text("started"); await tools.sleep({ms: 1}); while (true) {}`, slept)
	if r.err == nil || r.err.Error() != "script timed out" {
		t.Fatalf("err = %v", r.err)
	}
	if r.output != "started" {
		t.Fatalf("output = %q", r.output)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestRunCtxCancelStopsCPULoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	r := runScript(t, ctx, `while (true) {}`)
	if r.err == nil || r.err.Error() != "script cancelled" {
		t.Fatalf("err = %v", r.err)
	}
}

// TestRunCtxDeadlineWhileWaitingOnTool lets the deadline pass once the
// tool has been called, so the call always observes it.
func TestRunCtxDeadlineWhileWaitingOnTool(t *testing.T) {
	ctx := newExpiringContext()
	cancelled := make(chan struct{}, 1)
	sleep := core.NewTool("sleep", "Lets the deadline pass, then waits for its context.", func(callCtx context.Context, _ sleepArgs) (string, error) {
		ctx.expire()
		<-callCtx.Done()
		cancelled <- struct{}{}
		return "", callCtx.Err()
	})
	r := runScript(t, ctx, `return await tools.sleep({ms: 10000});`, sleep)
	if r.err == nil || r.err.Error() != "script timed out" {
		t.Fatalf("err = %v", r.err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("tool call was not cancelled")
	}
}

func TestRunUnawaitedCallsCancelledAtEnd(t *testing.T) {
	cancelled := make(chan struct{}, 2)
	r := runScript(t, context.Background(),
		`tools.sleep({ms: 10000}); tools.sleep({ms: 10000}); return "early";`, sleepTool(cancelled))
	if r.err != nil || r.output != "early" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatalf("call %d was not cancelled", i+1)
		}
	}
}

func TestRunMemoryLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := run(ctx, `const a = []; while (true) a.push("x".repeat(1024) + a.length);`, nil, Options{MemoryLimit: 32 << 20})
	if r.err == nil || !strings.Contains(r.err.Error(), "out of memory") {
		t.Fatalf("err = %v", r.err)
	}
}

func TestRunOutputLimit(t *testing.T) {
	// Eight 1 MiB items plus their newlines exceed 8 MiB, so the eighth fails.
	r := runScript(t, context.Background(), `const s = "x".repeat(1 << 20); for (;;) text(s);`)
	if r.err == nil || r.err.Error() != "script output exceeds 8 MiB" {
		t.Fatalf("err = %v", r.err)
	}
	if len(r.output) != 7<<20+6 {
		t.Fatalf("kept %d bytes of output", len(r.output))
	}
}

func TestRunCaughtOutputOverflowStillFails(t *testing.T) {
	r := runScript(t, context.Background(), `const s = "x".repeat(1 << 20); try { for (;;) text(s); } catch (e) { return "done"; }`)
	if r.err == nil || r.err.Error() != "script output exceeds 8 MiB" {
		t.Fatalf("err = %v", r.err)
	}
	if len(r.output) != 7<<20+6 {
		t.Fatalf("kept %d bytes of output", len(r.output))
	}
}

func TestRunOversizedReturnValueFails(t *testing.T) {
	r := runScript(t, context.Background(), `return "x".repeat(9 << 20);`)
	if r.err == nil || r.err.Error() != "script output exceeds 8 MiB" {
		t.Fatalf("err = %v", r.err)
	}
}

func TestRunUnserializableReturnValueFails(t *testing.T) {
	r := runScript(t, context.Background(), `text("before"); return 1n;`)
	if r.err == nil || !strings.Contains(r.err.Error(), "TypeError") || r.output != "before" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunEmptyThrowFails(t *testing.T) {
	r := runScript(t, context.Background(), `text("partial"); throw "";`)
	if r.err == nil || r.err.Error() != emptyThrowMessage || r.output != "partial" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunCaughtExitStopsScript(t *testing.T) {
	start := time.Now()
	r := runScript(t, context.Background(), `text("a"); try { exit(); } catch (e) { while (true) {} }`)
	if r.err != nil || r.output != "a" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestRunToolsHaveNoPrototype(t *testing.T) {
	r := runScript(t, context.Background(), `return [typeof tools.constructor, Object.hasOwn(tools, "__proto__"), typeof tools.__proto__];`, rawTool{}, namedTool{name: "__proto__"})
	if r.err != nil || r.output != `["undefined",true,"function"]` {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunHasNoHostGlobals(t *testing.T) {
	r := runScript(t, context.Background(),
		`return [typeof fetch, typeof require, typeof setTimeout, typeof setInterval, typeof process, typeof std, typeof os].join(",");`)
	want := strings.TrimSuffix(strings.Repeat("undefined,", 7), ",")
	if r.err != nil || r.output != want {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunAllToolsAndDescribeTool(t *testing.T) {
	r := runScript(t, context.Background(),
		`text(ALL_TOOLS);
		 const byName = await describeTool("echo-args");
		 const byID = await describeTool("echo_args");
		 const none = await describeTool("missing");
		 return [byName.name, byName.description, byName.schema.type, byID.name, none === undefined];`,
		rawTool{}, plainTool())
	if r.err != nil {
		t.Fatalf("err = %v", r.err)
	}
	want := `[{"name":"echo-args","description":"Echoes its input."},{"name":"plain","description":"Returns plain text."}]` + "\n" +
		`["echo-args","Echoes its input.","object","echo-args",true]`
	if r.output != want {
		t.Fatalf("output = %q, want %q", r.output, want)
	}
}

func TestRunScriptsShareNoState(t *testing.T) {
	if r := runScript(t, context.Background(), `globalThis.leak = 1;`); r.err != nil {
		t.Fatalf("err = %v", r.err)
	}
	r := runScript(t, context.Background(), `return typeof leak;`)
	if r.err != nil || r.output != "undefined" {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestRunDirectCallToUnknownToolRejects(t *testing.T) {
	r := runScript(t, context.Background(), `try { await __call("nope", "{}"); } catch (e) { const r = JSON.parse(e); return {message: r.message, hasCode: "code" in r}; }`)
	if r.err != nil || r.output != `{"message":"unknown tool \"nope\"","hasCode":false}` {
		t.Fatalf("output = %q, err = %v", r.output, r.err)
	}
}

func TestWatchContextRepeatsInterrupt(t *testing.T) {
	vm, err := quickjs.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = vm.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stop := make(chan struct{})
	done := make(chan struct{})
	go watchContext(ctx, vm, stop, done)
	defer func() { close(stop); <-done }()
	// Each Eval clears the interrupt flag on entry, so this loop only stops
	// if the watcher interrupts again after Eval has started.
	time.Sleep(5 * interruptInterval)
	evalDone := make(chan error, 1)
	go func() {
		_, err := vm.Eval(`while (true) {}`, quickjs.EvalGlobal)
		evalDone <- err
	}()
	select {
	case err := <-evalDone:
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("eval started after the context ended was never interrupted")
	}
}
