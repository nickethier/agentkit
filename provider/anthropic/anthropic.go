// Package anthropic wraps the Anthropic SDK behind the core.Completer interface.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/nickethier/agentkit/core"
)

// Option configures an Anthropic Completer.
type Option func(*Completer)

// WithMaxResponseBytes sets an accumulated response byte ceiling.
// Zero leaves responses unbounded.
func WithMaxResponseBytes(maxResponseBytes int) Option {
	return func(c *Completer) { c.maxResponseBytes = maxResponseBytes }
}

// WithBetweenToolsModels marks model IDs that accept thinking type
// "between_tools" when ReasoningEffort is "off".
func WithBetweenToolsModels(models ...string) Option {
	return func(c *Completer) {
		if c.betweenToolsModels == nil {
			c.betweenToolsModels = make(map[string]bool, len(models))
		}
		for _, m := range models {
			c.betweenToolsModels[m] = true
		}
	}
}

// Completer implements core.Completer using the Anthropic SDK.
type Completer struct {
	client             *sdk.Client
	maxResponseBytes   int
	betweenToolsModels map[string]bool
}

var _ core.Completer = (*Completer)(nil)

// New creates an Anthropic Completer.
func New(client *sdk.Client, opts ...Option) *Completer {
	c := &Completer{client: client}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Stream starts a streaming completion and returns an iterator over deltas.
func (c *Completer) Stream(ctx context.Context, params core.CompleteParams) (*core.StreamIter, error) {
	if c.maxResponseBytes < 0 {
		return nil, errors.New("invalid response byte ceiling")
	}
	var reqOpts []option.RequestOption
	if params.MaxRetries != nil {
		if *params.MaxRetries < 0 {
			return nil, errors.New("invalid max retries")
		}
		reqOpts = append(reqOpts, option.WithMaxRetries(*params.MaxRetries))
	}
	return c.stream(ctx, params, c.maxResponseBytes > 0, c.maxResponseBytes, reqOpts...)
}

func (c *Completer) stream(ctx context.Context, params core.CompleteParams, bounded bool, byteLimit int, requestOptions ...option.RequestOption) (*core.StreamIter, error) {
	msgs, err := translateMessages(params.Messages)
	if err != nil {
		return nil, err
	}
	sdkParams := sdk.MessageNewParams{
		Model:     sdk.Model(params.Model),
		MaxTokens: int64(params.MaxTokens),
		System: []sdk.TextBlockParam{
			{Text: params.SystemPrompt, CacheControl: sdk.NewCacheControlEphemeralParam()},
		},
		Messages: msgs,
	}
	if len(params.Tools) > 0 {
		sdkParams.Tools = translateTools(params.Tools)
	}
	var reqOpts []option.RequestOption
	if params.ReasoningEffort != "" {
		effort, betweenTools := c.claudeEffort(params.Model, params.ReasoningEffort)
		sdkParams.OutputConfig = sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(effort)}
		if betweenTools {
			// The SDK has no between_tools thinking type; set it directly.
			reqOpts = append(reqOpts, option.WithJSONSet("thinking", map[string]string{"type": "between_tools"}))
		} else {
			sdkParams.Thinking = sdk.ThinkingConfigParamUnion{OfAdaptive: &sdk.ThinkingConfigAdaptiveParam{}}
		}
	}
	// Mark the last content block of the last message so Anthropic caches the
	// conversation prefix up to this turn.
	if n := len(sdkParams.Messages); n > 0 {
		lastMsg := &sdkParams.Messages[n-1]
		if k := len(lastMsg.Content); k > 0 {
			lastBlock := &lastMsg.Content[k-1]
			switch {
			case lastBlock.OfText != nil:
				lastBlock.OfText.CacheControl = sdk.NewCacheControlEphemeralParam()
			case lastBlock.OfToolResult != nil:
				lastBlock.OfToolResult.CacheControl = sdk.NewCacheControlEphemeralParam()
			}
		}
	}

	reqOpts = append(reqOpts, requestOptions...)
	stream := c.client.Messages.NewStreaming(ctx, sdkParams, reqOpts...)
	defer func() { _ = stream.Close() }()

	var deltas []core.Delta
	accumulated := sdk.Message{}
	// Size-derived collection ceiling: empty content blocks consume no byte
	// allowance, so the response byte budget doubles as the block-count
	// ceiling.
	accumulator := responseAccumulator{remaining: byteLimit, maxBlocks: byteLimit}
	var sawStart, sawDelta, sawStop bool
	var hasInputUsage, hasFinalOutputUsage bool

	for stream.Next() {
		evt := stream.Current()
		switch evt.Type {
		case "message_start":
			sawStart = true
			if evt.Message.Usage.JSON.InputTokens.Valid() {
				hasInputUsage = true
			}
		case "message_delta":
			sawDelta = true
			if evt.Usage.JSON.InputTokens.Valid() {
				hasInputUsage = true
			}
			if evt.Usage.JSON.OutputTokens.Valid() {
				hasFinalOutputUsage = true
			}
		case "message_stop":
			sawStop = true
		}
		if bounded {
			overflow, err := accumulator.add(&accumulated, evt)
			if err != nil {
				return core.NewStreamIter(nil, core.CompleteResponse{Usage: translateResponse(accumulated, false).Usage}, err), nil
			}
			if overflow {
				return core.NewStreamIter(nil, boundedResponse(accumulated), nil), nil
			}
		} else if err := accumulated.Accumulate(evt); err != nil {
			return core.NewStreamIter(nil, core.CompleteResponse{Usage: translateResponse(accumulated, false).Usage}, &core.CompletionError{
				Kind:     core.KindInterrupted,
				Provider: "anthropic",
				Message:  "accumulate stream event",
				Err:      err,
			}), nil
		}
		// SDK Accumulate copies only output usage from message_delta. Preserve
		// any explicitly reported native input/cache totals.
		if evt.Type == "message_delta" {
			if evt.Usage.JSON.InputTokens.Valid() {
				accumulated.Usage.InputTokens = evt.Usage.InputTokens
			}
			if evt.Usage.JSON.CacheReadInputTokens.Valid() {
				accumulated.Usage.CacheReadInputTokens = evt.Usage.CacheReadInputTokens
			}
			if evt.Usage.JSON.CacheCreationInputTokens.Valid() {
				accumulated.Usage.CacheCreationInputTokens = evt.Usage.CacheCreationInputTokens
			}
		}
		if d := extractDelta(evt); d != nil {
			deltas = append(deltas, d)
		}
	}
	if err := stream.Err(); err != nil {
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: translateResponse(accumulated, false).Usage}, classifyAnthropicError(err, bounded)), nil
	}

	if !sawStop || accumulated.StopReason == "" || (bounded && !accumulator.stopped) {
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: translateResponse(accumulated, false).Usage}, &core.CompletionError{
			Kind:     core.KindInterrupted,
			Provider: "anthropic",
			Message:  "incomplete provider stream",
		}), nil
	}
	resp := translateResponse(accumulated, sawStart && sawDelta && sawStop && hasInputUsage && hasFinalOutputUsage)
	return core.NewStreamIter(deltas, resp, nil), nil
}

