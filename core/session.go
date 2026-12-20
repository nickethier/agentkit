package core

import (
	"context"
	"errors"
	"sync"
)

// Config holds the parameters needed to start an agent session.
type Config struct {
	Completer    Completer // LLM completion backend
	Model        string    // model ID
	SystemPrompt string    // system prompt
	Prompt       string    // initial user message
	Tools        []Tool    // available tools
	Hooks        []Hook    // middleware chain
	MaxTokens    int       // max tokens per response
}

// Session is a handle to a running agent loop. It exposes an event stream,
// a channel to inject follow-up user messages, and a done signal.
type Session struct {
	events chan Event
	userCh chan string
	done   chan struct{}
	mu     sync.Mutex
	result *SessionEnd
}

// Events returns a read-only channel that emits events from the agent loop.
// The channel is closed when the session ends.
func (s *Session) Events() <-chan Event { return s.events }

// Send injects a user message into the conversation. Messages are picked up
// between tool-result rounds — they are not guaranteed to be delivered if the
// loop ends before processing them.
func (s *Session) Send(msg string) {
	select {
	case s.userCh <- msg:
	case <-s.done:
	}
}

// Done returns a channel that is closed when the session finishes.
func (s *Session) Done() <-chan struct{} { return s.done }

// Result returns the final SessionEnd event. Only valid after Done() closes.
func (s *Session) Result() SessionEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.result == nil {
		return SessionEnd{}
	}
	return *s.result
}

// Start creates a new Session, launches the agentic loop in a goroutine, and
// returns the session handle.
func Start(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.Completer == nil {
		return nil, errors.New("core: completer is required")
	}
	if cfg.Model == "" {
		return nil, errors.New("core: model is required")
	}
	s := &Session{
		events: make(chan Event, 64),
		userCh: make(chan string, 8),
		done:   make(chan struct{}),
	}
	go s.run(ctx, cfg)
	return s, nil
}
