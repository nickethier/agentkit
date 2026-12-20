package core

import (
	"context"
	"testing"
	"time"
)

func TestStartReturnsSession(t *testing.T) {
	sess, err := Start(context.Background(), Config{
		Completer:    textCompleter("hello", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Hi",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if sess == nil {
		t.Fatal("Start returned nil session")
	}
	<-sess.Done()
}

func TestSessionEmitsStartAndEnd(t *testing.T) {
	sess, err := Start(context.Background(), Config{
		Completer:    textCompleter("hello", 10, 5),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Hi",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	var events []Event
	for evt := range sess.Events() {
		events = append(events, evt)
	}

	if len(events) == 0 {
		t.Fatal("no events received")
	}
	if _, ok := events[0].(*SessionStart); !ok {
		t.Errorf("first event is %T, want *SessionStart", events[0])
	}
	last := events[len(events)-1]
	if _, ok := last.(*SessionEnd); !ok {
		t.Errorf("last event is %T, want *SessionEnd", last)
	}
}

func TestSessionContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sess, err := Start(ctx, Config{
		Completer:    &blockingCompleter{},
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Hi",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	cancel()

	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not close within 2s after context cancellation")
	}
}

func TestSessionResult(t *testing.T) {
	sess, err := Start(context.Background(), Config{
		Completer:    textCompleter("hello", 15, 8),
		Model:        "test-model",
		SystemPrompt: "You are helpful.",
		Prompt:       "Hi",
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	for range sess.Events() {
	}

	result := sess.Result()
	if result.TotalTurns != 1 {
		t.Errorf("TotalTurns = %d, want 1", result.TotalTurns)
	}
	if result.Err != nil {
		t.Errorf("Err = %v, want nil", result.Err)
	}
	if result.TotalInputTokens <= 0 {
		t.Errorf("TotalInputTokens = %d, want > 0", result.TotalInputTokens)
	}
	if result.TotalOutputTokens <= 0 {
		t.Errorf("TotalOutputTokens = %d, want > 0", result.TotalOutputTokens)
	}
}