// claudeEffort maps the provider-agnostic effort vocabulary onto Claude's
// output_config effort levels (low, medium, high, xhigh, max), and reports
// whether to send between_tools thinking instead of adaptive. Claude has no
// "minimal", and thinking cannot be disabled, so "off" is the model's lowest
// setting: low effort, plus between_tools where configured. Levels and
// per-model thinking rules: https://docs.anthropic.com/en/docs/build-with-claude/effort
func (c *Completer) claudeEffort(model, effort string) (level string, betweenTools bool) {
	switch effort {
	case "off":
		return "low", c.betweenToolsModels[model]
	case "minimal":
		return "low", false
	}
	return effort, false
}

func extractDelta(evt sdk.MessageStreamEventUnion) core.Delta {
	if evt.Type != "content_block_delta" {
		return nil
	}
	switch evt.Delta.Type {
	case "text_delta":
		if evt.Delta.Text != "" {
			return &core.StreamTextDelta{Text: evt.Delta.Text}
		}
	case "thinking_delta":
		if evt.Delta.Thinking != "" {
			return &core.StreamThinkingDelta{Text: evt.Delta.Thinking}
		}
	}
	return nil
}

func classifyAnthropicError(err error, sanitize bool) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var apiErr *sdk.Error
	if errors.As(err, &apiErr) {
		kind := core.KindRejected
		if apiErr.StatusCode == 408 || apiErr.StatusCode == 429 || apiErr.StatusCode == 529 || apiErr.StatusCode >= 500 {
			kind = core.KindTransient
		}
		ce := &core.CompletionError{
			Kind:       kind,
			Provider:   "anthropic",
			StatusCode: apiErr.StatusCode,
			Message:    "provider request failed",
		}
		if !sanitize {
			ce.Err = err
		}
		return ce
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		ce := &core.CompletionError{
			Kind:     core.KindTransient,
			Provider: "anthropic",
			Message:  "network error",
		}
		if !sanitize {
			ce.Err = err
		}
		return ce
	}
	ce := &core.CompletionError{
		Kind:     core.KindInterrupted,
		Provider: "anthropic",
		Message:  "provider stream failed",
	}
	if !sanitize {
		ce.Err = err
	}
	return ce
}

