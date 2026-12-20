package codeexec_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// updateGoldens reports whether -update was passed. The flag is registered
// by the package's internal tests, which share this test binary.
func updateGoldens() bool {
	f := flag.Lookup("update")
	return f != nil && f.Value.String() == "true"
}

// checkGolden compares r, as indented JSON, with testdata/execute/<name>.golden.json.
func checkGolden(t *testing.T, name string, r codeexec.Result) {
	t.Helper()
	checkGoldenIn(t, "execute", name, r)
}

// checkGoldenIn compares r, as indented JSON, with testdata/<dir>/<name>.golden.json.
func checkGoldenIn(t *testing.T, dir, name string, r codeexec.Result) {
	t.Helper()
	checkJSONGolden(t, dir, name, r)
}

// checkJSONGolden compares v, as indented JSON, with testdata/<dir>/<name>.golden.json.
func checkJSONGolden(t *testing.T, dir, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", dir, name+".golden.json")
	if updateGoldens() {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("golden differs from %s:\n%s", path, got)
	}
}

func executeContext(t *testing.T) context.Context {
	t.Helper()
	return executeContextWithin(t, 10*time.Second)
}

// largeValueContext bounds a run that moves a value near a state limit
// through the VM, which instrumented QuickJS slows by over 20x under -race.
func largeValueContext(t *testing.T) context.Context {
	t.Helper()
	if raceEnabled {
		return executeContextWithin(t, 60*time.Second)
	}
	return executeContext(t)
}

func executeContextWithin(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func toolBindings(t *testing.T, tools ...core.Tool) []codeexec.Binding {
	t.Helper()
	b, err := codeexec.ToolBindings(tools)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func execute(t *testing.T, ctx context.Context, s codeexec.Script) codeexec.Result {
	t.Helper()
	r, err := codeexec.Execute(ctx, s)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return r
}

// opIDTool returns the operation ID its call ran under, as a JSON string.
func opIDTool(name string, seen *sync.Map) core.Tool {
	return core.NewTool(name, "Returns its operation ID.", func(ctx context.Context, _ json.RawMessage) (string, error) {
		id := codeexec.OperationID(ctx)
		seen.Store(id, name)
		b, err := json.Marshal(id)
		return string(b), err
	})
}

type deciderFunc func(context.Context, core.DecisionInput) (core.DecisionResult, error)

func (f deciderFunc) Decide(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
	return f(ctx, in)
}

func noulResult(in core.DecisionInput) core.DecisionResult {
	answers := map[string]core.DecisionAnswer{}
	for id := range in.Questions {
		answers[id] = &core.NoulAnswer{Noul: 0.25}
	}
	return core.DecisionResult{Model: "test-model", Answers: answers, Usage: &core.DecisionUsage{InputTokens: 2, OutputTokens: 1}}
}

const noulQuestion = `const q = {state: "synthetic", questions: {review: {type: "noul", instructions: "Review?"}}};`

func TestExecuteToolCallsInOrdinalOrder(t *testing.T) {
	if id := codeexec.OperationID(context.Background()); id != "" {
		t.Fatalf("OperationID outside a binding call = %q", id)
	}
	var seen sync.Map
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `return await Promise.all([tools.a({n: 1}), tools.b({n: 2}), tools.a({n: 3})]);`},
		Bindings: toolBindings(t, opIDTool("a", &seen), opIDTool("b", &seen)),
	})
	for id, tool := range map[string]string{"#1": "a", "#2": "b", "#3": "a"} {
		if got, ok := seen.Load(id); !ok || got != tool {
			t.Fatalf("operation %s ran %v, want %s", id, got, tool)
		}
	}
	checkGolden(t, "tool_calls_in_ordinal_order", r)
}

