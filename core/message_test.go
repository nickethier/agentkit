package core

import (
	"encoding/json"
	"testing"
)

func TestMessageContentBlockTypes(t *testing.T) {
	msg := Message{
		Role: RoleUser,
		Content: []ContentBlock{
			&TextBlock{Text: "hello"},
			&ToolCallBlock{ID: "tc-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
			&ToolResultBlock{ID: "tc-1", Output: "found foo", IsError: false},
		},
	}

	if msg.Role != RoleUser {
		t.Errorf("Role = %q, want %q", msg.Role, RoleUser)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("len(Content) = %d, want 3", len(msg.Content))
	}

	// Verify type assertions work.
	if _, ok := msg.Content[0].(*TextBlock); !ok {
		t.Errorf("Content[0] is %T, want *TextBlock", msg.Content[0])
	}
	if _, ok := msg.Content[1].(*ToolCallBlock); !ok {
		t.Errorf("Content[1] is %T, want *ToolCallBlock", msg.Content[1])
	}
	if _, ok := msg.Content[2].(*ToolResultBlock); !ok {
		t.Errorf("Content[2] is %T, want *ToolResultBlock", msg.Content[2])
	}
}

func TestToolResultBlockError(t *testing.T) {
	block := &ToolResultBlock{ID: "tc-1", Output: "denied", IsError: true}
	if !block.IsError {
		t.Error("expected IsError to be true")
	}
}
