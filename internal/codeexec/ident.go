package codeexec

import (
	"fmt"
	"strings"

	"github.com/nickethier/agentkit/core"
)

// boundTool is a tool together with the identifier scripts call it by.
type boundTool struct {
	id   string
	tool core.Tool
}

// jsIdent returns the identifier a script uses for a tool: every character
// outside [A-Za-z0-9_$] becomes '_', and a leading digit gets a '_' prefix.
func jsIdent(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '_' || r == '$' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	id := b.String()
	if id == "" || (id[0] >= '0' && id[0] <= '9') {
		id = "_" + id
	}
	return id
}

// ToolID returns the identifier scripts call the tool named name by
// (tools[id]).
func ToolID(name string) string { return jsIdent(name) }

// bindTools assigns each tool its identifier. Two tools that map to the same
// identifier are an error, because a script could not tell them apart.
func bindTools(tools []core.Tool) ([]boundTool, error) {
	byID := make(map[string]string, len(tools))
	bound := make([]boundTool, 0, len(tools))
	for _, t := range tools {
		id := jsIdent(t.Name())
		if other, ok := byID[id]; ok {
			return nil, fmt.Errorf("codemode: tools %q and %q both map to identifier %q", other, t.Name(), id)
		}
		byID[id] = t.Name()
		bound = append(bound, boundTool{id: id, tool: t})
	}
	return bound, nil
}
