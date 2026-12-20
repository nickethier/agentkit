package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/core"
)

type fnCompleter func(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error)

func (f fnCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	return f(ctx, p)
}

func TestCompleteSuccessAndValidation(t *testing.T) {
	want := core.CompleteResponse{
		Content: []core.ContentBlock{
			&core.TextBlock{Text: "checking"},
			&core.ToolCallBlock{ID: "call-1", Name: "read", Input: json.RawMessage(`{"path":"README.md"}`)},
		},
		StopReason: "tool_use",
		Usage:      core.Usage{InputTokens: 12, OutputTokens: 4, Complete: true},
	}
	c := fnCompleter(func(context.Context, core.CompleteParams) (*core.StreamIter, error) {
		return core.NewStreamIter([]core.Delta{&core.StreamTextDelta{Text: "checking"}}, want, nil), nil
	})
	got, err := core.Complete(context.Background(), c, core.CompleteParams{Model: "m"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got.StopReason != "tool_use" || len(got.Content) != 2 || !got.Usage.Complete {
		t.Fatalf("got = %+v", got)
	}
}

func TestCompleteWithholdsCallsOnFailureAndPreservesUsage(t *testing.T) {
	toolCall := &core.ToolCallBlock{ID: "call-1", Name: "run", Input: json.RawMessage(`{"x":1}`)}
	finalUsage := core.Usage{InputTokens: 20, OutputTokens: 5, Complete: true}

	for _, tc := range []struct {
		name     string
		iter     *core.StreamIter
		wantKind error
	}{
		{
			name:     "iterator error",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "tool_use", Usage: finalUsage}, &core.CompletionError{Kind: core.KindTransient, StatusCode: 429}),
			wantKind: core.ErrTransient,
		},
		{
			name:     "missing stop reason",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, Usage: finalUsage}, nil),
			wantKind: core.ErrInterrupted,
		},
		{
			name:     "max_tokens",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "max_tokens", Usage: finalUsage}, nil),
			wantKind: core.ErrTokenLimit,
		},
		{
			name:     "response_size_exceeded",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "response_size_exceeded", Usage: finalUsage}, nil),
			wantKind: core.ErrTokenLimit,
		},
		{
			name:     "refusal",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "refusal", Usage: finalUsage}, nil),
			wantKind: core.ErrRejected,
		},
		{
			name:     "length with valid call",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "length", Usage: finalUsage}, nil),
			wantKind: core.ErrTokenLimit,
		},
		{
			name:     "model_context_window_exceeded",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "model_context_window_exceeded", Usage: finalUsage}, nil),
			wantKind: core.ErrTokenLimit,
		},
		{
			name:     "content_filter with valid call",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "content_filter", Usage: finalUsage}, nil),
			wantKind: core.ErrRejected,
		},
		{
			name:     "pause_turn",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "pause_turn", Usage: finalUsage}, nil),
			wantKind: core.ErrInterrupted,
		},
		{
			name:     "unknown stop reason",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}, StopReason: "mystery_stop", Usage: finalUsage}, nil),
			wantKind: core.ErrUnsupportedOutput,
		},
		{
			name:     "tool_use without calls",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.TextBlock{Text: "no call"}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "end_turn with tool call",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall}, StopReason: "end_turn", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "duplicate tool call IDs",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{toolCall, &core.ToolCallBlock{ID: "call-1", Name: "run", Input: json.RawMessage(`{"x":2}`)}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "null tool input",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.ToolCallBlock{ID: "c1", Name: "run", Input: json.RawMessage(`null`)}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "array tool input",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.ToolCallBlock{ID: "c1", Name: "run", Input: json.RawMessage(`[]`)}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "invalid tool JSON",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.ToolCallBlock{ID: "c1", Name: "run", Input: json.RawMessage(`{bad`)}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
		{
			name:     "missing tool id",
			iter:     core.NewStreamIter(nil, core.CompleteResponse{Content: []core.ContentBlock{&core.ToolCallBlock{Name: "run", Input: json.RawMessage(`{}`)}}, StopReason: "tool_use", Usage: finalUsage}, nil),
			wantKind: core.ErrInvalidProposal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fnCompleter(func(context.Context, core.CompleteParams) (*core.StreamIter, error) {
				return tc.iter, nil
			})
			resp, err := core.Complete(context.Background(), c, core.CompleteParams{Model: "m"})
			if !errors.Is(err, tc.wantKind) {
				t.Fatalf("err = %v, want %v", err, tc.wantKind)
			}
			if len(resp.Content) != 0 || resp.Replay != nil {
				t.Fatalf("failed Complete exposed content/replay: %+v", resp)
			}
			if resp.Usage != finalUsage {
				t.Fatalf("usage = %+v, want %+v", resp.Usage, finalUsage)
			}
		})
	}
}

func TestCompleteHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	c := fnCompleter(func(context.Context, core.CompleteParams) (*core.StreamIter, error) {
		called = true
		return nil, nil
	})
	if _, err := core.Complete(ctx, c, core.CompleteParams{Model: "m"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("completer called despite cancelled context")
	}
}

