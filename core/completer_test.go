package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestCompleteParamsRetryJSON(t *testing.T) {
	for _, raw := range []string{`{}`, `{"max_retries":0}`, `{"max_retries":2}`} {
		t.Run(raw, func(t *testing.T) {
			var params CompleteParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw), &want); err != nil {
				t.Fatal(err)
			}
			if string(got["max_retries"]) != string(want["max_retries"]) {
				t.Fatalf("max_retries = %s, want %s", got["max_retries"], want["max_retries"])
			}
		})
	}
}

func TestCompleteParamsWithMaxRetries(t *testing.T) {
	original := CompleteParams{Model: "test", MaxTokens: 32}
	zero := original.WithMaxRetries(0)
	positive := zero.WithMaxRetries(2)
	if original.MaxRetries != nil {
		t.Fatal("helper changed original retry default")
	}
	if zero.MaxRetries == nil || *zero.MaxRetries != 0 {
		t.Fatal("zero retry override missing or changed by later copy")
	}
	if positive.MaxRetries == nil || *positive.MaxRetries != 2 {
		t.Fatal("positive retry override missing")
	}
	if positive.Model != "test" || positive.MaxTokens != 32 {
		t.Fatalf("helper lost request fields: %+v", positive)
	}
}

func TestStreamIterTextOnly(t *testing.T) {
	deltas := []Delta{
		&StreamTextDelta{Text: "hello "},
		&StreamTextDelta{Text: "world"},
	}
	resp := CompleteResponse{
		Content:    []ContentBlock{&TextBlock{Text: "hello world"}},
		StopReason: "end_turn",
		Usage:      Usage{InputTokens: 10, OutputTokens: 5},
	}
	iter := NewStreamIter(deltas, resp, nil)

	var texts []string
	for iter.Next() {
		if d, ok := iter.Value().(*StreamTextDelta); ok {
			texts = append(texts, d.Text)
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(texts) != 2 {
		t.Fatalf("got %d deltas, want 2", len(texts))
	}
	if texts[0] != "hello " || texts[1] != "world" {
		t.Errorf("texts = %v", texts)
	}

	got := iter.Response()
	if got.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", got.StopReason, "end_turn")
	}
	if got.Usage.InputTokens != 10 {
		t.Errorf("InputTokens = %d, want 10", got.Usage.InputTokens)
	}
}

func TestStreamIterWithToolCalls(t *testing.T) {
	resp := CompleteResponse{
		Content: []ContentBlock{
			&ToolCallBlock{ID: "tc-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
		},
		StopReason: "tool_use",
		Usage:      Usage{InputTokens: 10, OutputTokens: 5},
	}
	iter := NewStreamIter(nil, resp, nil)

	for iter.Next() {
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := iter.Response()
	if len(got.Content) != 1 {
		t.Fatalf("len(Content) = %d, want 1", len(got.Content))
	}
	tc, ok := got.Content[0].(*ToolCallBlock)
	if !ok {
		t.Fatalf("Content[0] is %T, want *ToolCallBlock", got.Content[0])
	}
	if tc.Name != "grep" {
		t.Errorf("Name = %q, want %q", tc.Name, "grep")
	}
}

func TestStreamIterError(t *testing.T) {
	iter := NewStreamIter(nil, CompleteResponse{}, fmt.Errorf("connection failed"))

	for iter.Next() {
		t.Fatal("Next() should return false when error is set")
	}
	if err := iter.Err(); err == nil {
		t.Fatal("expected error")
	}
}

type fakeCompleter struct {
	deltas []Delta
	resp   CompleteResponse
	err    error
}

func (f *fakeCompleter) Stream(_ context.Context, _ CompleteParams) (*StreamIter, error) {
	if f.err != nil {
		return nil, f.err
	}
	return NewStreamIter(f.deltas, f.resp, nil), nil
}

func TestFakeCompleterSatisfiesInterface(t *testing.T) {
	var c Completer = &fakeCompleter{
		resp: CompleteResponse{StopReason: "end_turn"},
	}
	iter, err := c.Stream(context.Background(), CompleteParams{})
	if err != nil {
		t.Fatal(err)
	}
	for iter.Next() {
	}
	if iter.Response().StopReason != "end_turn" {
		t.Error("wrong stop reason")
	}
}