func TestExecuteDenialTakesNoSlot(t *testing.T) {
	ctx := executeContext(t)
	var started sync.WaitGroup
	started.Add(2)
	bothStarted := make(chan struct{})
	go func() { started.Wait(); close(bothStarted) }()
	barrier := core.NewTool("barrier", "Blocks until two barrier calls have started.", func(ctx context.Context, _ json.RawMessage) (string, error) {
		started.Done()
		select {
		case <-bothStarted:
			return `"passed"`, nil
		case <-ctx.Done():
			return "", errors.New("barrier never saw both calls start")
		}
	})
	decider := deciderFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		t.Error("denied classification reached the decider")
		return noulResult(in), nil
	})
	deny := func(context.Context, core.DecisionInput) (codeexec.Admission, error) {
		return codeexec.Admission{}, budget.ErrExceeded
	}
	r := execute(t, ctx, codeexec.Script{
		Manifest: codeexec.Manifest{Source: noulQuestion + `
const c = classify(q).then(() => "admitted", (e) => [e.code, e.message]);
const both = Promise.all([tools.barrier({}), tools.barrier({})]);
return [await c, await both];`, Limits: codeexec.RuntimeLimits{MaxConcurrent: 2}},
		Bindings: append(toolBindings(t, barrier), codeexec.ClassifyBinding(decider, deny)),
	})
	checkGolden(t, "denial_takes_no_slot", r)
}

func TestExecuteTruncatesLargeResult(t *testing.T) {
	big := core.NewTool("big", "Returns 5 MiB of JSON.", func(context.Context, json.RawMessage) (string, error) {
		return `"` + strings.Repeat("x", 5<<20-2) + `"`, nil
	})
	// One ASCII byte then two-byte runes, so the 4 MiB cut falls inside a rune.
	wide := core.NewTool("wide", "Returns 5 MiB of two-byte runes.", func(context.Context, json.RawMessage) (string, error) {
		return "a" + strings.Repeat("é", 5<<19), nil
	})
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `const [b, w] = await Promise.all([tools.big({}), tools.wide({})]);
return [[typeof b, b.length, b.slice(-60)], [typeof w, w.length, w.includes("\ufffd"), w.slice(-60)]];`},
		Bindings: toolBindings(t, big, wide),
	})
	checkGolden(t, "truncates_large_result", r)
}

func TestExecuteAdmissionFinishedOnce(t *testing.T) {
	var mu sync.Mutex
	var finishes []string
	admitted := 0
	admit := func(context.Context, core.DecisionInput) (codeexec.Admission, error) {
		admitted++
		n := admitted
		return codeexec.Admission{Reservation: 10, Finish: func(c budget.Charge) {
			mu.Lock()
			defer mu.Unlock()
			b, _ := json.Marshal(struct {
				Admission int
				Charge    budget.Charge
			}{n, c})
			finishes = append(finishes, string(b))
		}}, nil
	}
	calls := 0
	decider := deciderFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			return noulResult(in), nil
		}
		<-ctx.Done()
		return core.DecisionResult{}, ctx.Err()
	})
	classify := codeexec.ClassifyBinding(decider, admit)
	call := classify.Call
	classify.Call = func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
		out, err := call(ctx, args)
		out.Charge = &budget.Charge{Units: 3, Complete: true}
		return out, err
	}
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: noulQuestion + `const first = await classify(q); classify(q); return first.answers;`},
		Bindings: []codeexec.Binding{classify},
	})
	checkGolden(t, "admission_finished_once", r)
	// A late return from the abandoned call must not finish its admission again.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		`{"Admission":1,"Charge":{"units":3,"complete":true}}`,
		`{"Admission":2,"Charge":{"units":10,"complete":false}}`,
	}
	if !slices.Equal(finishes, want) {
		t.Fatalf("finishes = %q, want %q", finishes, want)
	}
}

func TestExecuteRejectsInvalidArgs(t *testing.T) {
	var seen sync.Map
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `const rs = await Promise.allSettled([tools.a(() => 1), tools.a({s: "\ud800"}), tools.a({s: "ok"})]);
return rs.map((x) => x.status === "fulfilled" ? x.value : [x.reason.name, x.reason.code, x.reason.message]);`},
		Bindings: toolBindings(t, opIDTool("a", &seen)),
	})
	checkGolden(t, "rejects_invalid_args", r)
}

