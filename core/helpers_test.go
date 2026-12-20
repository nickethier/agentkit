package core

import (
	"context"
	"encoding/json"
	"testing"
)

func TestExecuteTool(t *testing.T) {
	called := false
	tool := NewTool("greet", "says hello", func(_ context.Context, in struct {
		Name string `json:"name"`
	}) (string, error) {
		called = true
		return "hello " + in.Name, nil
	})

	out, err := ExecuteTool(context.Background(), []Tool{tool}, "greet", json.RawMessage(`{"name":"Nick"}`))
	if err != nil {
		t.Fatalf("ExecuteTool: %v", err)
	}
	if !called {
		t.Fatal("tool was not called")
	}
	if out != "hello Nick" {
		t.Errorf("output = %q, want %q", out, "hello Nick")
	}
}

func TestExecuteToolUnknown(t *testing.T) {
	_, err := ExecuteTool(context.Background(), nil, "nope", nil)
	if err == nil {
		t.Fatal("expected error for unknown tool")
	}
}

func TestToolDefs(t *testing.T) {
	tool := NewTool("grep", "search", func(_ context.Context, _ struct{}) (string, error) {
		return "", nil
	})

	defs := ToolDefs([]Tool{tool})
	if len(defs) != 1 {
		t.Fatalf("len = %d, want 1", len(defs))
	}
	if defs[0].Name != "grep" {
		t.Errorf("Name = %q, want %q", defs[0].Name, "grep")
	}
}

func TestToolDefsNil(t *testing.T) {
	defs := ToolDefs(nil)
	if defs != nil {
		t.Errorf("expected nil, got %v", defs)
	}
}

func TestAssistantMessage(t *testing.T) {
	resp := CompleteResponse{
		Content: []ContentBlock{&TextBlock{Text: "hello"}},
	}
	msg := AssistantMessage(resp)
	if msg.Role != RoleAssistant {
		t.Errorf("Role = %q, want %q", msg.Role, RoleAssistant)
	}
	if len(msg.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1", len(msg.Content))
	}
}

func TestToolResultMessage(t *testing.T) {
	results := []*ToolResultBlock{
		{ID: "call-1", Output: "found it"},
		{ID: "call-2", Output: "error", IsError: true},
	}
	msg := ToolResultMessage(results)
	if msg.Role != RoleUser {
		t.Errorf("Role = %q, want %q", msg.Role, RoleUser)
	}
	if len(msg.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(msg.Content))
	}
	tr, ok := msg.Content[1].(*ToolResultBlock)
	if !ok {
		t.Fatalf("Content[1] is %T, want *ToolResultBlock", msg.Content[1])
	}
	if !tr.IsError {
		t.Error("expected IsError=true")
	}
}
