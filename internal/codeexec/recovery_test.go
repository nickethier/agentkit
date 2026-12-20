package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
)

// interruptedMessage is the e.message of an op interrupted by a restart.
const interruptedMessage = "interrupted by a restart; it may have partially run"

// liveStream runs a fresh journaled script whose bindings all return at
// once and returns its code stream.
func liveStream(t *testing.T, source string, bindings ...codeexec.Binding) []journal.Record {
	t.Helper()
	j := newTestJournal()
	if _, err := codeexec.Execute(executeContext(t), manifestScript(j, source, stepClock(), bindings...)); err != nil {
		t.Fatalf("live run: %v", err)
	}
	return j.records(t)
}

// decisions counts a decider's invocations and the operation IDs they saw.
type decisions struct {
	mu  sync.Mutex
	ids []string
}

func (d *decisions) decider() core.Decider {
	return deciderFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		d.mu.Lock()
		d.ids = append(d.ids, codeexec.OperationID(ctx))
		d.mu.Unlock()
		return noulResult(in), nil
	})
}

func (d *decisions) list() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.ids)
}

// tightLedger admits nothing: its quota is below one classify reservation.
func tightLedger() *ledger {
	return &ledger{tree: budget.NewTree(budget.Limits{TokenQuota: 5}), finished: map[int]int{}}
}

// startedAttempts returns the attempt of every started event in records.
func startedAttempts(t *testing.T, records []journal.Record) []int {
	t.Helper()
	var out []int
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind == codeexec.KindOpStarted {
				out = append(out, payloadOf[codeexec.OpStarted](t, e).Attempt)
			}
		}
	}
	return out
}

// TestRecoveryExternalInterrupted resumes a stream whose tool call was
// pending when the process stopped: the tool is not invoked again, and the
// script observes OPERATION_INTERRUPTED from a recovery record.
func TestRecoveryExternalInterrupted(t *testing.T) {
	const source = `try {
  await tools.a({});
  return agent.complete("ran");
} catch (e) {
  return agent.complete({code: e.code, message: e.message});
}`
	live := liveStream(t, source, immediateTool("a"))
	var iv invocations
	j := seeded(t, live[:1])
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), recorded(immediateTool("a"), "a", &iv)))
	if err != nil || !r.OK {
		t.Fatalf("result = %+v, %v", r, err)
	}
	want, err := json.Marshal(map[string]string{"code": "OPERATION_INTERRUPTED", "message": interruptedMessage})
	if err != nil {
		t.Fatal(err)
	}
	if string(r.Completion) != string(want) {
		t.Fatalf("completion = %s, want %s", r.Completion, want)
	}
	if got := iv.list(); len(got) != 0 {
		t.Fatalf("invoked %q", got)
	}
	stream := streamOf(t, j)
	wantKinds := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1"},
		{"code.recovery.v1 ", "code.op.settled.v1 case-42.coord/t3#1"},
		{"code.completed.v1 "},
	}
	if got := eventKinds(stream); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("stream = %q, want %q", got, wantKinds)
	}
	if rec := payloadOf[codeexec.Recovery](t, stream[1].Events[0]); !slices.Equal(rec.Ops, []int{1}) {
		t.Fatalf("recovery ops = %v", rec.Ops)
	}
	checkJSONGolden(t, "recovery", "external_interrupted", streamGolden{Records: stream, Result: r})
}

