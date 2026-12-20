package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Completer abstracts an LLM completion backend.
type Completer interface {
	Stream(ctx context.Context, params CompleteParams) (*StreamIter, error)
}

// CompleteParams holds the inputs for a completion request.
type CompleteParams struct {
	Model        string    `json:"model"`
	SystemPrompt string    `json:"system_prompt"`
	Messages     []Message `json:"messages"`
	Tools        []ToolDef `json:"tools,omitempty"`
	MaxTokens    int       `json:"max_tokens"`
	// MaxRetries bounds SDK retries after the initial request. Nil keeps the
	// provider's default; zero disables retries. Values must be nonnegative.
	// This does not control retries inside an HTTP transport.
	MaxRetries *int `json:"max_retries,omitempty"`
	// ReasoningEffort uses the provider-agnostic vocabulary
	// (off/minimal/low/medium/high/xhigh/max); empty selects the provider default.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// WithMaxRetries returns a copy with an explicit SDK retry limit.
func (p CompleteParams) WithMaxRetries(maxRetries int) CompleteParams {
	p.MaxRetries = &maxRetries
	return p
}

// ToolDef is a provider-agnostic tool definition.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// CompleteResponse is the accumulated result after a stream ends.
type CompleteResponse struct {
	Content    []ContentBlock
	StopReason string
	Usage      Usage
	Replay     *ReplayData
}

// Complete runs a single model turn through completer without executing tools
// or continuing the conversation. It drains the stream iterator, checks both
// Stream and iterator errors, honors ctx cancellation, and enforces the
// single-turn completion contract: only a validated, successful turn returns
// executable tool calls. On error, Content and Replay are withheld while any
// reported Usage is preserved.
func Complete(ctx context.Context, completer Completer, params CompleteParams) (CompleteResponse, error) {
	if completer == nil {
		return CompleteResponse{}, errors.New("core: completer is required")
	}
	if err := ctx.Err(); err != nil {
		return CompleteResponse{}, err
	}
	iter, err := completer.Stream(ctx, params)
	if err != nil {
		return CompleteResponse{}, err
	}
	if iter == nil {
		return CompleteResponse{}, &CompletionError{
			Kind:    KindInterrupted,
			Message: "completer returned nil stream iterator",
		}
	}
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return CompleteResponse{Usage: iter.Response().Usage}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return CompleteResponse{Usage: iter.Response().Usage}, err
	}
	resp := iter.Response()
	if err := iter.Err(); err != nil {
		return CompleteResponse{Usage: resp.Usage}, err
	}
	if err := validateCompleteResponse(resp); err != nil {
		return CompleteResponse{Usage: resp.Usage}, err
	}
	return resp, nil
}

func validateCompleteResponse(resp CompleteResponse) error {
	switch resp.StopReason {
	case "":
		return &CompletionError{
			Kind:    KindInterrupted,
			Message: "completion ended without a stop reason",
		}
	case "pause_turn":
		return &CompletionError{
			Kind:    KindInterrupted,
			Code:    resp.StopReason,
			Message: "completion paused before finishing turn",
		}
	case "max_tokens", "max_output_tokens", "length", "model_context_window_exceeded", "response_size_exceeded":
		return &CompletionError{
			Kind:    KindTokenLimit,
			Code:    resp.StopReason,
			Message: fmt.Sprintf("completion stopped with %s", resp.StopReason),
		}
	case "refusal", "content_filter":
		return &CompletionError{
			Kind:    KindRejected,
			Code:    resp.StopReason,
			Message: fmt.Sprintf("completion rejected with %s", resp.StopReason),
		}
	case "end_turn", "stop", "stop_sequence", "tool_use":
		// Allowed successful terminal stop reasons.
	default:
		return &CompletionError{
			Kind:    KindUnsupportedOutput,
			Code:    resp.StopReason,
			Message: fmt.Sprintf("unsupported stop reason %q", resp.StopReason),
		}
	}

	seenIDs := make(map[string]struct{})
	toolCalls := 0
	for _, block := range resp.Content {
		tc, ok := block.(*ToolCallBlock)
		if !ok {
			continue
		}
		toolCalls++
		if tc.ID == "" || tc.Name == "" {
			return &CompletionError{
				Kind:    KindInvalidProposal,
				Message: "tool call missing id or name",
			}
		}
		if _, dup := seenIDs[tc.ID]; dup {
			return &CompletionError{
				Kind:    KindInvalidProposal,
				Message: fmt.Sprintf("duplicate tool call id %q", tc.ID),
			}
		}
		seenIDs[tc.ID] = struct{}{}
		if !isJSONObject(tc.Input) {
			return &CompletionError{
				Kind:    KindInvalidProposal,
				Message: fmt.Sprintf("tool call %q input must be a JSON object", tc.Name),
			}
		}
	}

	if resp.StopReason == "tool_use" && toolCalls == 0 {
		return &CompletionError{
			Kind:    KindInvalidProposal,
			Code:    resp.StopReason,
			Message: "tool_use stop reason without any tool calls",
		}
	}
	if resp.StopReason != "tool_use" && toolCalls > 0 {
		return &CompletionError{
			Kind:    KindInvalidProposal,
			Code:    resp.StopReason,
			Message: fmt.Sprintf("unexpected tool calls with stop reason %q", resp.StopReason),
		}
	}
	return nil
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	return json.Valid(trimmed)
}

// Delta is a sealed interface for streaming events from the provider.
type Delta interface {
	delta() // unexported marker — seals the interface
}

// StreamTextDelta is emitted as text streams in from the model.
type StreamTextDelta struct {
	Text string
}

// StreamThinkingDelta is emitted as extended thinking streams in.
type StreamThinkingDelta struct {
	Text string
}

func (*StreamTextDelta) delta()     {}
func (*StreamThinkingDelta) delta() {}

// StreamIter iterates over deltas from a streaming completion.
type StreamIter struct {
	deltas []Delta
	idx    int
	resp   CompleteResponse
	err    error
}

// NewStreamIter creates a StreamIter from a slice of deltas and a final response.
// Provider implementations and tests use this constructor.
func NewStreamIter(deltas []Delta, resp CompleteResponse, err error) *StreamIter {
	return &StreamIter{deltas: deltas, resp: resp, err: err}
}

// Next advances the iterator. Returns false when no more deltas remain or
// an error occurred.
func (s *StreamIter) Next() bool {
	if s.err != nil {
		return false
	}
	if s.idx >= len(s.deltas) {
		return false
	}
	s.idx++
	return true
}

// Value returns the current delta. Only valid after Next() returns true.
func (s *StreamIter) Value() Delta {
	return s.deltas[s.idx-1]
}

// Err returns the error that stopped iteration, if any.
func (s *StreamIter) Err() error {
	return s.err
}

// Response returns the accumulated response. Only valid after Next() returns false.
func (s *StreamIter) Response() CompleteResponse {
	return s.resp
}
