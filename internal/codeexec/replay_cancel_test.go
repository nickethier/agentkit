package codeexec_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// spinAfterTick awaits one tool call and then spins forever.
const spinAfterTick = `await tools.tick({}); while (true) {}`

// crashedSpinningStream runs spinAfterTick live and stops it, as a crash
// would, while the continuation after the settled tick spins. It returns
// the code stream left behind: tick started, then tick settled.
func crashedSpinningStream(t *testing.T) []journal.Record {
	t.Helper()
	busy := make(chan struct{})
	tick := callTool("tick", nil, func(context.Context) (string, error) {
		close(busy)
		return `1`, nil
	})
	j := newTestJournal()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := codeexec.Execute(ctx, manifestScript(j, spinAfterTick, stepClock(), toolBindings(t, tick)...))
		done <- err
	}()
	<-busy
	time.Sleep(50 * time.Millisecond)
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("crashed run = %v, want context.Canceled", err)
	}
	recs := j.records(t)
	if got := eventKinds(recs); len(got) != 2 || got[1][0] != codeexec.KindOpSettled+" "+testExecID+"#1" {
		t.Fatalf("crashed stream = %q, want tick started then settled", got)
	}
	return recs
}

// A cancel that arrives while a resumed script replays a CPU-bound
// continuation interrupts the replay: Execute returns ErrReplayCancelled
// promptly, writes nothing and invokes nothing, leaving the stream open for
// the caller to close.
func TestCancelInterruptsReplayedContinuation(t *testing.T) {
	recs := crashedSpinningStream(t)
	j := seeded(t, recs)
	tick := callTool("tick", nil, func(context.Context) (string, error) {
		return "", errors.New("replay invoked tick")
	})
	busy := make(chan struct{})
	close(busy)
	out := runCancelledWhileBusy(t, manifestScript(j, spinAfterTick, stepClock(), toolBindings(t, tick)...), busy)
	if !errors.Is(out.err, codeexec.ErrReplayCancelled) {
		t.Fatalf("err = %v, want ErrReplayCancelled", out.err)
	}
	if got, want := eventKinds(streamOf(t, j)), eventKinds(recs); len(got) != len(want) {
		t.Fatalf("stream after cancel = %q, want it unchanged %q", got, want)
	}
}

// A cancel that arrives while a resumed script replays its first
// evaluation interrupts it the same way.
func TestCancelInterruptsReplayedEvaluation(t *testing.T) {
	const source = `let i = 0; while (i < 1e12) { i++; } await tools.tick({}); return agent.complete(1);`
	tick := constTool("tick", nil, `1`)
	// A stream holding only tick's start: the first evaluation finished
	// live, then the process stopped while tick ran.
	recs := liveStream(t, `await tools.tick({}); return agent.complete(1);`, toolBindings(t, tick)...)[:1]
	j := seeded(t, recs)
	busy := make(chan struct{})
	close(busy)
	out := runCancelledWhileBusy(t, manifestScript(j, source, stepClock(), toolBindings(t, tick)...), busy)
	if !errors.Is(out.err, codeexec.ErrReplayCancelled) {
		t.Fatalf("err = %v, want ErrReplayCancelled", out.err)
	}
	if got := streamOf(t, j); len(got) != 1 {
		t.Fatalf("stream after cancel = %q, want it unchanged", eventKinds(got))
	}
}

// A resumed script whose stream ends with an outcome its continuation never
// finished handling runs that continuation under the script deadline: one
// that spins times out instead of holding the run.
func TestReplayedContinuationTimesOut(t *testing.T) {
	recs := crashedSpinningStream(t)
	j := seeded(t, recs)
	tick := callTool("tick", nil, func(context.Context) (string, error) {
		return "", errors.New("replay invoked tick")
	})
	s := manifestScript(j, spinAfterTick, stepClock(), toolBindings(t, tick)...)
	s.Manifest.Deadline = time.Now().Add(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, err := codeexec.Execute(ctx, s)
	if err != nil || r.OK || r.Error != "script timed out" {
		t.Fatalf("Execute = %+v, %v; want a script timeout", r, err)
	}
	recs = streamOf(t, j)
	last := recs[len(recs)-1].Events
	if k := last[len(last)-1].Kind; k != codeexec.KindCodeCompleted {
		t.Fatalf("stream = %q, want it closed by code.completed", eventKinds(recs))
	}
}

// A resumed script whose deadline passed while it was down times out at
// the frontier without running the continuation after its last outcome.
func TestReplayPastDeadlineSkipsUnfinishedContinuation(t *testing.T) {
	const source = `await tools.tick({}); return agent.complete("finished");`
	tick := constTool("tick", nil, `1`)
	recs := liveStream(t, source, toolBindings(t, tick)...)
	open := recs[:len(recs)-1] // drop code.completed's record
	if got := eventKinds(open); len(got) != 2 {
		t.Fatalf("live stream prefix = %q, want tick started then settled", got)
	}
	s := manifestScript(seeded(t, open), source, stepClock(), toolBindings(t, tick)...)
	s.Manifest.Deadline = time.Now().Add(-time.Second)
	r, err := codeexec.Execute(executeContext(t), s)
	if err != nil || r.OK || r.Error != "script timed out" || r.Completion != nil {
		t.Fatalf("Execute = %+v, %v; want a script timeout without the completion", r, err)
	}
}
