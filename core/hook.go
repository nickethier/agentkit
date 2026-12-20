package core

import (
	"context"
	"encoding/json"
)

// SessionState is the mutable state passed to session lifecycle hooks.
type SessionState struct {
	Config *Config
}

// Request is the mutable API request passed to prompt hooks.
type Request struct {
	SystemPrompt string
	Tools        []Tool
	MaxTokens    int
}

// Response is the API response passed to post-prompt hooks.
type Response struct {
	StopReason string
	Usage      Usage
}

// ToolCall is the mutable tool call passed to tool hooks.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage

	denied     bool
	denyReason string
}

// Deny prevents the tool from executing and sends the reason back to the model.
func (tc *ToolCall) Deny(reason string) {
	tc.denied = true
	tc.denyReason = reason
}

// Denied returns whether a hook has denied this tool call.
func (tc *ToolCall) Denied() bool { return tc.denied }

// DenyReason returns the reason the tool call was denied.
func (tc *ToolCall) DenyReason() string { return tc.denyReason }

// ToolResult is the mutable tool result passed to post-tool hooks.
type ToolResult struct {
	ID     string
	Output string
	Err    error
}

// Hook defines middleware that can intercept the agent loop at lifecycle points.
type Hook interface {
	SessionStart(ctx context.Context, state *SessionState, next func() error) error
	BeforePromptSubmit(ctx context.Context, req *Request, next func() error) error
	AfterPromptSubmit(ctx context.Context, req *Request, resp *Response, next func() error) error
	BeforeToolCall(ctx context.Context, call *ToolCall, next func() error) error
	AfterToolCall(ctx context.Context, call *ToolCall, result *ToolResult, next func() error) error
	SessionEnd(ctx context.Context, state *SessionState, next func() error) error
}

// BaseHook provides no-op defaults for all hook methods.
type BaseHook struct{}

func (BaseHook) SessionStart(_ context.Context, _ *SessionState, next func() error) error {
	return next()
}
func (BaseHook) BeforePromptSubmit(_ context.Context, _ *Request, next func() error) error {
	return next()
}
func (BaseHook) AfterPromptSubmit(_ context.Context, _ *Request, _ *Response, next func() error) error {
	return next()
}
func (BaseHook) BeforeToolCall(_ context.Context, _ *ToolCall, next func() error) error {
	return next()
}
func (BaseHook) AfterToolCall(_ context.Context, _ *ToolCall, _ *ToolResult, next func() error) error {
	return next()
}
func (BaseHook) SessionEnd(_ context.Context, _ *SessionState, next func() error) error {
	return next()
}

// hookChain wraps multiple hooks into a single Hook that runs them as a
// middleware chain in registration order.
type hookChain struct {
	hooks []Hook
}

func buildChain(hooks []Hook) Hook {
	if len(hooks) == 0 {
		return BaseHook{}
	}
	return &hookChain{hooks: hooks}
}

// run builds the chain from the inside out and executes it.
func (c *hookChain) run(call func(Hook, func() error) error, next func() error) error {
	fn := next
	for i := len(c.hooks) - 1; i >= 0; i-- {
		hook := c.hooks[i]
		inner := fn
		fn = func() error { return call(hook, inner) }
	}
	return fn()
}

func (c *hookChain) SessionStart(ctx context.Context, state *SessionState, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.SessionStart(ctx, state, n) }, next)
}

func (c *hookChain) BeforePromptSubmit(ctx context.Context, req *Request, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.BeforePromptSubmit(ctx, req, n) }, next)
}

func (c *hookChain) AfterPromptSubmit(ctx context.Context, req *Request, resp *Response, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.AfterPromptSubmit(ctx, req, resp, n) }, next)
}

func (c *hookChain) BeforeToolCall(ctx context.Context, call *ToolCall, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.BeforeToolCall(ctx, call, n) }, next)
}

func (c *hookChain) AfterToolCall(ctx context.Context, call *ToolCall, result *ToolResult, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.AfterToolCall(ctx, call, result, n) }, next)
}

func (c *hookChain) SessionEnd(ctx context.Context, state *SessionState, next func() error) error {
	return c.run(func(h Hook, n func() error) error { return h.SessionEnd(ctx, state, n) }, next)
}
