package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nickethier/agentkit/core"
)

// extractText concatenates text content blocks from an MCP tool result.
// Non-text blocks (images, audio, etc.) are silently dropped.
func extractText(content []gomcp.Content) string {
	var parts []string
	for _, c := range content {
		if tc, ok := c.(*gomcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// toolEffects maps MCP tool annotations to declared effects:
//
//   - ReadOnly when readOnlyHint is true and destructiveHint is not
//     explicitly true. A tool claiming both is contradictory, so it declares
//     nothing.
//   - Idempotent when idempotentHint is true and readOnlyHint is false; MCP
//     defines idempotentHint only for tools that are not read-only.
//
// destructiveHint otherwise has no bearing on retry safety: an idempotent
// destructive update can be repeated. openWorldHint is ignored. Missing
// annotations declare nothing.
func toolEffects(a *gomcp.ToolAnnotations) core.ToolEffects {
	switch {
	case a == nil:
		return core.ToolEffects{}
	case a.ReadOnlyHint:
		return core.ToolEffects{ReadOnly: a.DestructiveHint == nil || !*a.DestructiveHint}
	default:
		return core.ToolEffects{Idempotent: a.IdempotentHint}
	}
}

// mcpTool adapts a single MCP server tool to the core.Tool interface.
type mcpTool struct {
	name        string
	description string
	schema      json.RawMessage
	toolName    string // original MCP tool name (for CallTool)
	client      *Client
}

func (t *mcpTool) Name() string            { return t.name }
func (t *mcpTool) Description() string     { return t.description }
func (t *mcpTool) Schema() json.RawMessage { return t.schema }

func (t *mcpTool) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(input, &args); err != nil {
		return "", fmt.Errorf("mcp tool %s: unmarshal args: %w", t.name, err)
	}

	result, err := t.client.callTool(ctx, &gomcp.CallToolParams{
		Name:      t.toolName,
		Arguments: args,
	})
	if err != nil {
		return "", fmt.Errorf("mcp tool %s: %w", t.name, err)
	}

	text := extractText(result.Content)
	if result.IsError {
		return "", fmt.Errorf("mcp tool %s: %s", t.name, text)
	}
	return text, nil
}

// adaptTools converts MCP tools to core.Tool implementations. When the
// client's server is configured with TrustEffectHints, each tool declares
// the effects its annotations map to.
func adaptTools(client *Client, mcpTools []*gomcp.Tool) []core.Tool {
	tools := make([]core.Tool, len(mcpTools))
	for i, t := range mcpTools {
		schema, err := json.Marshal(t.InputSchema)
		if err != nil {
			schema = []byte(`{"type":"object"}`)
		}
		var tool core.Tool = &mcpTool{
			name:        t.Name,
			description: t.Description,
			schema:      schema,
			toolName:    t.Name,
			client:      client,
		}
		if fx := toolEffects(t.Annotations); client.cfg.TrustEffectHints && fx != (core.ToolEffects{}) {
			tool = core.WithEffects(tool, fx)
		}
		tools[i] = tool
	}
	return tools
}
