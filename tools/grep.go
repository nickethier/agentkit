package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/nickethier/agentkit/core"
)

type grepTool struct {
	defaultDir string
	schema     json.RawMessage
}

// NewGrep creates a Grep tool backed by ripgrep. If defaultDir is empty,
// searches run in the current working directory when no path is specified.
func NewGrep(defaultDir string) core.Tool {
	schema := mustMarshal(map[string]any{
		"type":     "object",
		"required": []string{"pattern"},
		"properties": map[string]any{
			"pattern":     map[string]any{"type": "string", "description": "The regular expression pattern to search for"},
			"path":        map[string]any{"type": "string", "description": "File or directory to search in"},
			"output_mode": map[string]any{"type": "string", "enum": []string{"content", "files_with_matches", "count"}, "description": "Output mode (default: files_with_matches)"},
			"glob":        map[string]any{"type": "string", "description": "Glob pattern to filter files"},
			"type":        map[string]any{"type": "string", "description": "File type to search (e.g., go, py, js)"},
			"-i":          map[string]any{"type": "boolean", "description": "Case insensitive search"},
			"-n":          map[string]any{"type": "boolean", "description": "Show line numbers"},
			"-A":          map[string]any{"type": "number", "description": "Lines to show after each match"},
			"-B":          map[string]any{"type": "number", "description": "Lines to show before each match"},
			"-C":          map[string]any{"type": "number", "description": "Lines of context around each match"},
			"multiline":   map[string]any{"type": "boolean", "description": "Enable multiline matching"},
			"head_limit":  map[string]any{"type": "number", "description": "Limit output to first N lines"},
		},
	})
	return &grepTool{defaultDir: defaultDir, schema: schema}
}

func (g *grepTool) Name() string            { return "Grep" }
func (g *grepTool) Description() string     { return "Searches file contents using ripgrep." }
func (g *grepTool) Schema() json.RawMessage { return g.schema }

func (g *grepTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var input map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", fmt.Errorf("grep: unmarshal: %w", err)
	}

	pattern, _ := input["pattern"].(string)
	if pattern == "" {
		return "", fmt.Errorf("grep: pattern is required")
	}

	outputMode, _ := input["output_mode"].(string)
	if outputMode == "" {
		outputMode = "files_with_matches"
	}

	var args []string

	switch outputMode {
	case "files_with_matches":
		args = append(args, "--files-with-matches")
	case "count":
		args = append(args, "--count")
	}

	if b, ok := input["-i"].(bool); ok && b {
		args = append(args, "-i")
	}
	if b, ok := input["-n"].(bool); ok && b {
		args = append(args, "-n")
	}
	if n, ok := input["-A"].(float64); ok {
		args = append(args, "-A", strconv.Itoa(int(n)))
	}
	if n, ok := input["-B"].(float64); ok {
		args = append(args, "-B", strconv.Itoa(int(n)))
	}
	if n, ok := input["-C"].(float64); ok {
		args = append(args, "-C", strconv.Itoa(int(n)))
	}
	if b, ok := input["multiline"].(bool); ok && b {
		args = append(args, "-U", "--multiline-dotall")
	}
	if glob, ok := input["glob"].(string); ok && glob != "" {
		args = append(args, "--glob", glob)
	}
	if typ, ok := input["type"].(string); ok && typ != "" {
		args = append(args, "--type", typ)
	}

	args = append(args, pattern)

	searchPath, _ := input["path"].(string)
	if searchPath == "" {
		searchPath = g.defaultDir
	}
	if searchPath != "" {
		args = append(args, searchPath)
	}

	cmd := exec.CommandContext(ctx, "rg", args...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 1 {
				// rg exits 1 when no matches found
				return "", nil
			}
			return "", fmt.Errorf("grep: rg exited %d: %s", exitErr.ExitCode(), stderr.String())
		}
		return "", fmt.Errorf("grep: %w", err)
	}

	result := stdout.String()

	if limit, ok := input["head_limit"].(float64); ok && limit > 0 {
		lines := strings.SplitN(result, "\n", int(limit)+1)
		if len(lines) > int(limit) {
			lines = lines[:int(limit)]
		}
		result = strings.Join(lines, "\n")
		if !strings.HasSuffix(result, "\n") {
			result += "\n"
		}
	}

	return result, nil
}