// TestRecoveryClassifyRetried resumes a stream whose classify call was
// pending: the recovery record starts attempt 2, and the decider runs once
// under the original operation ID.
func TestRecoveryClassifyRetried(t *testing.T) {
	const source = noulQuestion + `const r = await classify(q); return agent.complete(r.model);`
	var liveCalls decisions
	live := liveStream(t, source, codeexec.ClassifyBinding(liveCalls.decider(), nil))
	var calls decisions
	j := seeded(t, live[:1])
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(calls.decider(), nil)))
	if err != nil || !r.OK || string(r.Completion) != `"test-model"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if got := calls.list(); !slices.Equal(got, liveCalls.list()) || len(got) != 1 {
		t.Fatalf("decider calls = %q, live %q", got, liveCalls.list())
	}
	stream := streamOf(t, j)
	wantKinds := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1"},
		{"code.recovery.v1 ", "code.op.started.v1 case-42.coord/t3#1"},
		{"code.op.settled.v1 case-42.coord/t3#1"},
		{"code.completed.v1 "},
	}
	if got := eventKinds(stream); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("stream = %q, want %q", got, wantKinds)
	}
	if got := startedAttempts(t, stream); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("attempts = %v, want [1 2]", got)
	}
	checkJSONGolden(t, "recovery", "classify_retried", streamGolden{Records: stream, Result: r})
}

// TestRecoveryRetryCrashRetry crashes after the recovery record that
// retries a classify call, before the retry runs: the next run replays that
// recovery record and writes another with attempt 3, and a stream holding
// both replays without invoking anything.
func TestRecoveryRetryCrashRetry(t *testing.T) {
	const source = noulQuestion + `const r = await classify(q); return agent.complete(r.model);`
	var liveCalls decisions
	live := liveStream(t, source, codeexec.ClassifyBinding(liveCalls.decider(), nil))

	inner := seeded(t, live[:1])
	var crashedCalls decisions
	crashing := &journaltest.Crashing{Inner: inner, At: 1}
	_, err := codeexec.Execute(executeContext(t), manifestScript(crashing, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(crashedCalls.decider(), nil)))
	if !errors.Is(err, journaltest.ErrCrashed) {
		t.Fatalf("crashed run err = %v, want %v", err, journaltest.ErrCrashed)
	}
	if got := crashedCalls.list(); len(got) != 0 {
		t.Fatalf("crashed run invoked the decider %q before its recovery record was acknowledged", got)
	}
	if got := startedAttempts(t, streamOf(t, inner)); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("attempts after the crash = %v, want [1 2]", got)
	}

	var calls decisions
	r, err := codeexec.Execute(executeContext(t), manifestScript(inner, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(calls.decider(), nil)))
	if err != nil || !r.OK || string(r.Completion) != `"test-model"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if got := calls.list(); !slices.Equal(got, []string{testExecID + "#1"}) {
		t.Fatalf("decider calls = %q", got)
	}
	stream := streamOf(t, inner)
	wantKinds := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1"},
		{"code.recovery.v1 ", "code.op.started.v1 case-42.coord/t3#1"},
		{"code.recovery.v1 ", "code.op.started.v1 case-42.coord/t3#1"},
		{"code.op.settled.v1 case-42.coord/t3#1"},
		{"code.completed.v1 "},
	}
	if got := eventKinds(stream); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("stream = %q, want %q", got, wantKinds)
	}
	if got := startedAttempts(t, stream); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("attempts = %v, want [1 2 3]", got)
	}
	checkJSONGolden(t, "recovery", "retry_crash_retry", streamGolden{Records: stream, Result: r})

	// Without code.completed the stream replays both recovery records and
	// the settlement, then completes the same way.
	var replayCalls decisions
	j := seeded(t, stream[:len(stream)-1])
	again, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(replayCalls.decider(), nil)))
	if err != nil || !reflect.DeepEqual(again, r) {
		t.Fatalf("replay = %+v, %v; want %+v", again, err, r)
	}
	if got := replayCalls.list(); len(got) != 0 {
		t.Fatalf("replay invoked the decider %q", got)
	}
	if got := eventKinds(streamOf(t, j)); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("replayed stream = %q, want %q", got, wantKinds)
	}
}

// TestRecoveryReadmissionDenied resumes a pending classify call under a
// quota that no longer admits it: the retry settles BUDGET_EXCEEDED,
// charging the interrupted attempt its reservation, and the decider is not
// invoked.
func TestRecoveryReadmissionDenied(t *testing.T) {
	const source = noulQuestion + `try {
  await classify(q);
  return agent.complete("ran");
} catch (e) {
  return agent.complete(e.code);
}`
	var liveCalls decisions
	liveLedger := newLedger()
	live := liveStream(t, source, codeexec.ClassifyBinding(liveCalls.decider(), liveLedger.admit))
	var calls decisions
	tight := tightLedger()
	j := seeded(t, live[:1])
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(calls.decider(), tight.admit)))
	if err != nil || !r.OK || string(r.Completion) != `"BUDGET_EXCEEDED"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if got := calls.list(); len(got) != 0 {
		t.Fatalf("decider invoked %q", got)
	}
	stream := streamOf(t, j)
	wantKinds := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1"},
		{"code.recovery.v1 ", "code.op.settled.v1 case-42.coord/t3#1"},
		{"code.completed.v1 "},
	}
	if got := eventKinds(stream); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("stream = %q, want %q", got, wantKinds)
	}
	settled := payloadOf[codeexec.OpSettled](t, stream[1].Events[1])
	if settled.OK || settled.Error == nil || settled.Error.Code != "BUDGET_EXCEEDED" || settled.Charge == nil || *settled.Charge != 10 {
		t.Fatalf("settled = %+v, want BUDGET_EXCEEDED charging the reservation 10", settled)
	}
	checkJSONGolden(t, "recovery", "readmission_denied", streamGolden{Records: stream, Result: r})
}

// TestRecoveryReadmissionRefusalIsBudgetExceeded resumes a pending classify
// call whose re-admission fails with an error that is not a budget error:
// the retry still settles BUDGET_EXCEEDED, keeping the refusal's message.
func TestRecoveryReadmissionRefusalIsBudgetExceeded(t *testing.T) {
	const source = noulQuestion + `try {
  await classify(q);
  return agent.complete("ran");
} catch (e) {
  return agent.complete([e.code, e.message]);
}`
	var liveCalls decisions
	live := liveStream(t, source, codeexec.ClassifyBinding(liveCalls.decider(), newLedger().admit))
	refuse := func(context.Context, core.DecisionInput) (codeexec.Admission, error) {
		return codeexec.Admission{}, &codeexec.BindingError{Code: "LEDGER_OFFLINE", Message: "ledger offline"}
	}
	var calls decisions
	j := seeded(t, live[:1])
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), codeexec.ClassifyBinding(calls.decider(), refuse)))
	if err != nil || !r.OK || string(r.Completion) != `["BUDGET_EXCEEDED","ledger offline"]` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if got := calls.list(); len(got) != 0 {
		t.Fatalf("decider invoked %q", got)
	}
}

// TestRecoveryTerminalFrontier resumes streams that stopped after the
// script ended, with and without the first terminal record: the pending
// classify call is abandoned, not retried, the pending tool call is
// reported interrupted in PendingAtEnd, and the recovery record completes
// the stream.
func TestRecoveryTerminalFrontier(t *testing.T) {
	const source = noulQuestion + `classify(q);
