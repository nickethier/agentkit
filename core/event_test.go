package core

import "testing"

func TestEventsImplementInterface(t *testing.T) {
	// Verify all event types satisfy the Event interface at compile time.
	var _ Event = &TextDelta{}
	var _ Event = &ThinkingDelta{}
	var _ Event = &ToolCallStart{}
	var _ Event = &ToolCallResult{}
	var _ Event = &TurnComplete{}
	var _ Event = &SessionStart{}
	var _ Event = &SessionEnd{}
	var _ Event = &Error{}
}
