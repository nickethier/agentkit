package core

import (
	"encoding/json"
	"testing"
)

func TestMessageJSONRoundtrip(t *testing.T) {
	msg := Message{
		Role: RoleAssistant,
		Content: []ContentBlock{
			&TextBlock{Text: "hello"},
			&ToolCallBlock{ID: "call-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got Message
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if got.Role != msg.Role {
		t.Errorf("Role = %q, want %q", got.Role, msg.Role)
	}
	if len(got.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(got.Content))
	}

	tb, ok := got.Content[0].(*TextBlock)
	if !ok {
		t.Fatalf("Content[0] is %T, want *TextBlock", got.Content[0])
	}
	if tb.Text != "hello" {
		t.Errorf("Text = %q, want %q", tb.Text, "hello")
	}

	tc, ok := got.Content[1].(*ToolCallBlock)
	if !ok {
		t.Fatalf("Content[1] is %T, want *ToolCallBlock", got.Content[1])
	}
	if tc.ID != "call-1" || tc.Name != "grep" {
		t.Errorf("ToolCall = {%s, %s}, want {call-1, grep}", tc.ID, tc.Name)
	}
}

func TestMessageJSONToolResult(t *testing.T) {
	msg := Message{
		Role: RoleUser,
		Content: []ContentBlock{
			&ToolResultBlock{ID: "call-1", Output: "found it", IsError: false},
			&ToolResultBlock{ID: "call-2", Output: "not found", IsError: true},
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got Message
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if len(got.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2", len(got.Content))
	}
	tr, ok := got.Content[1].(*ToolResultBlock)
	if !ok {
		t.Fatalf("Content[1] is %T, want *ToolResultBlock", got.Content[1])
	}
	if !tr.IsError {
		t.Error("expected IsError=true")
	}
}

func TestCompleteResponseJSONRoundtrip(t *testing.T) {
	resp := CompleteResponse{
		Content:    []ContentBlock{&TextBlock{Text: "done"}},
		StopReason: "end_turn",
		Usage:      Usage{InputTokens: 100, OutputTokens: 50},
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got CompleteResponse
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if got.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", got.StopReason, "end_turn")
	}
	if got.Usage.InputTokens != 100 || got.Usage.OutputTokens != 50 {
		t.Errorf("Usage = %+v, want {100, 50}", got.Usage)
	}
	if len(got.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1", len(got.Content))
	}
	tb, ok := got.Content[0].(*TextBlock)
	if !ok {
		t.Fatalf("Content[0] is %T, want *TextBlock", got.Content[0])
	}
	if tb.Text != "done" {
		t.Errorf("Text = %q, want %q", tb.Text, "done")
	}
}

func TestCompleteParamsJSONRoundtrip(t *testing.T) {
	params := CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
		SystemPrompt: "be helpful",
		Messages: []Message{
			{Role: RoleUser, Content: []ContentBlock{&TextBlock{Text: "hi"}}},
		},
		Tools: []ToolDef{
			{Name: "grep", Description: "search", Schema: json.RawMessage(`{"type":"object"}`)},
		},
		MaxTokens: 1024,
	}

	data, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got CompleteParams
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if got.Model != params.Model {
		t.Errorf("Model = %q, want %q", got.Model, params.Model)
	}
	if len(got.Messages) != 1 {
		t.Fatalf("len(Messages) = %d, want 1", len(got.Messages))
	}
	if len(got.Tools) != 1 {
		t.Fatalf("len(Tools) = %d, want 1", len(got.Tools))
	}
}
