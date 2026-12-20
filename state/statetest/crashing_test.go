package statetest_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/state"
	"github.com/nickethier/agentkit/state/statetest"
)

// A crashing provider still behaves like a store until its crash point.
func TestCrashingConformance(t *testing.T) {
	statetest.Run(t, func(t *testing.T) state.Provider { return &statetest.Crashing{Inner: state.NewMemory()} })
}

func TestCrashingPoints(t *testing.T) {
	ctx := t.Context()
	set := state.Commit{ID: "c", Set: map[string]json.RawMessage{"k": json.RawMessage(`1`)}}
	for _, before := range []bool{true, false} {
		inner := state.NewMemory()
		c := &statetest.Crashing{Inner: inner, At: 2, Before: before}
		b, _ := c.Blobs(ctx, "s")
		ref, err := b.Put(ctx, []byte("x"))
		if err != nil {
			t.Fatalf("first mutation: %v", err)
		}
		kv, _ := c.KV(ctx, "s")
		if _, err := kv.Commit(ctx, 0, set); !errors.Is(err, statetest.ErrCrashed) {
			t.Fatalf("Before=%v: second mutation = %v, want ErrCrashed", before, err)
		}
		if _, err := b.Stat(ctx, ref.ID); !errors.Is(err, statetest.ErrCrashed) {
			t.Fatalf("Before=%v: read after crash = %v, want ErrCrashed", before, err)
		}
		// The inner store shows whether the crashing mutation took effect.
		ikv, _ := inner.KV(ctx, "s")
		head, _ := ikv.Head(ctx)
		if want := map[bool]uint64{true: 0, false: 1}[before]; head != want {
			t.Fatalf("Before=%v: inner head = %d, want %d", before, head, want)
		}
		if got, want := c.Mutations(), map[bool]int{true: 1, false: 2}[before]; got != want {
			t.Fatalf("Before=%v: Mutations = %d, want %d", before, got, want)
		}
	}
}
