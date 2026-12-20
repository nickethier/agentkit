package router_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/provider/router"
)

// labeledCompleter records which backend was hit so tests can assert dispatch.
type labeledCompleter struct {
	label string
	saw   *string
}

func (c *labeledCompleter) Stream(ctx context.Context, params core.CompleteParams) (*core.StreamIter, error) {
	*c.saw = c.label
	return core.NewStreamIter(nil, core.CompleteResponse{}, nil), nil
}

func TestRouter_DispatchesByPrefix(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		want       string
		wantErr    bool
		wantErrSub string
	}{
		{name: "claude prefix routes to anthropic", model: "claude-haiku-4-5", want: "anthropic"},
		{name: "claude opus also matches claude prefix", model: "claude-opus-4-1-20250805", want: "anthropic"},
		{name: "gemini falls through to fallback", model: "gemini-2.5-flash", want: "fallback"},
		{name: "longest prefix wins", model: "claude-haiku-via-bedrock-x", want: "bedrock"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen string
			anthropicC := &labeledCompleter{label: "anthropic", saw: &seen}
			bedrockC := &labeledCompleter{label: "bedrock", saw: &seen}
			fallbackC := &labeledCompleter{label: "fallback", saw: &seen}

			r := router.New(map[string]core.Completer{
				"claude-":                  anthropicC,
				"claude-haiku-via-bedrock": bedrockC, // longer match wins for 4th case
			}, fallbackC)

			_, err := r.Stream(context.Background(), core.CompleteParams{Model: tt.model})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if seen != tt.want {
				t.Errorf("dispatched to %q, want %q", seen, tt.want)
			}
		})
	}
}

func TestRouter_NoMatchNoFallbackReturnsError(t *testing.T) {
	r := router.New(map[string]core.Completer{}, nil)
	_, err := r.Stream(context.Background(), core.CompleteParams{Model: "mystery-model"})
	if err == nil {
		t.Fatal("expected error for unknown model with no fallback, got nil")
	}
	if !errors.Is(err, router.ErrNoBackend) {
		t.Errorf("err = %v, want errors.Is(err, router.ErrNoBackend)", err)
	}
}

func TestRouter_NilBackendIsRejected(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic for nil backend, got none")
		}
	}()
	_ = router.New(map[string]core.Completer{"claude-": nil}, nil)
}