tools.b({});
await tools.c({});
return agent.complete(1);`
	var records []journal.Record
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		done := start(manifestScript(j, source, stepClock(),
			gatedTool(&g, "b", false), gatedTool(&g, "c", false), codeexec.ClassifyBinding(gatedDecider(&g), nil)))
		synctest.Wait()
		g.release("c", "b")
		if out := <-done; out.err != nil {
			t.Fatalf("live = %+v", out)
		}
		records = j.records(t)
	})
	wantLive := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2", "code.op.started.v1 case-42.coord/t3#3"},
		{"code.op.settled.v1 case-42.coord/t3#3"},
		{"code.op.abandoned.v1 case-42.coord/t3#1"},
		{"code.op.settled.v1 case-42.coord/t3#2", "code.completed.v1 "},
	}
	if got := eventKinds(records); !reflect.DeepEqual(got, wantLive) {
		t.Fatalf("live stream = %q, want %q", got, wantLive)
	}
	cases := []struct {
		name     string
		prefix   int
		recovery [][]string
		ops      []int
	}{
		{"without first terminal record", 2, [][]string{{
			"code.recovery.v1 ", "code.op.abandoned.v1 case-42.coord/t3#1", "code.op.settled.v1 case-42.coord/t3#2", "code.completed.v1 ",
		}}, []int{1, 2}},
		{"with first terminal record", 3, [][]string{{
			"code.recovery.v1 ", "code.op.settled.v1 case-42.coord/t3#2", "code.completed.v1 ",
		}}, []int{2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var iv invocations
			var calls decisions
			j := seeded(t, records[:tc.prefix])
			r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart),
				recorded(immediateTool("b"), "b", &iv), recorded(immediateTool("c"), "c", &iv), codeexec.ClassifyBinding(calls.decider(), nil)))
			if err != nil {
				t.Fatal(err)
			}
			if got := iv.list(); len(got) != 0 {
				t.Fatalf("invoked %q", got)
			}
			if got := calls.list(); len(got) != 0 {
				t.Fatalf("classify retried: %q", got)
			}
			if r.OK || len(r.PendingAtEnd) != 1 {
				t.Fatalf("result = %+v, want a failure with b pending at end", r)
			}
			if p := r.PendingAtEnd[0]; p.Target != "b" || p.Status != "settled_error" || p.ErrorCode != "OPERATION_INTERRUPTED" {
				t.Fatalf("pending at end = %+v, want b interrupted", p)
			}
			if r.Ops[0].Status != "abandoned" {
				t.Fatalf("classify = %+v, want abandoned", r.Ops[0])
			}
			stream := streamOf(t, j)
			want := append(eventKinds(records[:tc.prefix]), tc.recovery...)
			if got := eventKinds(stream); !reflect.DeepEqual(got, want) {
				t.Fatalf("stream = %q, want %q", got, want)
			}
			if rec := payloadOf[codeexec.Recovery](t, stream[tc.prefix].Events[0]); !slices.Equal(rec.Ops, tc.ops) {
				t.Fatalf("recovery ops = %v, want %v", rec.Ops, tc.ops)
			}
			if a := payloadOf[codeexec.OpAbandoned](t, stream[len(stream)-1].Events[1]); tc.prefix == 2 && a.Reason != codeexec.AbandonScriptEnded {
				t.Fatalf("classify abandoned as %q, want %q", a.Reason, codeexec.AbandonScriptEnded)
			}
			checkJSONGolden(t, "recovery", fmt.Sprintf("terminal_prefix_%d", tc.prefix), streamGolden{Records: stream, Result: r})
		})
	}
}

// TestRecoveryReplayDivergence edits recovery records into ones the
// frontier rules do not produce; each is refused at the edited record.
func TestRecoveryReplayDivergence(t *testing.T) {
	const toolSource = `try { await tools.a({}); return agent.complete("ran"); } catch (e) { return agent.complete(e.code); }`
	const classifySource = noulQuestion + `const r = await classify(q); return agent.complete(r.model);`
	resumed := func(source string, prefix int, bindings ...codeexec.Binding) []journal.Record {
		live := liveStream(t, source, bindings...)
		j := seeded(t, live[:prefix])
		if _, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), bindings...)); err != nil {
			t.Fatal(err)
		}
		return streamOf(t, j)
	}
	tool := resumed(toolSource, 1, immediateTool("a"))
	classify := resumed(classifySource, 1, codeexec.ClassifyBinding(deciderFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return noulResult(in), nil
	}), nil))
	var refusedCalls decisions
	refusedLive := liveStream(t, classifySource, codeexec.ClassifyBinding(refusedCalls.decider(), newLedger().admit))
	refusedJ := seeded(t, refusedLive[:1])
	if _, err := codeexec.Execute(executeContext(t), manifestScript(refusedJ, classifySource, clockFrom(replayClockStart),
		codeexec.ClassifyBinding(refusedCalls.decider(), tightLedger().admit))); err != nil {
		t.Fatal(err)
	}
	refused := streamOf(t, refusedJ)
	if got := payloadOf[codeexec.OpSettled](t, refused[1].Events[1]); got.Error == nil || got.Error.Code != "BUDGET_EXCEEDED" {
		t.Fatalf("refused re-admission = %+v", got)
	}
	cases := []struct {
		name   string
		source string
		base   []journal.Record
		edit   func(r []journal.Record) []journal.Record
		record uint64
	}{
		{"interrupted op settled ok", toolSource, tool, func(r []journal.Record) []journal.Record {
			r[1].Events[1] = edited(t, r[1].Events[1], func(p map[string]any) {
				p["ok"] = true
				delete(p, "error")
			})
			return r[:2]
		}, 2},
		{"interrupted tool retried", toolSource, tool, func(r []journal.Record) []journal.Record {
			r[1].Events[1] = r[0].Events[0]
			return r[:2]
		}, 2},
		{"recovery of other ops", toolSource, tool, func(r []journal.Record) []journal.Record {
			r[1].Events[0] = edited(t, r[1].Events[0], func(p map[string]any) { p["ops"] = []int{2} })
			return r[:2]
		}, 2},
		{"retry attempt not raised", classifySource, classify, func(r []journal.Record) []journal.Record {
			r[1].Events[1] = edited(t, r[1].Events[1], func(p map[string]any) { p["attempt"] = 1 })
			return r[:2]
		}, 2},
		{"recovery with nothing pending", classifySource, classify, func(r []journal.Record) []journal.Record {
			return append(r[:3], r[1])
		}, 4},
		{"refused re-admission with another code", classifySource, refused, func(r []journal.Record) []journal.Record {
			r[1].Events[1] = edited(t, r[1].Events[1], func(p map[string]any) {
				p["error"] = map[string]any{"code": "SOMETHING_ELSE", "message": "nope"}
			})
			return r[:2]
		}, 2},
		{"refused re-admission without an error", classifySource, refused, func(r []journal.Record) []journal.Record {
			r[1].Events[1] = edited(t, r[1].Events[1], func(p map[string]any) { p["error"] = nil })
			return r[:2]
		}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var iv invocations
			bindings := []codeexec.Binding{recorded(immediateTool("a"), "a", &iv)}
			if tc.source == classifySource {
				var calls decisions
				bindings = []codeexec.Binding{codeexec.ClassifyBinding(calls.decider(), nil)}
				defer func() {
					if got := calls.list(); len(got) != 0 {
						t.Errorf("decider invoked %q", got)
					}
				}()
			}
			j := seeded(t, tc.edit(cloneRecords(tc.base)))
			_, err := codeexec.Execute(executeContext(t), manifestScript(j, tc.source, clockFrom(replayClockStart), bindings...))
			var re *codeexec.ReplayError
			if !errors.As(err, &re) || re.Code != codeexec.ReplayDiverged || re.Record != tc.record || re.Detail == "" {
				t.Fatalf("err = %v, want %s at record %d", err, codeexec.ReplayDiverged, tc.record)
			}
			if got := iv.list(); len(got) != 0 {
				t.Fatalf("invoked %q", got)
			}
		})
	}
}
