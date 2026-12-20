package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// opTool is a catalog tool that records the operation ID of every call and
// returns it.
type opTool struct {
	mu  sync.Mutex
	ops []string
}

func (o *opTool) tool(name string, effects core.ToolEffects) core.Tool {
	t := core.NewTool(name, "Effects test tool "+name+".", func(ctx context.Context, _ struct{}) (string, error) {
		op := codeexec.OperationID(ctx)
		o.mu.Lock()
		o.ops = append(o.ops, op)
		o.mu.Unlock()
		b, err := json.Marshal(map[string]string{"op": op})
		return string(b), err
	})
	if effects == (core.ToolEffects{}) {
		return t
	}
	return core.WithEffects(t, effects)
}

func (o *opTool) calls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.ops)
}

// catalogBindings binds tools through a catalog, as a harness does.
func catalogBindings(t *testing.T, tools ...core.Tool) []codeexec.Binding {
	t.Helper()
	cat, err := catalog.New([]catalog.Group{{Name: "fx", Description: "Effects test tools.", Tools: tools}})
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := codeexec.ToolBindings(cat.Tools())
	if err != nil {
		t.Fatal(err)
	}
	return bindings
}

// TestRecoveryToolEffects resumes a stream whose tool call was pending when
// the process stopped. A tool that declares itself read-only or idempotent,
// through the catalog, is invoked again as attempt 2 under the operation ID
// of the interrupted attempt. An undeclared tool is never run again and
// rejects OPERATION_INTERRUPTED.
func TestRecoveryToolEffects(t *testing.T) {
	const source = `try {
  return agent.complete(await tools.a({}));
} catch (e) {
  return agent.complete({code: e.code});
}`
	interrupted := `{"code":"OPERATION_INTERRUPTED"}`
	retried := `{"op":"` + testExecID + `#1"}`
	cases := []struct {
		name       string
		effects    core.ToolEffects
		completion string
		attempts   []int
	}{
		{"undeclared_interrupted", core.ToolEffects{}, interrupted, []int{1}},
		{"read_only_retried", core.ToolEffects{ReadOnly: true}, retried, []int{1, 2}},
		{"idempotent_retried", core.ToolEffects{Idempotent: true}, retried, []int{1, 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var liveTool opTool
			live := liveStream(t, source, catalogBindings(t, liveTool.tool("a", tc.effects))...)
			if got := payloadOf[codeexec.OpStarted](t, live[0].Events[0]).Effects; got != tc.effects {
				t.Fatalf("journaled effects = %+v, want %+v", got, tc.effects)
			}
			var resumed opTool
			j := seeded(t, live[:1])
			r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), catalogBindings(t, resumed.tool("a", tc.effects))...))
			if err != nil || !r.OK {
				t.Fatalf("result = %+v, %v", r, err)
			}
			if string(r.Completion) != tc.completion {
				t.Fatalf("completion = %s, want %s", r.Completion, tc.completion)
			}
			stream := streamOf(t, j)
			if got := startedAttempts(t, stream); !slices.Equal(got, tc.attempts) {
				t.Fatalf("attempts = %v, want %v", got, tc.attempts)
			}
			want := []string{}
			if len(tc.attempts) > 1 {
				// The retry runs under the interrupted attempt's ID, the
				// idempotency key.
				want = liveTool.calls()
			}
			if got := resumed.calls(); !slices.Equal(got, want) {
				t.Fatalf("resumed invocations = %q, want %q", got, want)
			}
			checkJSONGolden(t, "recovery", "tool_"+tc.name, streamGolden{Records: stream, Result: r})
		})
	}
}

