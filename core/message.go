package core

import "encoding/json"

// Role identifies the sender of a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ContentBlock is a sealed interface for message content.
// Each block type carries only the fields relevant to it.
type ContentBlock interface {
	contentBlock() // unexported marker — seals the interface
}

// TextBlock is a plain text content block.
type TextBlock struct {
	Text string
}

// ToolCallBlock is a tool invocation requested by the model.
type ToolCallBlock struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResultBlock is the result of executing a tool call.
type ToolResultBlock struct {
	ID      string
	Output  string
	IsError bool
}

func (*TextBlock) contentBlock()       {}
func (*ToolCallBlock) contentBlock()   {}
func (*ToolResultBlock) contentBlock() {}

// ReplayData carries optional provider-tagged opaque replay state for an
// assistant turn (for example, OpenAI Responses reasoning items with
// encrypted_content when store=false). Adapters validate Provider before
// replaying Items and reject mismatched provider data.
type ReplayData struct {
	Provider string            `json:"provider"`
	Items    []json.RawMessage `json:"items,omitempty"`
}

// Message is a single message in a conversation.
type Message struct {
	Role    Role
	Content []ContentBlock
	Replay  *ReplayData
}

// AssistantMessage builds a Message from a CompleteResponse, preserving any
// provider-tagged replay data.
func AssistantMessage(resp CompleteResponse) Message {
	return Message{
		Role:    RoleAssistant,
		Content: resp.Content,
		Replay:  resp.Replay,
	}
}

// ToolResultMessage builds a user-role Message containing tool results.
func ToolResultMessage(results []*ToolResultBlock) Message {
	blocks := make([]ContentBlock, len(results))
	for i, r := range results {
		blocks[i] = r
	}
	return Message{Role: RoleUser, Content: blocks}
}
