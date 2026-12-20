package codeexec_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// Ways the agents.* surface could fail, each covered below:
//   - agents present without its bindings, or the raw host bindings left
//     reachable from scripts;
//   - a handle that is not frozen, or whose id is not the host's;
//   - result() resolving a child failure instead of rejecting it, or losing
//     the child's ID and code;
//   - a script ending with a handle neither awaited nor cancelled, by
//     return, agent.complete or exit, and succeeding;
//   - a handle observed by result() or cancel() still counted as pending;
//   - a host rejection (not a child outcome) counted as observing the child;
//   - agent bindings accepted in ToolMode or as an incomplete set;
//   - spawn, result or cancel interrupted by a restart and not retried, or
//     retried under another operation ID;
//   - a replayed Promise.race over two children picking a different winner.

// fakeAgents is a host for agents.*: spawn names each child after its
// operation ID, result answers from outcomes, and every call is recorded.
type fakeAgents struct {
	mu       sync.Mutex
	outcomes map[string]string // child id -> result value JSON
	gates    map[string]chan struct{}
	calls    []string
	// ordered, when set, makes each call return only once every lower
	// ordinal of the script has an outcome in this journal, so outcomes
	// that arrive together are journaled in ordinal order.
	ordered journal.Journal
}

// awaitOrder blocks until every lower ordinal of ctx's op has an outcome
// in f.ordered.
func (f *fakeAgents) awaitOrder(ctx context.Context) error {
	if f.ordered == nil {
		return nil
	}
	op := codeexec.OperationID(ctx)
	n, _ := strconv.Atoi(op[strings.LastIndexByte(op, '#')+1:])
	for {
		recs, err := f.ordered.Range(ctx, testStream, 0, 0)
		if err != nil {
			return err
		}
		open := map[int]bool{}
		for _, r := range recs {
			for _, e := range r.Events {
				o, _ := strconv.Atoi(e.OperationID[strings.LastIndexByte(e.OperationID, '#')+1:])
				switch e.Kind {
				case codeexec.KindOpStarted:
					open[o] = true
				case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
					delete(open, o)
				}
			}
		}
		lower := false
		for o := range open {
			lower = lower || o < n
		}
		if !lower {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func newFakeAgents() *fakeAgents {
	return &fakeAgents{outcomes: map[string]string{}, gates: map[string]chan struct{}{}}
}

// childID is the ID fakeAgents gives the child of spawn op ordinal n.
func childID(n int) string { return fmt.Sprintf("c-%d", n) }

func (f *fakeAgents) record(kind string, ctx context.Context, args json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, kind+" "+codeexec.OperationID(ctx)+" "+string(args))
}

func (f *fakeAgents) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// gate makes result() of child id wait until release(id).
func (f *fakeAgents) gate(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gates[id] = make(chan struct{})
}

func (f *fakeAgents) release(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.gates[id])
}

func (f *fakeAgents) bindings() []codeexec.Binding {
	return codeexec.AgentBindings(
		func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
			f.record("spawn", ctx, args)
			if err := f.awaitOrder(ctx); err != nil {
				return codeexec.Outcome{}, err
			}
			op := codeexec.OperationID(ctx)
			n := op[strings.LastIndexByte(op, '#')+1:]
			return codeexec.Outcome{Value: json.RawMessage(`{"id":"c-` + n + `"}`)}, nil
		},
		func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
			f.record("result", ctx, args)
			if err := f.awaitOrder(ctx); err != nil {
				return codeexec.Outcome{}, err
			}
			var a struct{ ID string }
			if err := json.Unmarshal(args, &a); err != nil {
				return codeexec.Outcome{}, err
			}
			f.mu.Lock()
			gate, out := f.gates[a.ID], f.outcomes[a.ID]
			f.mu.Unlock()
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return codeexec.Outcome{}, ctx.Err()
				}
			}
			if out == "" {
				return codeexec.Outcome{}, &codeexec.BindingError{Code: "NEEDS_RECONCILIATION", Message: "child " + a.ID + " was lost"}
			}
			return codeexec.Outcome{Value: json.RawMessage(out)}, nil
		},
		func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
			f.record("cancel", ctx, args)
			if err := f.awaitOrder(ctx); err != nil {
				return codeexec.Outcome{}, err
			}
			return codeexec.Outcome{Value: json.RawMessage(`null`)}, nil
		},
	)
}

