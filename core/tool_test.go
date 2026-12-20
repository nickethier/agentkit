package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

type addInput struct {
	A int `json:"a" jsonschema:"description=First number"`
	B int `json:"b" jsonschema:"description=Second number"`
}

func TestNewToolName(t *testing.T) {
	tool := NewTool("add", "Add two numbers", func(_ context.Context, in addInput) (string, error) {
		return "", nil
	})
	if tool.Name() != "add" {
		t.Errorf("got %q, want %q", tool.Name(), "add")
	}
}

func TestNewToolDescription(t *testing.T) {
	tool := NewTool("add", "Add two numbers", func(_ context.Context, in addInput) (string, error) {
		return "", nil
	})
	if tool.Description() != "Add two numbers" {
		t.Errorf("got %q, want %q", tool.Description(), "Add two numbers")
	}
}

func TestNewToolSchema(t *testing.T) {
	tool := NewTool("add", "Add two numbers", func(_ context.Context, in addInput) (string, error) {
		return "", nil
	})
	schema := tool.Schema()
	if len(schema) == 0 {
		t.Fatal("schema is empty")
	}

	var parsed map[string]any
	if err := json.Unmarshal(schema, &parsed); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	props, ok := parsed["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema missing properties")
	}
	if _, ok := props["a"]; !ok {
		t.Fatal("schema missing property 'a'")
	}
	if _, ok := props["b"]; !ok {
		t.Fatal("schema missing property 'b'")
	}
}

func TestNewToolExecute(t *testing.T) {
	tool := NewTool("add", "Add two numbers", func(_ context.Context, in addInput) (string, error) {
		return fmt.Sprintf("%d", in.A+in.B), nil
	})
	input := json.RawMessage(`{"a": 2, "b": 3}`)
	result, err := tool.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "5" {
		t.Errorf("got %q, want %q", result, "5")
	}
}

func TestNewToolExecuteError(t *testing.T) {
	tool := NewTool("fail", "Always fails", func(_ context.Context, in addInput) (string, error) {
		return "", fmt.Errorf("broken")
	})
	input := json.RawMessage(`{"a": 1, "b": 2}`)
	_, err := tool.Execute(context.Background(), input)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestNewToolExecuteInvalidJSON(t *testing.T) {
	tool := NewTool("add", "Add", func(_ context.Context, in addInput) (string, error) {
		return "", nil
	})
	_, err := tool.Execute(context.Background(), json.RawMessage(`not json`))
	if err == nil {
		t.Fatal("expected unmarshal error")
	}
}

func TestNewToolSchemaOmitempty(t *testing.T) {
	type optionalInput struct {
		Required string `json:"required"`
		Optional string `json:"optional,omitempty"`
	}
	tool := NewTool("test", "test", func(_ context.Context, in optionalInput) (string, error) {
		return "", nil
	})
	var parsed map[string]any
	if err := json.Unmarshal(tool.Schema(), &parsed); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	required, ok := parsed["required"].([]any)
	if !ok {
		t.Fatal("schema missing required array")
	}
	// "required" field should be in required list, "optional" should not
	found := false
	for _, r := range required {
		if r == "required" {
			found = true
		}
		if r == "optional" {
			t.Error("optional field should not be in required list")
		}
	}
	if !found {
		t.Error("required field not in required list")
	}
}
