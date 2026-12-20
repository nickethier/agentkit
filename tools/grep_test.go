package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func requireRg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg (ripgrep) not found in PATH")
	}
}

func TestGrepName(t *testing.T) {
	g := NewGrep("")
	if g.Name() != "Grep" {
		t.Errorf("Name() = %q, want %q", g.Name(), "Grep")
	}
}

func TestGrepSchema(t *testing.T) {
	g := NewGrep("")
	var parsed map[string]any
	if err := json.Unmarshal(g.Schema(), &parsed); err != nil {
		t.Fatalf("schema not valid JSON: %v", err)
	}
	props := parsed["properties"].(map[string]any)
	expected := []string{"pattern", "path", "output_mode", "glob", "type", "-i", "-n", "-A", "-B", "-C", "multiline", "head_limit"}
	for _, field := range expected {
		if _, ok := props[field]; !ok {
			t.Errorf("schema missing %q property", field)
		}
	}
	required := parsed["required"].([]any)
	if len(required) != 1 || required[0] != "pattern" {
		t.Errorf("required = %v, want [pattern]", required)
	}
}

func TestGrepExecuteFilesWithMatches(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	mustWrite := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	mustWrite("a.go", "func main() {}\n")
	mustWrite("b.go", "package main\n")
	mustWrite("c.txt", "nothing here\n")

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "main"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "a.go") {
		t.Errorf("output should contain a.go, got: %q", out)
	}
	if !strings.Contains(out, "b.go") {
		t.Errorf("output should contain b.go, got: %q", out)
	}
}

func TestGrepExecuteContentMode(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("hello world\nfoo bar\nhello again\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "hello", "output_mode": "content"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "hello world") {
		t.Error("output should contain matching line")
	}
	if strings.Contains(out, "foo bar") {
		t.Error("output should not contain non-matching line")
	}
}

func TestGrepExecuteCaseInsensitive(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("Hello World\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "hello", "-i": true, "output_mode": "content"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "Hello World") {
		t.Errorf("case-insensitive search should match, got: %q", out)
	}
}

func TestGrepExecuteCountMode(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("aaa\naab\naac\nbbb\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "aa", "output_mode": "count"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "3") {
		t.Errorf("count should be 3, got: %q", out)
	}
}

func TestGrepExecuteGlobFilter(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("match\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("match\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "match", "glob": "*.go"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "a.go") {
		t.Error("output should contain a.go")
	}
	if strings.Contains(out, "b.txt") {
		t.Error("output should not contain b.txt")
	}
}

func TestGrepExecuteNoMatches(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "zzzzz"}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("expected empty output for no matches, got: %q", out)
	}
}

func TestGrepExecuteContext(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("aaa\nbbb\nccc\nddd\neee\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	g := NewGrep(dir)
	input := json.RawMessage(`{"pattern": "ccc", "output_mode": "content", "-C": 1}`)
	out, err := g.Execute(context.Background(), input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "bbb") {
		t.Error("context should include line before match")
	}
	if !strings.Contains(out, "ddd") {
		t.Error("context should include line after match")
	}
}