// TestReplayToolEffectsChanged resumes a stream under a tool whose declared
// effects changed since the stream was written. The manifest pins them, so
// the stream is refused as incompatible and nothing runs, whichever way they
// changed.
func TestReplayToolEffectsChanged(t *testing.T) {
	const source = `return agent.complete(await tools.a({}))`
	cases := []struct {
		name          string
		before, after core.ToolEffects
	}{
		{"undeclared_became_read_only", core.ToolEffects{}, core.ToolEffects{ReadOnly: true}},
		{"read_only_became_undeclared", core.ToolEffects{ReadOnly: true}, core.ToolEffects{}},
		{"idempotent_became_read_only", core.ToolEffects{Idempotent: true}, core.ToolEffects{ReadOnly: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var liveTool opTool
			live := liveStream(t, source, catalogBindings(t, liveTool.tool("a", tc.before))...)
			// The resumed run keeps the journaled manifest, as a harness
			// does, and binds the current tools.
			var resumed opTool
			s := manifestScript(seeded(t, live[:1]), source, clockFrom(replayClockStart), catalogBindings(t, liveTool.tool("a", tc.before))...)
			s.Bindings = catalogBindings(t, resumed.tool("a", tc.after))
			_, err := codeexec.Execute(executeContext(t), s)
			var re *codeexec.ReplayError
			if !errors.As(err, &re) || re.Code != codeexec.ReplayIncompatible {
				t.Fatalf("err = %v, want %s", err, codeexec.ReplayIncompatible)
			}
			if got := resumed.calls(); len(got) != 0 {
				t.Fatalf("invoked %q", got)
			}
		})
	}
}

// TestReplayRecordedEffectsDiverge replays a stream whose op.started
// records effects other than the binding's under an unchanged manifest:
// the record is one this build could not have written.
func TestReplayRecordedEffectsDiverge(t *testing.T) {
	const source = `const a = await tools.a({}); return agent.complete(await tools.b({}))`
	var liveTool opTool
	bindings := func(o *opTool) []codeexec.Binding {
		return catalogBindings(t, o.tool("a", core.ToolEffects{}), o.tool("b", core.ToolEffects{}))
	}
	live := liveStream(t, source, bindings(&liveTool)...)
	prefix := cloneRecords(live[:3])
	prefix[0].Events[0] = edited(t, prefix[0].Events[0], func(p map[string]any) {
		p["effects"] = map[string]any{"readOnly": true, "idempotent": false}
	})
	var resumed opTool
	_, err := codeexec.Execute(executeContext(t), manifestScript(seeded(t, prefix), source, clockFrom(replayClockStart), bindings(&resumed)...))
	var re *codeexec.ReplayError
	if !errors.As(err, &re) || re.Code != codeexec.ReplayDiverged || re.Record != 1 {
		t.Fatalf("err = %v, want %s at record 1", err, codeexec.ReplayDiverged)
	}
	if got := resumed.calls(); len(got) != 0 {
		t.Fatalf("invoked %q", got)
	}
}

// TestReadOnlyToolPendingAtEnd ends a script with a read-only tool call
// still running. Like classify, the call is cancelled and abandoned at
// script end, and the script still completes; an undeclared call there fails
// the script (see the end-of-script tests).
func TestReadOnlyToolPendingAtEnd(t *testing.T) {
	const source = `tools.slow({}); await tools.fast({}); return agent.complete("done")`
	var fast opTool
	slow := core.WithEffects(core.NewTool("slow", "Blocks until its context ends.", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}), core.ToolEffects{ReadOnly: true})
	r, err := codeexec.Execute(executeContext(t), manifestScript(newTestJournal(), source, stepClock(), catalogBindings(t, slow, fast.tool("fast", core.ToolEffects{}))...))
	if err != nil || !r.OK || string(r.Completion) != `"done"` || len(r.PendingAtEnd) != 0 {
		t.Fatalf("result = %+v, %v", r, err)
	}
	statuses := []string{}
	for _, o := range r.Ops {
		statuses = append(statuses, o.Status)
	}
	if !reflect.DeepEqual(statuses, []string{"abandoned", "settled_ok"}) {
		t.Fatalf("op statuses = %q, want [abandoned settled_ok]", statuses)
	}
}