// envelope is a result value delivering output for child id.
func envelope(id, output string) string {
	return `{"result":{"output":` + output + `,"artifacts":{},"metadata":{"executionId":"` + id + `"}}}`
}

// childFailure is a result value reporting that child id failed.
func childFailure(id, code, childCode string) string {
	return `{"error":{"code":"` + code + `","message":"child failed","childId":"` + id + `","childCode":"` + childCode + `"}}`
}

func TestAgentsAbsentWithoutBindings(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`return [typeof agents, typeof __agents];`))
	if !r.OK || string(r.Return) != `["undefined","undefined"]` {
		t.Fatalf("result = %+v", r)
	}
}

func TestAgentsDispatchFanOut(t *testing.T) {
	f := newFakeAgents()
	f.outcomes[childID(1)] = envelope(childID(1), `{"n":1}`)
	f.outcomes[childID(2)] = envelope(childID(2), `{"n":2}`)
	// Both spawns return at once; settling in ordinal order fixes which
	// result() gets which ordinal.
	j := journal.NewMemory()
	f.ordered = j
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, `
const hidden = [typeof __agents, Object.isFrozen(agents)];
const [a, b] = await Promise.all([
  agents.dispatch({task: "one", tools: []}),
  agents.dispatch({task: "two", context: {k: 1}}),
]);
return agent.complete({hidden, outputs: [a.output, b.output], ids: [a.metadata.executionId, b.metadata.executionId]});`,
		stepClock(), f.bindings()...))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"hidden":["undefined",true],"outputs":[{"n":1},{"n":2}],"ids":["c-1","c-2"]}`
	if !r.OK || string(r.Completion) != want {
		t.Fatalf("result = %+v", r)
	}
	var kinds []string
	for _, o := range r.Ops {
		kinds = append(kinds, o.Kind)
	}
	if want := []string{codeexec.KindAgentSpawn, codeexec.KindAgentSpawn, codeexec.KindAgentResult, codeexec.KindAgentResult}; !slices.Equal(kinds, want) {
		t.Fatalf("op kinds = %q, want %q", kinds, want)
	}
	checkAgentGolden(t, "agents_dispatch_fan_out", r)
}

func TestAgentsHandle(t *testing.T) {
	f := newFakeAgents()
	f.outcomes[childID(1)] = envelope(childID(1), `"done"`)
	r := execute(t, executeContext(t), agentScript(`
const h = await agents.spawn({task: "t"});
try { h.id = "c-forged"; } catch {}
const first = await h.result();
const again = await h.result();
return [h.id, Object.isFrozen(h), first.output, again.output];`,
		f.bindings()...))
	if !r.OK || string(r.Return) != `["c-1",true,"done","done"]` {
		t.Fatalf("result = %+v", r)
	}
}

func TestAgentsChildFailureRejects(t *testing.T) {
	f := newFakeAgents()
	f.outcomes[childID(1)] = childFailure(childID(1), "CHILD_FAILED", "OUTPUT_VALIDATION_FAILED")
	r := execute(t, executeContext(t), agentScript(`