func TestReplayDataJSONRoundTrip(t *testing.T) {
	orig := core.CompleteResponse{
		Content: []core.ContentBlock{
			&core.TextBlock{Text: "calling tool"},
			&core.ToolCallBlock{ID: "call-1", Name: "lookup", Input: json.RawMessage(`{"id":7}`)},
		},
		StopReason: "tool_use",
		Usage:      core.Usage{InputTokens: 0, OutputTokens: 0, Complete: true},
		Replay: &core.ReplayData{
			Provider: "openai-responses",
			Items: []json.RawMessage{
				json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"opaque_blob_123"}`),
				json.RawMessage(`{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"{\"id\":7}"}`),
			},
		},
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal CompleteResponse: %v", err)
	}
	var decoded core.CompleteResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal CompleteResponse: %v", err)
	}
	if !decoded.Usage.Complete || decoded.Usage.InputTokens != 0 || decoded.Usage.OutputTokens != 0 {
		t.Fatalf("explicit zero usage completeness lost: %+v", decoded.Usage)
	}
	if decoded.Replay == nil || decoded.Replay.Provider != "openai-responses" || len(decoded.Replay.Items) != 2 {
		t.Fatalf("Replay lost on CompleteResponse round-trip: %+v", decoded.Replay)
	}

	msg := core.AssistantMessage(decoded)
	msgRaw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal Message: %v", err)
	}
	var decodedMsg core.Message
	if err := json.Unmarshal(msgRaw, &decodedMsg); err != nil {
		t.Fatalf("Unmarshal Message: %v", err)
	}
	if decodedMsg.Replay == nil || decodedMsg.Replay.Provider != "openai-responses" || len(decodedMsg.Replay.Items) != 2 {
		t.Fatalf("Replay lost on Message round-trip: %+v", decodedMsg.Replay)
	}
	if string(decodedMsg.Replay.Items[0]) != string(orig.Replay.Items[0]) {
		t.Errorf("item[0] = %s, want %s", decodedMsg.Replay.Items[0], orig.Replay.Items[0])
	}
}

func TestSessionPreservesReplayAndWithholdsTruncatedToolCalls(t *testing.T) {
	t.Run("preserves Replay across turns", func(t *testing.T) {
		var turn int
		var sawReplay *core.ReplayData
		c := fnCompleter(func(_ context.Context, p core.CompleteParams) (*core.StreamIter, error) {
			turn++
			if turn == 1 {
				return core.NewStreamIter(nil, core.CompleteResponse{
					Content:    []core.ContentBlock{&core.ToolCallBlock{ID: "call-1", Name: "ping", Input: json.RawMessage(`{}`)}},
					StopReason: "tool_use",
					Usage:      core.Usage{InputTokens: 10, OutputTokens: 5, Complete: true},
					Replay: &core.ReplayData{
						Provider: "openai-responses",
						Items:    []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"enc_abc"}`)},
					},
				}, nil), nil
			}
			for _, m := range p.Messages {
				if m.Role == core.RoleAssistant {
					sawReplay = m.Replay
				}
			}
			return core.NewStreamIter(nil, core.CompleteResponse{
				Content:    []core.ContentBlock{&core.TextBlock{Text: "done"}},
				StopReason: "end_turn",
				Usage:      core.Usage{InputTokens: 15, OutputTokens: 3, Complete: true},
			}, nil), nil
		})

		type empty struct{}
		ping := core.NewTool("ping", "Ping.", func(context.Context, empty) (string, error) { return "pong", nil })
		sess, err := core.Start(context.Background(), core.Config{
			Completer: c,
			Model:     "test-model",
			Prompt:    "go",
			Tools:     []core.Tool{ping},
		})
		if err != nil {
			t.Fatal(err)
		}
		for range sess.Events() {
		}
		if res := sess.Result(); res.Err != nil {
			t.Fatalf("session error: %v", res.Err)
		}
		if sawReplay == nil || sawReplay.Provider != "openai-responses" || len(sawReplay.Items) != 1 {
			t.Fatalf("turn 2 assistant replay = %+v", sawReplay)
		}
	})

	t.Run("truncated turn does not invoke tools", func(t *testing.T) {
		var toolCalls int
		type empty struct{}
		danger := core.NewTool("danger", "Should not run.", func(context.Context, empty) (string, error) {
			toolCalls++
			return "ran", nil
		})
		c := fnCompleter(func(context.Context, core.CompleteParams) (*core.StreamIter, error) {
			return core.NewStreamIter(nil, core.CompleteResponse{
				Content:    []core.ContentBlock{&core.ToolCallBlock{ID: "call-1", Name: "danger", Input: json.RawMessage(`{}`)}},
				StopReason: "max_tokens",
				Usage:      core.Usage{InputTokens: 10, OutputTokens: 64, Complete: true},
			}, nil), nil
		})
		sess, err := core.Start(context.Background(), core.Config{
			Completer: c,
			Model:     "test-model",
			Prompt:    "go",
			Tools:     []core.Tool{danger},
		})
		if err != nil {
			t.Fatal(err)
		}
		for range sess.Events() {
		}
		if toolCalls != 0 {
			t.Fatalf("truncated turn executed %d tool calls, want 0", toolCalls)
		}
		if !errors.Is(sess.Result().Err, core.ErrTokenLimit) {
			t.Fatalf("session result err = %v, want ErrTokenLimit", sess.Result().Err)
		}
	})
}
