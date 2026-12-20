package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestLoopSimpleTextResponse(t *testing.T) {
	sess, err := Start(context.Background(), Config{
		Completer:    textCompleter("Hello world", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Hi",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotTextDelta bool
	var gotTurnComplete bool
	for evt := range sess.Events() {
		switch evt.(type) {
		case *TextDelta:
			gotTextDelta = true
		case *TurnComplete:
			gotTurnComplete = true
		}
	}
	if !gotTextDelta {
		t.Error("expected TextDelta event")
	}
	if !gotTurnComplete {
		t.Error("expected TurnComplete event")
	}
}

func TestLoopToolCallAndResponse(t *testing.T) {
	addTool := NewTool("add", "Add two numbers", func(_ context.Context, in addInput) (string, error) {
		return fmt.Sprintf("%d", in.A+in.B), nil
	})

	sess, err := Start(context.Background(), Config{
		Completer:    toolThenTextCompleter("add", "tool_123", json.RawMessage(`{"a":2,"b":3}`), "The sum is 5", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "What is 2+3?",
		Tools:        []Tool{addTool},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotToolStart bool
	var gotToolResult bool
	var gotTextDelta bool
	for evt := range sess.Events() {
		switch e := evt.(type) {
		case *ToolCallStart:
			gotToolStart = true
			if e.Name != "add" {
				t.Errorf("ToolCallStart.Name = %q, want %q", e.Name, "add")
			}
		case *ToolCallResult:
			gotToolResult = true
			if e.Output != "5" {
				t.Errorf("ToolCallResult.Output = %q, want %q", e.Output, "5")
			}
			if e.Err != nil {
				t.Errorf("ToolCallResult.Err = %v, want nil", e.Err)
			}
		case *TextDelta:
			gotTextDelta = true
		}
	}
	if !gotToolStart {
		t.Error("expected ToolCallStart event")
	}
	if !gotToolResult {
		t.Error("expected ToolCallResult event")
	}
	if !gotTextDelta {
		t.Error("expected TextDelta event on final turn")
	}
}

func TestLoopToolError(t *testing.T) {
	failTool := NewTool("fail", "Always fails", func(_ context.Context, in struct{}) (string, error) {
		return "", fmt.Errorf("tool broke")
	})

	sess, err := Start(context.Background(), Config{
		Completer:    toolThenTextCompleter("fail", "tool_err", json.RawMessage(`{}`), "I encountered an error", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Do the thing",
		Tools:        []Tool{failTool},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotToolResult bool
	var gotFinalText bool
	for evt := range sess.Events() {
		switch e := evt.(type) {
		case *ToolCallResult:
			gotToolResult = true
			if e.Err == nil {
				t.Error("expected error in ToolCallResult")
			}
		case *TextDelta:
			gotFinalText = true
			_ = e
		}
	}
	if !gotToolResult {
		t.Error("expected ToolCallResult event")
	}
	if !gotFinalText {
		t.Error("expected TextDelta on final turn after tool error")
	}

	result := sess.Result()
	if result.Err != nil {
		t.Errorf("session should complete successfully, got: %v", result.Err)
	}
	if result.TotalTurns != 2 {
		t.Errorf("TotalTurns = %d, want 2", result.TotalTurns)
	}
}

func TestLoopHookBeforeToolCallDeny(t *testing.T) {
	callCount := 0
	safeTool := NewTool("secret", "Reveals secrets", func(_ context.Context, in struct{}) (string, error) {
		callCount++
		return "should not execute", nil
	})

	denyHook := &denyToolHook{denyName: "secret"}

	sess, err := Start(context.Background(), Config{
		Completer:    toolThenTextCompleter("secret", "tool_deny", json.RawMessage(`{}`), "Access denied", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Tell me the secret",
		Tools:        []Tool{safeTool},
		Hooks:        []Hook{denyHook},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotToolResult bool
	for evt := range sess.Events() {
		if tr, ok := evt.(*ToolCallResult); ok {
			gotToolResult = true
			if tr.Err == nil {
				t.Error("expected deny error in ToolCallResult")
			}
		}
	}
	if !gotToolResult {
		t.Error("expected ToolCallResult event")
	}
	if callCount != 0 {
		t.Errorf("tool was called %d times, want 0 (should be denied)", callCount)
	}
}

func TestLoopSessionResultTokenCounts(t *testing.T) {
	sess, err := Start(context.Background(), Config{
		Completer:    textCompleter("tokens!", 25, 12),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Count my tokens",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range sess.Events() {
	}

	result := sess.Result()
	if result.TotalInputTokens <= 0 {
		t.Errorf("TotalInputTokens = %d, want > 0", result.TotalInputTokens)
	}
	if result.TotalOutputTokens <= 0 {
		t.Errorf("TotalOutputTokens = %d, want > 0", result.TotalOutputTokens)
	}
}

// --- Test helpers ---

type denyToolHook struct {
	BaseHook
	denyName string
}

func (h *denyToolHook) BeforeToolCall(_ context.Context, call *ToolCall, next func() error) error {
	if call.Name == h.denyName {
		call.Deny("not allowed")
	}
	return next()
}

type transformResultHook struct {
	BaseHook
	suffix string
}

func (h *transformResultHook) AfterToolCall(_ context.Context, _ *ToolCall, result *ToolResult, next func() error) error {
	result.Output += h.suffix
	return next()
}

func TestLoopSendUserMessage(t *testing.T) {
	callCount := 0
	completer := &dynamicCompleter{
		fn: func(_ []Message) ([]Delta, CompleteResponse, error) {
			callCount++
			if callCount == 1 {
				return nil, CompleteResponse{
					Content: []ContentBlock{
						&ToolCallBlock{ID: "call_1", Name: "wait", Input: json.RawMessage(`{}`)},
					},
					StopReason: "tool_use",
					Usage:      Usage{InputTokens: 10, OutputTokens: 10},
				}, nil
			}
			return []Delta{&StreamTextDelta{Text: "got your message"}},
				CompleteResponse{
					Content:    []ContentBlock{&TextBlock{Text: "got your message"}},
					StopReason: "end_turn",
					Usage:      Usage{InputTokens: 10, OutputTokens: 10},
				}, nil
		},
	}

	waitTool := NewTool("wait", "waits", func(_ context.Context, in struct{}) (string, error) {
		return "waited", nil
	})

	ctx := context.Background()
	session, err := Start(ctx, Config{
		Completer:    completer,
		Model:        "test-model",
		SystemPrompt: "test",
		Prompt:       "start",
		Tools:        []Tool{waitTool},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	session.Send("injected message")

	var finalText string
	for e := range session.Events() {
		if v, ok := e.(*TextDelta); ok {
			finalText += v.Text
		}
	}

	if finalText != "got your message" {
		t.Errorf("text = %q, want %q", finalText, "got your message")
	}

	result := session.Result()
	if result.TotalTurns != 2 {
		t.Errorf("turns = %d, want 2", result.TotalTurns)
	}
}

func TestLoopAfterToolCallHookModifiesResult(t *testing.T) {
	type echoInput struct {
		Msg string `json:"msg"`
	}
	echoTool := NewTool("echo", "echoes", func(_ context.Context, in echoInput) (string, error) {
		return in.Msg, nil
	})

	transformHook := &transformResultHook{suffix: " [transformed]"}

	ctx := context.Background()
	session, err := Start(ctx, Config{
		Completer:    toolThenTextCompleter("echo", "call_1", json.RawMessage(`{"msg":"hello"}`), "done", 10, 5),
		Model:        "test-model",
		SystemPrompt: "test",
		Prompt:       "echo hello",
		Tools:        []Tool{echoTool},
		Hooks:        []Hook{transformHook},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	var toolResults []*ToolCallResult
	for e := range session.Events() {
		if v, ok := e.(*ToolCallResult); ok {
			toolResults = append(toolResults, v)
		}
	}

	if len(toolResults) != 1 {
		t.Fatalf("expected 1 tool result, got %d", len(toolResults))
	}
	if toolResults[0].Output != "hello [transformed]" {
		t.Errorf("output = %q, want %q", toolResults[0].Output, "hello [transformed]")
	}
}
