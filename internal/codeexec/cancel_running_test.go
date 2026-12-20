package codeexec_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
)

// runCancelledWhileBusy runs s, sends a cancel with a short grace once
// busy is closed, and returns how Execute ended. It fails if Execute is
// still running well after the grace deadline.
func runCancelledWhileBusy(t *testing.T, s codeexec.Script, busy <-chan struct{}) outcome {
	t.Helper()
	cancel := make(chan codeexec.CancelRequest, 1)
	s.Cancel = cancel
	ctx := executeContext(t)
	done := make(chan outcome, 1)
	go func() {
		r, err := codeexec.Execute(ctx, s)
		done <- outcome{r, err}
	}()
	<-busy
	// Let the script spin inside the VM before the cancel arrives.
	time.Sleep(50 * time.Millisecond)
	cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(10 * time.Millisecond)}
	select {
	case out := <-done:
		return out
	case <-time.After(2 * time.Second):
		t.Fatal("Execute still running 2s after a cancel with a 10ms grace")
		return outcome{}
	}
}

// wantCancelledStream checks that a cancelled run reported *CancelledError
// and closed its code stream with code.cancelled.
func wantCancelledStream(t *testing.T, j *testJournal, out outcome) {
	t.Helper()
	var ce *codeexec.CancelledError
	if !errors.As(out.err, &ce) {
		t.Fatalf("err = %v, want *CancelledError", out.err)
	}
	if errors.Is(out.err, context.Canceled) {
		t.Fatalf("err = %v, want a cancellation, not a context error", out.err)
	}
	recs := j.records(t)
	last := recs[len(recs)-1].Events
	if k := last[len(last)-1].Kind; k != codeexec.KindCodeCancelled {
		t.Fatalf("last code stream event = %s, want %s; stream = %v", k, codeexec.KindCodeCancelled, eventKinds(recs))
	}
}

func TestCancelInterruptsCPUBoundEvaluation(t *testing.T) {
	j := newTestJournal()
	busy := make(chan struct{})
	close(busy)
	out := runCancelledWhileBusy(t, durableScript(j, `while (true) {}`), busy)
	wantCancelledStream(t, j, out)
}

func TestCancelInterruptsCPUBoundContinuation(t *testing.T) {
	j := newTestJournal()
	busy := make(chan struct{})
	tick := callTool("tick", nil, func(context.Context) (string, error) {
		close(busy)
		return `1`, nil
	})
	s := durableScript(j, `await tools.tick({}); while (true) {}`, toolBindings(t, tick)...)
	out := runCancelledWhileBusy(t, s, busy)
	wantCancelledStream(t, j, out)
	if len(out.r.Ops) != 1 || out.r.Ops[0].Status != "settled_ok" {
		t.Fatalf("ops = %+v, want tick settled", out.r.Ops)
	}
}
