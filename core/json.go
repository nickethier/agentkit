package core

import (
	"encoding/json"
	"fmt"
)

// contentBlockJSON is the wire representation of a ContentBlock with a type discriminator.
type contentBlockJSON struct {
	Type    string          `json:"type"`
	Text    string          `json:"text,omitempty"`
	ID      string          `json:"id,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	Output  string          `json:"output,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

func marshalContentBlock(b ContentBlock) (json.RawMessage, error) {
	switch v := b.(type) {
	case *TextBlock:
		return json.Marshal(contentBlockJSON{Type: "text", Text: v.Text})
	case *ToolCallBlock:
		return json.Marshal(contentBlockJSON{Type: "tool_call", ID: v.ID, Name: v.Name, Input: v.Input})
	case *ToolResultBlock:
		return json.Marshal(contentBlockJSON{Type: "tool_result", ID: v.ID, Output: v.Output, IsError: v.IsError})
	default:
		return nil, fmt.Errorf("unknown content block type: %T", b)
	}
}

func unmarshalContentBlock(data json.RawMessage) (ContentBlock, error) {
	var raw contentBlockJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	switch raw.Type {
	case "text":
		return &TextBlock{Text: raw.Text}, nil
	case "tool_call":
		return &ToolCallBlock{ID: raw.ID, Name: raw.Name, Input: raw.Input}, nil
	case "tool_result":
		return &ToolResultBlock{ID: raw.ID, Output: raw.Output, IsError: raw.IsError}, nil
	default:
		return nil, fmt.Errorf("unknown content block type: %q", raw.Type)
	}
}

func marshalContentBlocks(blocks []ContentBlock) ([]json.RawMessage, error) {
	raw := make([]json.RawMessage, len(blocks))
	for i, b := range blocks {
		data, err := marshalContentBlock(b)
		if err != nil {
			return nil, err
		}
		raw[i] = data
	}
	return raw, nil
}

func unmarshalContentBlocks(raw []json.RawMessage) ([]ContentBlock, error) {
	blocks := make([]ContentBlock, len(raw))
	for i, data := range raw {
		b, err := unmarshalContentBlock(data)
		if err != nil {
			return nil, err
		}
		blocks[i] = b
	}
	return blocks, nil
}

// MarshalJSON implements json.Marshaler for Message.
func (m Message) MarshalJSON() ([]byte, error) {
	raw, err := marshalContentBlocks(m.Content)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Role    Role              `json:"role"`
		Content []json.RawMessage `json:"content"`
		Replay  *ReplayData       `json:"replay,omitempty"`
	}{Role: m.Role, Content: raw, Replay: m.Replay})
}

// UnmarshalJSON implements json.Unmarshaler for Message.
func (m *Message) UnmarshalJSON(data []byte) error {
	var wire struct {
		Role    Role              `json:"role"`
		Content []json.RawMessage `json:"content"`
		Replay  *ReplayData       `json:"replay,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	blocks, err := unmarshalContentBlocks(wire.Content)
	if err != nil {
		return err
	}
	m.Role = wire.Role
	m.Content = blocks
	m.Replay = wire.Replay
	return nil
}

// MarshalJSON implements json.Marshaler for CompleteResponse.
func (r CompleteResponse) MarshalJSON() ([]byte, error) {
	raw, err := marshalContentBlocks(r.Content)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Content    []json.RawMessage `json:"content"`
		StopReason string            `json:"stop_reason"`
		Usage      Usage             `json:"usage"`
		Replay     *ReplayData       `json:"replay,omitempty"`
	}{Content: raw, StopReason: r.StopReason, Usage: r.Usage, Replay: r.Replay})
}

// UnmarshalJSON implements json.Unmarshaler for CompleteResponse.
func (r *CompleteResponse) UnmarshalJSON(data []byte) error {
	var wire struct {
		Content    []json.RawMessage `json:"content"`
		StopReason string            `json:"stop_reason"`
		Usage      Usage             `json:"usage"`
		Replay     *ReplayData       `json:"replay,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	blocks, err := unmarshalContentBlocks(wire.Content)
	if err != nil {
		return err
	}
	r.Content = blocks
	r.StopReason = wire.StopReason
	r.Usage = wire.Usage
	r.Replay = wire.Replay
	return nil
}