func TestExecuteOrdinalReservedBeforeArgumentSerialization(t *testing.T) {
	var seen sync.Map
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `let inner; const outer = tools.a({toJSON() { inner = tools.b({}); return {}; }}); return await Promise.all([outer, inner]);`},
		Bindings: toolBindings(t, opIDTool("a", &seen), opIDTool("b", &seen)),
	})
	if !r.OK || r.Console != `["#1","#2"]` {
		t.Fatalf("result = %+v, want a as #1 and b as #2", r)
	}
	for id, tool := range map[string]string{"#1": "a", "#2": "b"} {
		if got, ok := seen.Load(id); !ok || got != tool {
			t.Fatalf("operation %s ran %v, want %s", id, got, tool)
		}
	}
	var ops []string
	for _, o := range r.Ops {
		ops = append(ops, fmt.Sprintf("%d:%s", o.Ordinal, o.Target))
	}
	if want := []string{"1:a", "2:b"}; !slices.Equal(ops, want) {
		t.Fatalf("ops = %q, want %q", ops, want)
	}
}

func TestExecuteReleasesSettledArguments(t *testing.T) {
	if raceEnabled {
		t.Skip("moves 200 MiB through instrumented QuickJS; covered by the non-race run")
	}
	const calls, argBytes = 200, 1 << 20
	heapInUse := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapInuse)
	}
	// The last call measures the heap while the run still holds every
	// earlier settled op.
	var lastCallHeap int64
	n := 0
	echo := core.NewTool("echo", "Returns a constant.", func(context.Context, json.RawMessage) (string, error) {
		n++
		if n == calls {
			lastCallHeap = heapInUse()
		}
		return `1`, nil
	})
	before := heapInUse()
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: fmt.Sprintf(`for (let i = 0; i < %d; i++) await tools.echo({s: "x".repeat(%d) + i});
return "done";`, calls, argBytes), Limits: codeexec.RuntimeLimits{MaxConcurrent: 1}},
		Bindings: toolBindings(t, echo),
	})
	if !r.OK || len(r.Ops) != calls {
		t.Fatalf("result OK=%v error=%q ops=%d, want %d settled ops", r.OK, r.Error, len(r.Ops), calls)
	}
	if growth := lastCallHeap - before; growth >= 64<<20 {
		t.Fatalf("heap in use grew by %d MiB over %d sequential 1 MiB calls; settled args are retained", growth>>20, calls)
	}
}

func TestExecuteHidesOrdinalReservationHooks(t *testing.T) {
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `return [typeof __ordinal, typeof __callReserved, typeof __unreserve, typeof __reserveOrdinal, typeof __callHost];`},
	})
	if !r.OK || r.Console != `["undefined","undefined","undefined","undefined","undefined"]` {
		t.Fatalf("result = %+v, want every reservation hook hidden from the script", r)
	}
}

func TestExecuteOutstandingReservationsCountTowardPending(t *testing.T) {
	var seen sync.Map
	// Each level's argument serialization makes the next level's call, so
	// every level holds a reservation while the deeper ones are made.
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `const calls = [];
const nest = (depth) => ({toJSON() { if (depth > 1) calls.push(tools.a(nest(depth - 1))); return {}; }});
calls.push(tools.a(nest(5)));
const rs = await Promise.allSettled(calls);
return rs.map((x) => x.status === "fulfilled" ? x.value : x.reason.message).reverse();`, Limits: codeexec.RuntimeLimits{MaxPending: 2}},
		Bindings: toolBindings(t, opIDTool("a", &seen)),
	})
	want := `["#1","#2","too many tool calls pending (limit 2)","too many tool calls pending (limit 2)","too many tool calls pending (limit 2)"]`
	if !r.OK || r.Console != want {
		t.Fatalf("result = %+v, want console %s", r, want)
	}
}