func translateResponse(msg sdk.Message, complete bool) core.CompleteResponse {
	var content []core.ContentBlock
	for _, block := range msg.Content {
		switch block.Type {
		case "text":
			content = append(content, &core.TextBlock{Text: block.Text})
		case "tool_use":
			content = append(content, &core.ToolCallBlock{
				ID:    block.ID,
				Name:  block.Name,
				Input: block.Input,
			})
		}
	}
	return core.CompleteResponse{
		Content:    content,
		StopReason: string(msg.StopReason),
		Usage: core.Usage{
			// Anthropic reports input_tokens as the uncached tail only.
			InputTokens: int(
				msg.Usage.InputTokens +
					msg.Usage.CacheReadInputTokens +
					msg.Usage.CacheCreationInputTokens,
			),
			OutputTokens:             int(msg.Usage.OutputTokens),
			CacheReadInputTokens:     int(msg.Usage.CacheReadInputTokens),
			CacheCreationInputTokens: int(msg.Usage.CacheCreationInputTokens),
			Complete:                 complete,
		},
	}
}

func translateMessages(msgs []core.Message) ([]sdk.MessageParam, error) {
	result := make([]sdk.MessageParam, len(msgs))
	for i, msg := range msgs {
		if msg.Replay != nil && msg.Replay.Provider != "anthropic" {
			return nil, &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: "anthropic",
				Message:  fmt.Sprintf("mismatched replay provider %q", msg.Replay.Provider),
			}
		}
		var blocks []sdk.ContentBlockParamUnion
		for _, block := range msg.Content {
			switch b := block.(type) {
			case *core.TextBlock:
				blocks = append(blocks, sdk.NewTextBlock(b.Text))
			case *core.ToolCallBlock:
				blocks = append(blocks, sdk.ContentBlockParamUnion{
					OfToolUse: &sdk.ToolUseBlockParam{
						ID:    b.ID,
						Name:  b.Name,
						Input: b.Input,
					},
				})
			case *core.ToolResultBlock:
				blocks = append(blocks, sdk.NewToolResultBlock(b.ID, b.Output, b.IsError))
			}
		}
		result[i] = sdk.MessageParam{
			Role:    sdk.MessageParamRole(msg.Role),
			Content: blocks,
		}
	}
	return result, nil
}

func translateTools(tools []core.ToolDef) []sdk.ToolUnionParam {
	result := make([]sdk.ToolUnionParam, len(tools))
	for i, t := range tools {
		var schema sdk.ToolInputSchemaParam
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			panic(fmt.Sprintf("failed to unmarshal tool schema for %q: %v", t.Name, err))
		}
		tp := sdk.ToolUnionParamOfTool(schema, t.Name)
		tp.OfTool.Description = param.NewOpt(t.Description)
		result[i] = tp
	}
	return result
}

