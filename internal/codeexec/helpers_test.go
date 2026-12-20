package codeexec

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nickethier/agentkit/core"
)

type noArgs struct{}

// plainTool returns output that is not JSON.
func plainTool() core.Tool {
	return core.NewTool("plain", "Returns plain text.", func(context.Context, noArgs) (string, error) {
		return "hello, not json", nil
	})
}

// rawTool returns its raw input, so tests can see what scripts send.
type rawTool struct{}

func (rawTool) Name() string            { return "echo-args" }
func (rawTool) Description() string     { return "Echoes its input." }
func (rawTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (rawTool) Execute(_ context.Context, in json.RawMessage) (string, error) {
	return string(in), nil
}

// namedTool is a tool with a given name, description, and schema that does
// nothing when executed.
type namedTool struct {
	name        string
	description string
	schema      string
}

func (n namedTool) Name() string        { return n.name }
func (n namedTool) Description() string { return n.description }
func (n namedTool) Schema() json.RawMessage {
	if n.schema == "" {
		return json.RawMessage(`{"type":"object"}`)
	}
	return json.RawMessage(n.schema)
}
func (namedTool) Execute(context.Context, json.RawMessage) (string, error) { return "", nil }

func bind(t *testing.T, tools ...core.Tool) []boundTool {
	t.Helper()
	b, err := bindTools(tools)
	if err != nil {
		t.Fatalf("bindTools: %v", err)
	}
	return b
}