try { await agents.dispatch({task: "t"}); return "resolved"; }
catch (e) { return [e instanceof Error, e.code, e.childId, e.childCode, e.message]; }`,
		f.bindings()...))
	if !r.OK || string(r.Return) != `[true,"CHILD_FAILED","c-1","OUTPUT_VALIDATION_FAILED","child failed"]` {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "agents_child_failure", r)
}

func TestAgentsChildrenPendingAtEnd(t *testing.T) {
	cases := []struct{ name, source string }{
		{"return", `await agents.spawn({task: "t"}); return 1;`},
		{"complete", `await agents.spawn({task: "t"}); return agent.complete(1);`},
		{"exit", `await agents.spawn({task: "t"}); agent.complete(1); exit();`},
		{"caught exit", `await agents.spawn({task: "t"}); try { exit(); } catch {} return 1;`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := execute(t, executeContext(t), agentScript(tc.source, newFakeAgents().bindings()...))
			if r.OK || r.Completion != nil || r.Error != "Error: CHILDREN_PENDING: children not awaited or cancelled: c-1" {
				t.Fatalf("result = %+v", r)
			}
			if tc.name == "complete" {
				checkAgentGolden(t, "agents_children_pending", r)
			}
		})
	}
}

func TestAgentsCancelObserves(t *testing.T) {
	f := newFakeAgents()
	r := execute(t, executeContext(t), agentScript(`
const h = await agents.spawn({task: "t"});
await h.cancel("enough");
return agent.complete(h.id);`, f.bindings()...))
	if !r.OK || string(r.Completion) != `"c-1"` {
		t.Fatalf("result = %+v", r)
	}
	if got := f.list(); len(got) != 2 || got[1] != `cancel #2 {"id":"c-1","reason":"enough"}` {
		t.Fatalf("calls = %q", got)
	}
}

// A host rejection says nothing about the child, so the handle stays
// pending.
func TestAgentsHostRejectionLeavesHandlePending(t *testing.T) {
	r := execute(t, executeContext(t), agentScript(`
const h = await agents.spawn({task: "t"});
try { await h.result(); } catch (e) { text(e.code); }
return 1;`, newFakeAgents().bindings()...))
	if r.OK || r.Console != "NEEDS_RECONCILIATION" || !strings.Contains(r.Error, "CHILDREN_PENDING") {
		t.Fatalf("result = %+v", r)
	}
}

// A race loser's result() is still running when the script ends: it is
// abandoned as read-only, and its handle fails the script.
func TestAgentsRaceLoserPending(t *testing.T) {
	f := newFakeAgents()
	f.outcomes[childID(1)] = envelope(childID(1), `"slow"`)
	f.outcomes[childID(2)] = envelope(childID(2), `"fast"`)
	f.gate(childID(1))
	defer f.release(childID(1))
	r := execute(t, executeContext(t), agentScript(`
const a = await agents.spawn({task: "slow"});
const b = await agents.spawn({task: "fast"});
const w = await Promise.race([a.result(), b.result()]);
return w.output;`, f.bindings()...))
	if r.OK || !strings.HasSuffix(r.Error, "c-1") || len(r.PendingAtEnd) != 0 {
		t.Fatalf("result = %+v", r)
	}
	checkAgentGolden(t, "agents_race_loser_pending", r)
}

func TestAgentBindingsValidation(t *testing.T) {
	all := newFakeAgents().bindings()
	cases := []struct {
		name string
		s    codeexec.Script
	}{
		{"tool mode", codeexec.Script{Manifest: codeexec.Manifest{Source: `return 1`}, Mode: codeexec.ToolMode, Bindings: all}},
		{"incomplete", agentScript(`return 1`, all[:2]...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := codeexec.Execute(executeContext(t), tc.s); err == nil {
				t.Fatal("Execute accepted the bindings")
			}
		})
	}
}

