// Package agentkit provides a high-level entry point for running streaming
// LLM agent sessions with tools and middleware hooks.
//
// For durable, crash-recoverable CodeMode agent executions with structured
// child concurrency, scoped state, and tree-wide budgets, see the harness and
// harness/inproc packages.
package agentkit

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/tools"
)

// Config holds the parameters for creating an Agent.
type Config struct {
	Completer    core.Completer
	Model        string
	SystemPrompt string
	Tools        []core.Tool
	Hooks        []core.Hook
	MaxTokens    int
}

// Agent is a reusable definition that holds configuration, tools, and hooks.
// It can spawn multiple Run instances, each an independent conversation.
type Agent struct {
	cfg    Config
	nextID atomic.Int64
}

// New creates an Agent with the given configuration.
func New(cfg Config) *Agent {
	return &Agent{cfg: cfg}
}

// Start spawns a new Run — an independent conversation starting with the
// given prompt. The Run stays open for more interaction until ctx is cancelled
// or the session ends.
func (a *Agent) Start(ctx context.Context, prompt string) (*Run, error) {
	sess, err := core.Start(ctx, core.Config{
		Completer:    a.cfg.Completer,
		Model:        a.cfg.Model,
		SystemPrompt: a.cfg.SystemPrompt,
		Prompt:       prompt,
		Tools:        a.cfg.Tools,
		Hooks:        a.cfg.Hooks,
		MaxTokens:    a.cfg.MaxTokens,
	})
	if err != nil {
		return nil, fmt.Errorf("agentkit: start: %w", err)
	}
	id := fmt.Sprintf("run_%d", a.nextID.Add(1))
	return newRun(ctx, id, sess), nil
}

// BuiltinTools returns the default local tool set: Bash, Read, Glob, Grep.
// If workDir is empty, tools use the process working directory.
func BuiltinTools(workDir string) []core.Tool {
	return []core.Tool{
		tools.NewBash(workDir),
		tools.NewRead(),
		tools.NewGlob(workDir),
		tools.NewGrep(workDir),
	}
}
