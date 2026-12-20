package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"

	"github.com/nickethier/agentkit/core"
)

const bashDefaultTimeout = 120 * time.Second

type bashTool struct {
	workDir string
	schema  json.RawMessage
}

type bashInput struct {
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	Timeout     int    `json:"timeout,omitempty"`
}

// NewBash creates a Bash tool. If workDir is empty, commands run in the
// current working directory.
func NewBash(workDir string) core.Tool {
	schema := mustMarshal(map[string]any{
		"type":     "object",
		"required": []string{"command"},
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "The command to execute",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "Clear, concise description of what this command does in 5-10 words",
			},
			"timeout": map[string]any{
				"type":        "number",
				"description": "Optional timeout in milliseconds (default 120000)",
			},
		},
	})
	return &bashTool{workDir: workDir, schema: schema}
}

func (b *bashTool) Name() string            { return "Bash" }
func (b *bashTool) Description() string     { return "Executes a shell command and returns the output." }
func (b *bashTool) Schema() json.RawMessage { return b.schema }

func (b *bashTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var input bashInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", fmt.Errorf("bash: unmarshal input: %w", err)
	}

	timeout := bashDefaultTimeout
	if input.Timeout > 0 {
		timeout = time.Duration(input.Timeout) * time.Millisecond
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", input.Command)
	configureCommand(cmd)
	if b.workDir != "" {
		cmd.Dir = b.workDir
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Sprintf("Command timed out after %v\nstdout:\n%s\nstderr:\n%s",
				timeout, stdout.String(), stderr.String()), nil
		}
		if ctx.Err() == context.Canceled {
			return "", fmt.Errorf("bash: context canceled: %w", ctx.Err())
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return fmt.Sprintf("exit code %d\nstdout:\n%s\nstderr:\n%s",
				exitErr.ExitCode(), stdout.String(), stderr.String()), nil
		}
		return "", fmt.Errorf("bash: %w", err)
	}

	return stdout.String(), nil
}

func mustMarshal(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("mustMarshal: %v", err))
	}
	return data
}