// A restart while spawn and result are both in flight retries both under
// their original operation IDs; neither is interrupted.
func TestAgentsRecoveryRetries(t *testing.T) {
	const source = `
const a = await agents.spawn({task: "a"});
return agent.complete((await a.result()).output);`
	live := newFakeAgents()
	live.outcomes[childID(1)] = envelope(childID(1), `"out"`)
	stream := liveStream(t, source, live.bindings()...)

	for _, cut := range []int{1, 3} { // spawn started; result started
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			f := newFakeAgents()
			f.outcomes[childID(1)] = envelope(childID(1), `"out"`)
			j := seeded(t, stream[:cut])
			r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), f.bindings()...))
			if err != nil || !r.OK || string(r.Completion) != `"out"` {
				t.Fatalf("result = %+v, %v", r, err)
			}
			calls := f.list()
			wantFirst := "spawn case-42.coord/t3#1"
			if cut == 3 {
				wantFirst = "result case-42.coord/t3#2"
			}
			if len(calls) == 0 || !strings.HasPrefix(calls[0], wantFirst) {
				t.Fatalf("calls = %q, want first %q", calls, wantFirst)
			}
			if got := startedAttempts(t, streamOf(t, j)); !slices.Contains(got, 2) {
				t.Fatalf("attempts = %v, want a retry", got)
			}
		})
	}
}

// A Promise.race whose winner was journaled replays with the same winner,
// even when the loser would now finish first, and nothing recorded is
// invoked again.
func TestAgentsRaceReplaysWinner(t *testing.T) {
	const source = `
const a = await agents.spawn({task: "a"});
const b = await agents.spawn({task: "b"});
const w = await Promise.race([a.result(), b.result()]);
text(w.output);
await Promise.allSettled([a.cancel(), b.cancel()]);
return agent.complete(w.output);`
	live := newFakeAgents()
	live.outcomes[childID(1)] = envelope(childID(1), `"a"`)
	live.outcomes[childID(2)] = envelope(childID(2), `"b"`)
	live.gate(childID(1))
	j := newTestJournal()
	done := make(chan codeexec.Result, 1)
	go func() {
		r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, stepClock(), live.bindings()...))
		if err != nil {
			t.Errorf("live run: %v", err)
		}
		done <- r
	}()
	liveResult := <-done
	live.release(childID(1))
	if !liveResult.OK || string(liveResult.Completion) != `"b"` {
		t.Fatalf("live result = %+v", liveResult)
	}
	records := j.records(t)
	// Cut after the record that delivered b's result.
	cut := -1
	for i, rec := range records {
		for _, e := range rec.Events {
			if e.Kind == codeexec.KindOpSettled && e.OperationID == testExecID+"#4" {
				cut = i + 1
			}
		}
	}
	if cut < 0 {
		t.Fatal("no settled event for b's result")
	}
	f := newFakeAgents()
	f.outcomes[childID(1)] = envelope(childID(1), `"a"`)
	f.outcomes[childID(2)] = envelope(childID(2), `"b"`)
	replayed := seeded(t, records[:cut])
	f.ordered = replayed
	r, err := codeexec.Execute(executeContext(t), manifestScript(replayed, source, clockFrom(replayClockStart), f.bindings()...))
	if err != nil || !r.OK || string(r.Completion) != `"b"` || r.Console != "b" {
		t.Fatalf("replayed result = %+v, %v", r, err)
	}
	for _, c := range f.list() {
		if strings.HasPrefix(c, "spawn") || strings.Contains(c, "#4 ") {
			t.Fatalf("replay invoked a recorded op: %q", c)
		}
	}
	checkJSONGolden(t, "recovery", "agents_race_winner", streamGolden{Records: streamOf(t, replayed), Result: r})
}

func TestAgentsDescription(t *testing.T) {
	d, err := codeexec.Description(nil, codeexec.Options{Name: "codemode", Agents: &codeexec.AgentsOptions{MaxDepthRemaining: 2, MaxActivePerParent: 4}}, codeexec.AgentMode)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"declare const agents", "spawn<T = unknown>(request: AgentDispatchRequest): Promise<AgentHandle<T>>", "CHILDREN_PENDING", "up to 2 levels below you", "4 active children"} {
		if !strings.Contains(d, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	plain, err := codeexec.Description(nil, codeexec.Options{Name: "codemode"}, codeexec.AgentMode)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "agents") {
		t.Error("description without Agents mentions agents")
	}
	checkJSONGolden(t, "agentmode", "agents_description", d)
}
