package core

import (
	"context"
	"fmt"
	"testing"
)

func TestBaseHookPassesThrough(t *testing.T) {
	h := BaseHook{}
	called := false
	next := func() error { called = true; return nil }
	if err := h.SessionStart(context.Background(), &SessionState{}, next); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("next was not called")
	}
}

func TestChainExecutesInOrder(t *testing.T) {
	var order []int
	h1 := &orderHook{id: 1, order: &order}
	h2 := &orderHook{id: 2, order: &order}

	chain := buildChain([]Hook{h1, h2})
	err := chain.SessionStart(context.Background(), &SessionState{}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Errorf("got order %v, want [1, 2]", order)
	}
}

func TestChainShortCircuit(t *testing.T) {
	var order []int
	h1 := &shortCircuitHook{order: &order}
	h2 := &orderHook{id: 2, order: &order}

	chain := buildChain([]Hook{h1, h2})
	err := chain.SessionStart(context.Background(), &SessionState{}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 {
		t.Errorf("got order %v, want [0] (h2 should not run)", order)
	}
}

func TestChainErrorPropagation(t *testing.T) {
	h := &errorHook{}
	chain := buildChain([]Hook{h})
	err := chain.SessionStart(context.Background(), &SessionState{}, func() error { return nil })
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestChainEmptyHooksPassesThrough(t *testing.T) {
	chain := buildChain(nil)
	called := false
	err := chain.SessionStart(context.Background(), &SessionState{}, func() error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("next was not called with empty chain")
	}
}

func TestChainBeforeToolCall(t *testing.T) {
	var order []int
	h1 := &toolHook{id: 1, order: &order}
	h2 := &toolHook{id: 2, order: &order}

	chain := buildChain([]Hook{h1, h2})
	call := &ToolCall{ID: "1", Name: "test"}
	err := chain.BeforeToolCall(context.Background(), call, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Errorf("got order %v, want [1, 2]", order)
	}
}

func TestToolCallDeny(t *testing.T) {
	call := &ToolCall{ID: "1", Name: "test"}
	if call.Denied() {
		t.Error("should not be denied initially")
	}
	call.Deny("not allowed")
	if !call.Denied() {
		t.Error("should be denied after Deny()")
	}
	if call.DenyReason() != "not allowed" {
		t.Errorf("reason = %q, want %q", call.DenyReason(), "not allowed")
	}
}

// Test helpers

type orderHook struct {
	BaseHook
	id    int
	order *[]int
}

func (h *orderHook) SessionStart(_ context.Context, _ *SessionState, next func() error) error {
	*h.order = append(*h.order, h.id)
	return next()
}

type shortCircuitHook struct {
	BaseHook
	order *[]int
}

func (h *shortCircuitHook) SessionStart(_ context.Context, _ *SessionState, next func() error) error {
	*h.order = append(*h.order, 0)
	return nil // don't call next
}

type errorHook struct {
	BaseHook
}

func (h *errorHook) SessionStart(_ context.Context, _ *SessionState, next func() error) error {
	return fmt.Errorf("hook error")
}

type toolHook struct {
	BaseHook
	id    int
	order *[]int
}

func (h *toolHook) BeforeToolCall(_ context.Context, _ *ToolCall, next func() error) error {
	*h.order = append(*h.order, h.id)
	return next()
}
