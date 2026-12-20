package core

import (
	"context"
	"encoding/json"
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
