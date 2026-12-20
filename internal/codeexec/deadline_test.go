package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
)

// slowAdmission makes b's admission take d, so a script deadline can pass
// while it runs.
func slowAdmission(b codeexec.Binding, d time.Duration) codeexec.Binding {
	b.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		time.Sleep(d)
		return codeexec.Admission{}, nil
	}
	return b
}

// admissionDeadlineSource queues a and b together, so one dequeue admits
// both.
const admissionDeadlineSource = `await Promise.all([tools.a({}), tools.b({})]);
return agent.complete(1);`

// admissionDeadlineBindings returns a, whose admission outlasts the
// deadline, and b, both recording their invocations.
func admissionDeadlineBindings(iv *invocations) []codeexec.Binding {
	return []codeexec.Binding{
		slowAdmission(recorded(immediateTool("a"), "a", iv), 2*time.Minute),
		recorded(immediateTool("b"), "b", iv),
	}
}

// timedOut requires r to report a deadline expiry.
func timedOut(t *testing.T, r codeexec.Result) {
	t.Helper()
	if r.OK || !strings.Contains(r.Error, "timed out") {
		t.Fatalf("result = %+v, want a deadline expiry", r)
	}
}

// TestDeadlineDuringAdmission lets the script deadline pass while a's
// admission runs. The dequeue still starts both a and b, the record being a
// function of the script's state alone, and the deadline then ends the
// script at the record boundary before either binding is invoked.
func TestDeadlineDuringAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var iv invocations
		j := journal.NewMemory()
		s := manifestScript(j, admissionDeadlineSource, stepClock(), admissionDeadlineBindings(&iv)...)
		s.Manifest.Deadline = time.Now().Add(time.Minute)
		out := <-start(s)
		if out.err != nil {
			t.Fatal(out.err)
		}
		timedOut(t, out.r)
		if got := iv.list(); len(got) != 0 {
			t.Fatalf("invoked %q after the deadline", got)
		}
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
			{"code.op.abandoned.v1 case-42.coord/t3#1", "code.op.abandoned.v1 case-42.coord/t3#2", "code.completed.v1 "},
		}
		if got := eventKinds(streamOf(t, j)); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
	})
}

// TestDeadlineDuringAdmissionResumed crashes after the record whose
// admission outlasted the deadline, before code.completed. Resuming replays
// that record, recovers both starts as interrupted and ends the script as
// a deadline expiry.
func TestDeadlineDuringAdmissionResumed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Minute)
		var crashedCalls invocations
		inner := journal.NewMemory()
		crashing := &journaltest.Crashing{Inner: inner, At: 1}
		s := manifestScript(crashing, admissionDeadlineSource, stepClock(), admissionDeadlineBindings(&crashedCalls)...)
		s.Manifest.Deadline = deadline
		if out := <-start(s); !errors.Is(out.err, journaltest.ErrCrashed) {
			t.Fatalf("crashed run = %+v, want %v", out, journaltest.ErrCrashed)
		}

		var iv invocations
		resumed := manifestScript(inner, admissionDeadlineSource, clockFrom(replayClockStart), admissionDeadlineBindings(&iv)...)
		resumed.Manifest.Deadline = deadline
		out := <-start(resumed)
		if out.err != nil {
			t.Fatalf("resume: %v", out.err)
		}
		timedOut(t, out.r)
		if got := iv.list(); len(got) != 0 {
			t.Fatalf("resume invoked %q", got)
		}
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
			{"code.recovery.v1 ", "code.op.settled.v1 case-42.coord/t3#1", "code.op.settled.v1 case-42.coord/t3#2", "code.completed.v1 "},
		}
		if got := eventKinds(streamOf(t, inner)); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
		for _, p := range out.r.PendingAtEnd {
			if p.Status != "settled_error" || p.ErrorCode != "OPERATION_INTERRUPTED" {
				t.Fatalf("pending at end = %+v, want interrupted", out.r.PendingAtEnd)
			}
		}
		if len(out.r.PendingAtEnd) != 2 {
			t.Fatalf("pending at end = %+v, want a and b", out.r.PendingAtEnd)
		}
	})
}

