package agentkit

import "github.com/nickethier/agentkit/core"

// Event is the sealed interface for all agent-level events.
type Event interface {
	event()
}

// TextDelta wraps core.TextDelta with session context.
type TextDelta struct {
	SessionID string
	core.TextDelta
}

// ThinkingDelta wraps core.ThinkingDelta with session context.
type ThinkingDelta struct {
	SessionID string
	core.ThinkingDelta
}

// ToolCallStart wraps core.ToolCallStart with session context.
type ToolCallStart struct {
	SessionID string
	core.ToolCallStart
}

// ToolCallResult wraps core.ToolCallResult with session context.
type ToolCallResult struct {
	SessionID string
	core.ToolCallResult
}

// TurnComplete wraps core.TurnComplete with session context.
type TurnComplete struct {
	SessionID string
	core.TurnComplete
}

// Error wraps core.Error with session context.
type Error struct {
	SessionID string
	core.Error
}

func (*TextDelta) event()      {}
func (*ThinkingDelta) event()  {}
func (*ToolCallStart) event()  {}
func (*ToolCallResult) event() {}
func (*TurnComplete) event()   {}
func (*Error) event()          {}
