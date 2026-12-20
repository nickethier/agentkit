package agentkit

import (
	"context"
	"testing"

	"github.com/nickethier/agentkit/core"
)

// testCompleter is a minimal Completer for agent-level tests.
type testCompleter struct{}

func (testCompleter) Stream(_ context.Context, _ core.CompleteParams) (*core.StreamIter, error) {
	return core.NewStreamIter(
		[]core.Delta{&core.StreamTextDelta{Text: "hello"}},
		core.CompleteResponse{
			Content:    []core.ContentBlock{&core.TextBlock{Text: "hello"}},
			StopReason: "end_turn",
			Usage:      core.Usage{InputTokens: 15, OutputTokens: 8},
		},
		nil,
	), nil
}

func TestNewAgent(t *testing.T) {
	a := New(Config{
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		MaxTokens:    1024,
	})
	if a == nil {
		t.Fatal("New returned nil")
	}
}

func TestBuiltinToolsReturnsTools(t *testing.T) {
	tools := BuiltinTools("")
	if len(tools) == 0 {
		t.Fatal("BuiltinTools returned empty slice")
	}
	names := make(map[string]bool)
	for _, tool := range tools {
		names[tool.Name()] = true
	}
	for _, expected := range []string{"Bash", "Read", "Glob", "Grep"} {
		if !names[expected] {
			t.Errorf("missing expected tool %q", expected)
		}
	}
}

func TestAgentStartReturnsRun(t *testing.T) {
	a := New(Config{
		Completer:    testCompleter{},
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		MaxTokens:    1024,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	run, err := a.Start(ctx, "Hi")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if run == nil {
		t.Fatal("Start returned nil run")
	}
	// Drain events to let the run finish
	for range run.Events() {
	}
}

func TestRunEventsStreamWrapped(t *testing.T) {
	a := New(Config{
		Completer:    testCompleter{},
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		MaxTokens:    1024,
	})
	ctx := context.Background()

	run, err := a.Start(ctx, "Hi")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotText bool
	var gotTurnComplete bool
	for evt := range run.Events() {
		switch v := evt.(type) {
		case *TextDelta:
			gotText = true
			if v.SessionID == "" {
				t.Error("TextDelta.SessionID is empty")
			}
		case *TurnComplete:
			gotTurnComplete = true
			if v.SessionID == "" {
				t.Error("TurnComplete.SessionID is empty")
			}
		}
	}
	if !gotText {
		t.Error("expected TextDelta event")
	}
	if !gotTurnComplete {
		t.Error("expected TurnComplete event")
	}
}

func TestRunStats(t *testing.T) {
	a := New(Config{
		Completer:    testCompleter{},
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		MaxTokens:    1024,
	})

	run, err := a.Start(context.Background(), "Hi")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range run.Events() {
	}

	stats := run.Stats()
	if stats.TotalInputTokens <= 0 {
		t.Errorf("TotalInputTokens = %d, want > 0", stats.TotalInputTokens)
	}
	if stats.TotalOutputTokens <= 0 {
		t.Errorf("TotalOutputTokens = %d, want > 0", stats.TotalOutputTokens)
	}
	if stats.TotalTurns != 1 {
		t.Errorf("TotalTurns = %d, want 1", stats.TotalTurns)
	}
}
