package agentkit

import (
	"testing"

	"github.com/nickethier/agentkit/core"
)

func TestEventsImplementInterface(t *testing.T) {
	var _ Event = &TextDelta{}
	var _ Event = &ThinkingDelta{}
	var _ Event = &ToolCallStart{}
	var _ Event = &ToolCallResult{}
	var _ Event = &TurnComplete{}
	var _ Event = &Error{}
}

func TestTextDeltaEmbedsCore(t *testing.T) {
	e := &TextDelta{
		SessionID: "sess-1",
		TextDelta: core.TextDelta{Text: "hello"},
	}
	if e.SessionID != "sess-1" {
		t.Errorf("SessionID = %q, want %q", e.SessionID, "sess-1")
	}
	if e.Text != "hello" {
		t.Errorf("Text = %q, want %q", e.Text, "hello")
	}
}

func TestToolCallStartEmbedsCore(t *testing.T) {
	e := &ToolCallStart{
		SessionID:     "sess-1",
		ToolCallStart: core.ToolCallStart{ID: "tc_1", Name: "bash"},
	}
	if e.Name != "bash" {
		t.Errorf("Name = %q, want %q", e.Name, "bash")
	}
}

func TestTurnCompleteEmbedsCore(t *testing.T) {
	e := &TurnComplete{
		SessionID:    "sess-1",
		TurnComplete: core.TurnComplete{StopReason: "end_turn", Usage: core.Usage{InputTokens: 10, OutputTokens: 5}},
	}
	if e.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", e.StopReason, "end_turn")
	}
	if e.Usage.InputTokens != 10 {
		t.Errorf("InputTokens = %d, want 10", e.Usage.InputTokens)
	}
}
