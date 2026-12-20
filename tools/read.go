package tools

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/nickethier/agentkit/core"
)

type readInput struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// NewRead creates a Read tool that reads file contents with line numbers.
func NewRead() core.Tool {
	return core.NewTool("Read", "Reads file contents with line numbers.", func(ctx context.Context, input readInput) (string, error) {
		info, err := os.Stat(input.Path)
		if err != nil {
			return "", fmt.Errorf("read: %w", err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("read: %s is a directory", input.Path)
		}

		f, err := os.Open(input.Path)
		if err != nil {
			return "", fmt.Errorf("read: %w", err)
		}
		defer func() { _ = f.Close() }()

		scanner := bufio.NewScanner(f)
		var sb strings.Builder
		lineNum := 0
		written := 0

		offset := input.Offset
		if offset < 1 {
			offset = 1
		}
		limit := input.Limit
		if limit <= 0 {
			limit = 2000
		}

		for scanner.Scan() {
			lineNum++
			if lineNum < offset {
				continue
			}
			if written >= limit {
				break
			}
			fmt.Fprintf(&sb, "%6d\t%s\n", lineNum, scanner.Text())
			written++
		}
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read: %w", err)
		}

		return sb.String(), nil
	})
}
