package inproc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/harness"
)

// A child ID needs a parent, and a parent needs a child ID: Start refuses
// either half alone, and a malformed child-shaped ID, without creating
// anything.
func TestStartChildIDRules(t *testing.T) {
	child := harness.ChildExecutionID("parent-1/t1#1")
	tests := []struct {
		name, id, parent string
	}{
		{"child ID without parent", child, ""},
		{"root ID with parent", "root-with-parent", "parent-1"},
		{"malformed child ID", "c-not-a-derived-id", "parent-1"},
		{"invalid parent ID", child, "bad/parent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(newCompleter(script("call_1", `agent.complete(1)`)))
			req := request(tt.id, harness.Limits{MaxTurns: 3})
			req.ParentExecutionID = tt.parent
			_, err := f.harness(t).Start(context.Background(), req)
			var ae *harness.ExecutionError
			if !errors.As(err, &ae) || ae.Code != harness.CodeInvalidRequest {
				t.Fatalf("Start = %v, want INVALID_AGENT_REQUEST", err)
			}
			if n := len(f.events(t, tt.id, kindCreated)); n != 0 {
				t.Fatalf("agent.created events = %d, want 0", n)
			}
		})
	}
}

// A child execution runs like a root: it completes with its parent recorded
// in its metadata, and Status, Resume and Cancel address it by its child ID.
func TestChildExecutionLifecycle(t *testing.T) {
	f := newFixture(newCompleter(script("call_1", `agent.complete(1)`)))
	child := harness.ChildExecutionID("parent-1/t1#1")
	req := request(child, harness.Limits{MaxTurns: 3})
	req.ParentExecutionID = "parent-1"
	r, err := runToEnd(t, f, req)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if r.Metadata.ExecutionID != child || r.Metadata.ParentExecutionID != "parent-1" {
		t.Fatalf("metadata = %+v, want child %s of parent-1", r.Metadata, child)
	}
	h := f.harness(t)
	ctx := context.Background()
	st, err := h.Status(ctx, child)
	if err != nil || st.State != harness.StateCompleted {
		t.Fatalf("Status = %+v, %v; want COMPLETED", st, err)
	}
	e, err := h.Resume(ctx, child)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if r, err := wait(t, e); err != nil || string(r.Output) != "1" {
		t.Fatalf("resumed Wait = %s, %v; want the stored result 1", r.Output, err)
	}
	if err := h.Cancel(ctx, child, "late"); err != nil {
		t.Fatalf("Cancel of a terminal child = %v, want nil", err)
	}
	if _, err := h.Status(ctx, harness.ChildExecutionID("parent-1/t1#2")); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("Status of an unknown child = %v, want ErrNotFound", err)
	}
}
