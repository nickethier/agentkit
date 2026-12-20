package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/harness"
)

// stubHarness starts executions that resolve to a fixed outcome.
type stubHarness struct {
	startErr  error
	result    harness.Result
	waitErr   error
	startedID string
}

func (h *stubHarness) Start(_ context.Context, req harness.Request) (harness.Execution, error) {
	if h.startErr != nil {
		return nil, h.startErr
	}
	h.startedID = req.ExecutionID
	return stubExecution{id: req.ExecutionID, result: h.result, err: h.waitErr}, nil
}

func (h *stubHarness) Resume(context.Context, string) (harness.Execution, error) {
	return nil, harness.ErrNotFound
}

func (h *stubHarness) Cancel(context.Context, string, string) error { return harness.ErrNotFound }

func (h *stubHarness) Status(context.Context, string) (harness.Status, error) {
	return harness.Status{}, harness.ErrNotFound
}

type stubExecution struct {
	id     string
	result harness.Result
	err    error
}

func (e stubExecution) ID() string { return e.id }

func (e stubExecution) Wait(context.Context) (harness.Result, error) {
	if e.err != nil {
		return harness.Result{}, e.err
	}
	return e.result, nil
}

func TestRunReturnsWaitResult(t *testing.T) {
	want := harness.Result{
		Output:   json.RawMessage(`{"answer":42}`),
		Metadata: harness.Metadata{ExecutionID: "exec-1", Turns: 3},
	}
	h := &stubHarness{result: want}

	got, err := harness.Run(context.Background(), h, harness.Request{ExecutionID: "exec-1", Task: "t"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Run result = %+v, want %+v", got, want)
	}
	if h.startedID != "exec-1" {
		t.Fatalf("Start received ID %q, want exec-1", h.startedID)
	}
}

func TestRunPropagatesStartError(t *testing.T) {
	h := &stubHarness{startErr: harness.ErrExecutionConflict}

	_, err := harness.Run(context.Background(), h, harness.Request{ExecutionID: "exec-1"})
	if !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("Run error = %v, want ErrExecutionConflict", err)
	}
}

func TestRunPropagatesWaitError(t *testing.T) {
	waitErr := &harness.ExecutionError{
		ExecutionID: "exec-1",
		Code:        harness.CodeBudgetExceeded,
		Message:     "input tokens exhausted",
	}
	h := &stubHarness{waitErr: waitErr}

	_, err := harness.Run(context.Background(), h, harness.Request{ExecutionID: "exec-1"})
	var got *harness.ExecutionError
	if !errors.As(err, &got) || got != waitErr {
		t.Fatalf("Run error = %v, want the execution's *ExecutionError", err)
	}
	if want := "BUDGET_EXCEEDED: input tokens exhausted"; err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
}

func TestValidExecutionID(t *testing.T) {
	tests := []struct {
		id   string
		want bool
	}{
		{"a", true},
		{"exec-1.retry:2_x", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"", false},
		{"c-x", false},
		{"-x", false},
		{"a/b", false},
	}
	for _, tt := range tests {
		if got := harness.ValidExecutionID(tt.id); got != tt.want {
			t.Errorf("ValidExecutionID(%q) = %v, want %v", tt.id, got, tt.want)
		}
	}
}

// A child ID is a pure function of the parent's dispatch operation: the
// same operation always yields the same ID, distinct operations distinct
// IDs, and every child ID is valid as a child ID but never as a caller ID.
func TestChildExecutionID(t *testing.T) {
	ops := []string{
		"case-42.coord/t3#7",
		"case-42.coord/t3#8",
		"case-42.coord/t4#7",
		"c-0123456789abcdef0123456789abcdef/t1#1",
		strings.Repeat("a", 128) + "/t999#1024",
	}
	seen := map[string]string{}
	for _, op := range ops {
		id := harness.ChildExecutionID(op)
		if again := harness.ChildExecutionID(op); again != id {
			t.Fatalf("ChildExecutionID(%q) = %q then %q", op, id, again)
		}
		if !harness.ValidChildExecutionID(id) {
			t.Errorf("ValidChildExecutionID(%q) = false for the ID of %q", id, op)
		}
		if harness.ValidExecutionID(id) {
			t.Errorf("ValidExecutionID(%q) = true for a child ID", id)
		}
		if prev, dup := seen[id]; dup {
			t.Errorf("ops %q and %q share child ID %q", prev, op, id)
		}
		seen[id] = op
	}
}

func TestValidChildExecutionID(t *testing.T) {
	tests := []struct {
		id   string
		want bool
	}{
		{"c-0123456789abcdef0123456789abcdef", true},
		{"c-0123456789abcdef0123456789abcde", false},   // short
		{"c-0123456789abcdef0123456789abcdef0", false}, // long
		{"c-0123456789ABCDEF0123456789abcdef", false},  // uppercase
		{"c-0123456789abcdef0123456789abcdeg", false},  // not hex
		{"x-0123456789abcdef0123456789abcdef", false},
		{"exec-1", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := harness.ValidChildExecutionID(tt.id); got != tt.want {
			t.Errorf("ValidChildExecutionID(%q) = %v, want %v", tt.id, got, tt.want)
		}
	}
}