// TestRecoveryExpiredFrontier resumes, after the script deadline, a stream
// that stopped with a tool and a classify call pending. The recovery record
// still reports them: the tool is interrupted and the classify call, which
// may not be retried after the deadline, is abandoned; the script then ends
// as a deadline expiry with the tool pending at end. Nothing is invoked.
func TestRecoveryExpiredFrontier(t *testing.T) {
	const source = noulQuestion + `await Promise.all([tools.a({}), classify(q)]);
return agent.complete(1);`
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Minute)
		live := journal.NewMemory()
		var liveCalls decisions
		s := manifestScript(live, source, stepClock(), immediateTool("a"), codeexec.ClassifyBinding(liveCalls.decider(), nil))
		s.Manifest.Deadline = deadline
		if out := <-start(s); out.err != nil || !out.r.OK {
			t.Fatalf("live = %+v", out)
		}
		prefix := streamOf(t, live)[:1]
		time.Sleep(2 * time.Minute)

		var iv invocations
		var calls decisions
		j := seeded(t, prefix)
		resumed := manifestScript(j, source, clockFrom(replayClockStart), recorded(immediateTool("a"), "a", &iv), codeexec.ClassifyBinding(calls.decider(), nil))
		resumed.Manifest.Deadline = deadline
		out := <-start(resumed)
		if out.err != nil {
			t.Fatalf("resume: %v", out.err)
		}
		timedOut(t, out.r)
		if got := iv.list(); len(got) != 0 {
			t.Fatalf("invoked %q", got)
		}
		if got := calls.list(); len(got) != 0 {
			t.Fatalf("classify retried after the deadline: %q", got)
		}
		stream := streamOf(t, j)
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
			{"code.recovery.v1 ", "code.op.settled.v1 case-42.coord/t3#1", "code.op.abandoned.v1 case-42.coord/t3#2", "code.completed.v1 "},
		}
		if got := eventKinds(stream); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
		if settled := payloadOf[codeexec.OpSettled](t, stream[1].Events[1]); settled.Error == nil || settled.Error.Code != "OPERATION_INTERRUPTED" {
			t.Fatalf("a settled = %+v, want OPERATION_INTERRUPTED", settled)
		}
		if a := payloadOf[codeexec.OpAbandoned](t, stream[1].Events[2]); a.Reason != codeexec.AbandonScriptEnded {
			t.Fatalf("classify abandoned as %q", a.Reason)
		}
		if len(out.r.PendingAtEnd) != 1 {
			t.Fatalf("pending at end = %+v, want a", out.r.PendingAtEnd)
		}
		if p := out.r.PendingAtEnd[0]; p.Target != "a" || p.Status != "settled_error" || p.ErrorCode != "OPERATION_INTERRUPTED" {
			t.Fatalf("pending at end = %+v, want a interrupted", p)
		}
		if op := out.r.Ops[1]; op.Status != "abandoned" {
			t.Fatalf("classify = %+v, want abandoned", op)
		}
	})
}

// A continuation the deadline cuts off while it spins fails the script as a
// timeout, as a spinning first evaluation does.
func TestDeadlineInterruptsCPUBoundContinuation(t *testing.T) {
	tick := immediateTool("tick")
	s := manifestScript(newTestJournal(), `await tools.tick({}); while (true) {}`, stepClock(), tick)
	s.Manifest.Deadline = time.Now().Add(100 * time.Millisecond)
	r, err := codeexec.Execute(executeContext(t), s)
	if err != nil || r.OK || r.Error != "script timed out" {
		t.Fatalf("Execute = %+v, %v; want a script timeout", r, err)
	}
}
