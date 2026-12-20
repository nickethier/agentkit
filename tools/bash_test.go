package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBashName(t *testing.T) {
	b := NewBash("")
	if b.Name() != "Bash" {
		t.Errorf("Name() = %q, want %q", b.Name(), "Bash")
	}
}

func TestBashSchema(t *testing.T) {
	b := NewBash("")
	schema := b.Schema()
	var parsed map[string]any
	if err := json.Unmarshal(schema, &parsed); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	props := parsed["properties"].(map[string]any)
	if _, ok := props["command"]; !ok {
		t.Error("schema missing 'command' property")
	}
	if _, ok := props["description"]; !ok {
		t.Error("schema missing 'description' property")
	}
	if _, ok := props["timeout"]; !ok {
		t.Error("schema missing 'timeout' property")
	}
	required := parsed["required"].([]any)
	if len(required) != 1 || required[0] != "command" {
		t.Errorf("required = %v, want [command]", required)
	}
}

func TestBashExecuteSimple(t *testing.T) {
	b := NewBash("")
	input := json.RawMessage(`{"command": "echo hello"}`)
	out, err := b.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(out) != "hello" {
		t.Errorf("output = %q, want %q", strings.TrimSpace(out), "hello")
	}
}

func TestBashExecuteWorkingDir(t *testing.T) {
	b := NewBash("/tmp")
	input := json.RawMessage(`{"command": "pwd"}`)
	out, err := b.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed != "/tmp" && trimmed != "/private/tmp" {
		t.Errorf("output = %q, want /tmp or /private/tmp", trimmed)
	}
}

func TestBashExecuteFailure(t *testing.T) {
	b := NewBash("")
	input := json.RawMessage(`{"command": "exit 1"}`)
	out, err := b.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("tool error should be nil (failure reported in output): %v", err)
	}
	if !strings.Contains(out, "exit code 1") {
		t.Errorf("output should contain exit code, got: %q", out)
	}
}

func TestBashExecuteTimeout(t *testing.T) {
	b := NewBash("")
	input := json.RawMessage(`{"command": "sleep 30", "timeout": 100}`)
	start := time.Now()
	out, err := b.Execute(context.Background(), input)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("timeout did not work, took %v", elapsed)
	}
	if !strings.Contains(strings.ToLower(out), "timed out") {
		t.Errorf("output should indicate timeout, got: %q", out)
	}
}

func TestBashExecuteContextCancellation(t *testing.T) {
	b := NewBash("")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input := json.RawMessage(`{"command": "sleep 30"}`)
	_, err := b.Execute(ctx, input)
	if err == nil {
		t.Error("expected error from cancelled context")
	}
}
