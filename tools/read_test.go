package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadName(t *testing.T) {
	r := NewRead()
	if r.Name() != "Read" {
		t.Errorf("Name() = %q, want %q", r.Name(), "Read")
	}
}

func TestReadSchema(t *testing.T) {
	r := NewRead()
	var parsed map[string]any
	if err := json.Unmarshal(r.Schema(), &parsed); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	props := parsed["properties"].(map[string]any)
	for _, field := range []string{"path", "offset", "limit"} {
		if _, ok := props[field]; !ok {
			t.Errorf("schema missing %q property", field)
		}
	}
}

func TestReadExecuteWholeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(path, []byte("line one\nline two\nline three\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	r := NewRead()
	input := json.RawMessage(fmt.Sprintf(`{"path": %q}`, path))
	out, err := r.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "line one") {
		t.Errorf("output should contain 'line one', got: %q", out)
	}
	if !strings.Contains(out, "line three") {
		t.Errorf("output should contain 'line three', got: %q", out)
	}
	// Should have line numbers
	if !strings.Contains(out, "1\t") {
		t.Errorf("output should have line numbers, got: %q", out)
	}
}

func TestReadExecuteWithOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(path, []byte("line1\nline2\nline3\nline4\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	r := NewRead()
	input := json.RawMessage(fmt.Sprintf(`{"path": %q, "offset": 2}`, path))
	out, err := r.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(out, "line1") {
		t.Error("output should not contain line1 with offset=2")
	}
	if !strings.Contains(out, "line2") {
		t.Error("output should contain line2")
	}
}

func TestReadExecuteWithLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(path, []byte("line1\nline2\nline3\nline4\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	r := NewRead()
	input := json.RawMessage(fmt.Sprintf(`{"path": %q, "limit": 2}`, path))
	out, err := r.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "line1") {
		t.Error("output should contain line1")
	}
	if !strings.Contains(out, "line2") {
		t.Error("output should contain line2")
	}
	if strings.Contains(out, "line3") {
		t.Error("output should not contain line3 with limit=2")
	}
}

func TestReadExecuteNonExistent(t *testing.T) {
	r := NewRead()
	input := json.RawMessage(`{"path": "/nonexistent/file.txt"}`)
	_, err := r.Execute(context.Background(), input)
	if err == nil {
		t.Error("expected error for non-existent file")
	}
}

func TestReadExecuteDirectory(t *testing.T) {
	r := NewRead()
	input := json.RawMessage(fmt.Sprintf(`{"path": %q}`, t.TempDir()))
	_, err := r.Execute(context.Background(), input)
	if err == nil {
		t.Error("expected error for directory")
	}
}
