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
