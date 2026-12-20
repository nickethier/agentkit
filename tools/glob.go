package tools

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/nickethier/agentkit/core"
)

type globInput struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

// NewGlob creates a Glob tool. If defaultDir is empty, the current working
// directory is used when no path is specified in the input.
func NewGlob(defaultDir string) core.Tool {
	return core.NewTool("Glob", "Finds files matching a glob pattern. Supports ** for recursive matching.", func(ctx context.Context, input globInput) (string, error) {
		dir := input.Path
		if dir == "" {
			dir = defaultDir
		}
		if dir == "" {
			var err error
			dir, err = os.Getwd()
			if err != nil {
				return "", err
			}
		}

		fsys := os.DirFS(dir)
		matches, err := doublestar.Glob(fsys, input.Pattern)
		if err != nil {
			return "", err
		}

		sort.Strings(matches)

		var sb strings.Builder
		for _, m := range matches {
			sb.WriteString(filepath.Join(dir, m))
			sb.WriteByte('\n')
		}
		return sb.String(), nil
	})
}
