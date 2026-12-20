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

func TestGlobName(t *testing.T) {
	g := NewGlob("")
	if g.Name() != "Glob" {
		t.Errorf("Name() = %q, want %q", g.Name(), "Glob")
	}
}

func TestGlobSchema(t *testing.T) {
	g := NewGlob("")
	var parsed map[string]any
	if err := json.Unmarshal(g.Schema(), &parsed); err != nil {
		t.Fatalf("schema not valid JSON: %v", err)
	}
	props := parsed["properties"].(map[string]any)
	if _, ok := props["pattern"]; !ok {
		t.Error("schema missing 'pattern' property")
	}
	if _, ok := props["path"]; !ok {
		t.Error("schema missing 'path' property")
	}
}

func TestGlobExecuteSimple(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(""), 0644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	mustWrite(filepath.Join(dir, "a.go"))
	mustWrite(filepath.Join(dir, "b.go"))
	mustWrite(filepath.Join(dir, "c.txt"))

	g := NewGlob(dir)
	input := json.RawMessage(`{"pattern": "*.go"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "a.go") {
		t.Error("output should contain a.go")
	}
	if !strings.Contains(out, "b.go") {
		t.Error("output should contain b.go")
	}
	if strings.Contains(out, "c.txt") {
		t.Error("output should not contain c.txt")
	}
}

func TestGlobExecuteDoublestar(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.go"), []byte(""), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "nested.go"), []byte(""), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGlob(dir)
	input := json.RawMessage(`{"pattern": "**/*.go"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "nested.go") {
		t.Errorf("output should contain nested.go, got: %q", out)
	}
}

func TestGlobExecuteExplicitPath(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "src")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "main.go"), []byte(""), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGlob("")
	input := json.RawMessage(fmt.Sprintf(`{"pattern": "*.go", "path": %q}`, sub))
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "main.go") {
		t.Errorf("output should contain main.go, got: %q", out)
	}
}

func TestGlobExecuteNoMatches(t *testing.T) {
	dir := t.TempDir()
	g := NewGlob(dir)
	input := json.RawMessage(`{"pattern": "*.xyz"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("expected empty output, got: %q", out)
	}
}