// The SDK stop events only re-marshal raw JSON. Skipping those in this opt-in
// accumulator preserves partial tool input until the runner handles truncation.
// All content is read from typed fields; accumulated AsAny/raw views are stale.
type responseAccumulator struct {
	remaining                        int
	maxBlocks                        int
	started, open, terminal, stopped bool
}

func (a *responseAccumulator) add(msg *sdk.Message, evt sdk.MessageStreamEventUnion) (bool, error) {
	invalid := func() (bool, error) { return false, errors.New("invalid provider stream") }
	if a.stopped {
		return invalid()
	}
	var parts []string
	switch evt.Type {
	case "message_start":
		if a.started || len(evt.Message.Content) != 0 || evt.Message.Type != "message" || evt.Message.Role != "assistant" {
			return invalid()
		}
		a.started = true
	case "content_block_start":
		if !a.started || a.open || a.terminal || evt.Index != int64(len(msg.Content)) || !evt.JSON.Index.Valid() {
			return invalid()
		}
		if len(msg.Content) >= a.maxBlocks {
			return true, nil
		}
		b := evt.ContentBlock
		switch b.Type {
		case "text", "thinking", "redacted_thinking", "tool_use":
		default:
			return invalid()
		}
		parts = []string{b.Text, b.Thinking, b.Signature, b.Data, b.ID, b.Name}
		for _, citation := range b.Citations {
			parts = append(parts, citation.RawJSON())
		}
		if b.Type == "tool_use" {
			raw, err := json.Marshal(b.Input)
			if err != nil {
				return invalid()
			}
			parts = append(parts, string(raw))
		}
		a.open = true
	case "content_block_delta":
		if !a.open || evt.Index != int64(len(msg.Content)-1) || !evt.JSON.Index.Valid() {
			return invalid()
		}
		b := msg.Content[len(msg.Content)-1]
		switch evt.Delta.Type {
		case "text_delta":
			if b.Type != "text" {
				return invalid()
			}
			parts = []string{evt.Delta.Text}
		case "input_json_delta":
			if b.Type != "tool_use" {
				return invalid()
			}
			parts = []string{evt.Delta.PartialJSON}
		case "thinking_delta":
			if b.Type != "thinking" {
				return invalid()
			}
			parts = []string{evt.Delta.Thinking}
		case "signature_delta":
			if b.Type != "thinking" {
				return invalid()
			}
			parts = []string{evt.Delta.Signature}
		case "citations_delta":
			if b.Type != "text" {
				return invalid()
			}
			parts = []string{evt.Delta.Citation.RawJSON()}
		default:
			return invalid()
		}
	case "content_block_stop":
		if !a.open || evt.Index != int64(len(msg.Content)-1) || !evt.JSON.Index.Valid() {
			return invalid()
		}
		a.open = false
		return false, nil
	case "message_delta":
		if !a.started || a.open || a.terminal || evt.Delta.StopReason == "" {
			return invalid()
		}
		a.terminal = true
	case "message_stop":
		if !a.terminal || a.open {
			return invalid()
		}
		a.stopped = true
		return false, nil
	default:
		return invalid()
	}
	for _, part := range parts {
		if len(part) > a.remaining {
			return true, nil
		}
		a.remaining -= len(part)
	}
	if err := msg.Accumulate(evt); err != nil {
		return invalid()
	}
	return false, nil
}

func boundedResponse(msg sdk.Message) core.CompleteResponse {
	resp := translateResponse(msg, false)
	var calls []core.ContentBlock
	for _, block := range resp.Content {
		if call, ok := block.(*core.ToolCallBlock); ok {
			call.Input = json.RawMessage(`{}`)
			calls = append(calls, call)
		}
	}
	resp.Content = calls
	resp.StopReason = "response_size_exceeded"
	return resp
}
