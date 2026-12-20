package core

import "encoding/json"

// Event is the sealed interface for all events emitted by the agent loop.
type Event interface {
	event() // unexported marker method — seals the interface
}

// TextDelta is emitted as text streams in from the model.
type TextDelta struct {
	Text string
}

// ThinkingDelta is emitted as extended thinking streams in.
type ThinkingDelta struct {
	Text string
}

// ToolCallStart is emitted when the model requests a tool call.
type ToolCallStart struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolCallResult is emitted after a tool finishes executing.
type ToolCallResult struct {
	ID     string
	Output string
	Err    error
}

// TurnComplete is emitted after each API round-trip.
type TurnComplete struct {
	StopReason string
	Usage      Usage
}

// Usage tracks token consumption for a completion request.
//
// InputTokens is the full prompt, including cached tokens, for every
// provider. The cache fields break out the cached portion of it.
//
// Complete distinguishes final reported usage (including explicit zero counts)
// from missing or provisional counts on interrupted attempts.
//
// CacheReadInputTokens and CacheCreationInputTokens are populated when the
// provider supports prompt caching. For providers that don't, both stay zero.
// Anthropic populates both. OpenAI-compat populates only CacheReadInputTokens
// (from prompt_tokens_details.cached_tokens) since OpenAI's auto-caching has
// no concept of an explicit cache write.
type Usage struct {
	InputTokens              int  `json:"input_tokens"`
	OutputTokens             int  `json:"output_tokens"`
	CacheReadInputTokens     int  `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int  `json:"cache_creation_input_tokens,omitempty"`
	Complete                 bool `json:"complete,omitempty"`
}

// SessionStart is emitted when the agent loop begins.
type SessionStart struct{}

// SessionEnd is emitted when the agent loop finishes.
type SessionEnd struct {
	TotalInputTokens  int
	TotalOutputTokens int
	TotalTurns        int
	Err               error
}

// Error is emitted when something goes wrong during the loop.
type Error struct {
	Err error
}

func (*TextDelta) event()      {}
func (*ThinkingDelta) event()  {}
func (*ToolCallStart) event()  {}
func (*ToolCallResult) event() {}
func (*TurnComplete) event()   {}
func (*SessionStart) event()   {}
func (*SessionEnd) event()     {}
func (*Error) event()          {}
