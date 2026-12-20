package inproc_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/nickethier/agentkit/harness"
)

// Wait hands every caller its own copy of the stored outcome: changing one
// result or error cannot change what a later or concurrent Wait returns,
// which stays what the journal says.
func TestWaitReturnsDetachedOutcome(t *testing.T) {
	t.Run("result", func(t *testing.T) {
		f := newFixture(newCompleter(script("call_1", `agent.complete({a: [1]})`)))
		id := "wait-detached-result"
		h := f.harness(t)
		e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 3}))
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		first, err := wait(t, e)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		want := string(first.Output)
		first.Output[0] = '9'

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				r, err := wait(t, e)
				if err != nil || string(r.Output) != want {
					t.Errorf("concurrent Wait = %s, %v; want %s", r.Output, err, want)
					return
				}
				r.Output[0] = '8'
			})
		}
		wg.Wait()
		again, _ := wait(t, e)
		if string(again.Output) != want {
			t.Fatalf("Wait after callers changed their copies = %s, want %s", again.Output, want)
		}
		// A harness rebuilding the outcome from the journal agrees.
		rebuilt, err := f.harness(t).Resume(context.Background(), id)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if r, _ := wait(t, rebuilt); string(r.Output) != want {
			t.Fatalf("rebuilt output = %s, want %s", r.Output, want)
		}
	})
	t.Run("error", func(t *testing.T) {
		f := newFixture(newCompleter(text("prose"), text("more prose")))
		id := "wait-detached-error"
		h := f.harness(t)
		e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = wait(t, e)
		var ae *harness.ExecutionError
		if !errors.As(err, &ae) {
			t.Fatalf("Wait = %v, want *ExecutionError", err)
		}
		want := *ae
		ae.Code, ae.Message = "CHANGED", "changed"
		_, err = wait(t, e)
		if !errors.As(err, &ae) || *ae != want {
			t.Fatalf("Wait after the caller changed its error = %+v, want %+v", ae, want)
		}
	})
}

// Wait on a finished execution returns its outcome even when the wait
// context has already ended.
func TestWaitPrefersTerminalOutcome(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `agent.complete(1)`)))
	id := "wait-terminal-first"
	e, err := f.harness(t).Start(context.Background(), request(id, harness.Limits{MaxTurns: 3}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := wait(t, e); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 200 {
		r, err := e.Wait(ended)
		if err != nil || string(r.Output) != "1" {
			t.Fatalf("Wait %d with an ended context = %s, %v; want the stored result", i, r.Output, err)
		}
	}
}
