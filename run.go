package agentkit

import (
	"context"
	"sync"

	"github.com/nickethier/agentkit/core"
)

// RunStats holds usage statistics for a Run.
type RunStats struct {
	TotalInputTokens  int
	TotalOutputTokens int
	TotalTurns        int
}

// Run is the agent-level session handle. It wraps a core.Session and provides
// agent-level events with SessionID context.
type Run struct {
	sessionID string
	sess      *core.Session
	events    chan Event

	mu    sync.Mutex
	stats RunStats
}

func newRun(ctx context.Context, id string, sess *core.Session) *Run {
	r := &Run{
		sessionID: id,
		sess:      sess,
		events:    make(chan Event, 64),
	}
	go r.forward(ctx)
	return r
}

// ID returns this run's session identifier.
func (r *Run) ID() string {
	return r.sessionID
}

// Events returns a channel of agent-level events. The channel closes when
// the underlying core session ends.
func (r *Run) Events() <-chan Event {
	return r.events
}

// Done returns a channel that is closed when the underlying session finishes.
func (r *Run) Done() <-chan struct{} {
	return r.sess.Done()
}

// Result returns the final SessionEnd event. Only valid after Done() closes.
func (r *Run) Result() core.SessionEnd {
	return r.sess.Result()
}

// Send injects a user message into the conversation.
func (r *Run) Send(ctx context.Context, msg string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		r.sess.Send(msg)
		return nil
	}
}

// Stats returns current usage statistics.
func (r *Run) Stats() RunStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// forward consumes core events, wraps them with SessionID, and forwards to
// the agent-level event channel.
func (r *Run) forward(ctx context.Context) {
	defer close(r.events)
	for coreEvt := range r.sess.Events() {
		agentEvt := r.wrap(coreEvt)
		if agentEvt == nil {
			continue
		}
		select {
		case r.events <- agentEvt:
		case <-ctx.Done():
			return
		}
	}
}

// wrap converts a core event to an agent event with SessionID.
func (r *Run) wrap(evt core.Event) Event {
	switch v := evt.(type) {
	case *core.TextDelta:
		return &TextDelta{SessionID: r.sessionID, TextDelta: *v}
	case *core.ThinkingDelta:
		return &ThinkingDelta{SessionID: r.sessionID, ThinkingDelta: *v}
	case *core.ToolCallStart:
		return &ToolCallStart{SessionID: r.sessionID, ToolCallStart: *v}
	case *core.ToolCallResult:
		return &ToolCallResult{SessionID: r.sessionID, ToolCallResult: *v}
	case *core.TurnComplete:
		r.mu.Lock()
		r.stats.TotalInputTokens += v.Usage.InputTokens
		r.stats.TotalOutputTokens += v.Usage.OutputTokens
		r.stats.TotalTurns++
		r.mu.Unlock()
		return &TurnComplete{SessionID: r.sessionID, TurnComplete: *v}
	case *core.Error:
		return &Error{SessionID: r.sessionID, Error: *v}
	case *core.SessionStart, *core.SessionEnd:
		// Consumed internally, not forwarded
		return nil
	default:
		return nil
	}
}
