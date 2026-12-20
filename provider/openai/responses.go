package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nickethier/agentkit/core"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/responses"
	"github.com/openai/openai-go/shared"
)

// ResponsesCompleter implements core.Completer using the stateless OpenAI
// Responses API.
type ResponsesCompleter struct{ client *openai.Client }

var _ core.Completer = (*ResponsesCompleter)(nil)

// NewResponses creates a Responses API completer using the given API key and
// options.
func NewResponses(apiKey string, opts ...Option) *ResponsesCompleter {
	cfg := applyClientOptions(opts)
	return &ResponsesCompleter{client: newClient(apiKey, cfg)}
}

// Stream starts a streaming completion and returns an iterator over deltas.
func (c *ResponsesCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	var reqOpts []option.RequestOption
	if p.MaxRetries != nil {
		if *p.MaxRetries < 0 {
			return nil, errors.New("invalid max retries")
		}
		reqOpts = append(reqOpts, option.WithMaxRetries(*p.MaxRetries))
	}
	input := make(responses.ResponseInputParam, 0)
	for _, msg := range p.Messages {
		for _, block := range msg.Content {
			switch b := block.(type) {
			case *core.TextBlock:
				if msg.Role == core.RoleUser || msg.Role == core.RoleAssistant {
					item := responses.ResponseInputItemParamOfMessage(b.Text, responses.EasyInputMessageRole(msg.Role))
					item.OfMessage.Type = "message"
					input = append(input, item)
				}
			case *core.ToolCallBlock:
				input = append(input, responses.ResponseInputItemParamOfFunctionCall(string(b.Input), b.ID, b.Name))
			case *core.ToolResultBlock:
				input = append(input, responses.ResponseInputItemParamOfFunctionCallOutput(b.ID, b.Output))
			}
		}
	}
	// Store is false: every turn replays the full history, so the gateway
	// must not persist conversation state.
	req := responses.ResponseNewParams{
		Model: shared.ResponsesModel(p.Model),
		Store: param.NewOpt(false),
		Input: responses.ResponseNewParamsInputUnion{OfInputItemList: input},
	}
	if p.SystemPrompt != "" {
		req.Instructions = param.NewOpt(p.SystemPrompt)
	}
	if p.MaxTokens > 0 {
		req.MaxOutputTokens = param.NewOpt(int64(p.MaxTokens))
	}
	if p.ReasoningEffort != "" {
		effort := p.ReasoningEffort
		switch effort {
		case "off":
			effort = "none"
		case "minimal": // some reasoning models reject minimal
			effort = "low"
		}
		req.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffort(effort)}
	}
	for _, tool := range p.Tools {
		var schema map[string]any
		if err := json.Unmarshal(tool.Schema, &schema); err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", tool.Name, err)
		}
		req.Tools = append(req.Tools, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name:        tool.Name,
			Description: param.NewOpt(tool.Description),
			Parameters:  schema,
		}})
	}
	stream := c.client.Responses.NewStreaming(ctx, req, reqOpts...)
	var deltas []core.Delta
	var final responses.Response
	completed := false
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta.OfString != "" {
				deltas = append(deltas, &core.StreamTextDelta{Text: event.Delta.OfString})
			}
		case "response.completed", "response.incomplete":
			final = event.Response
			completed = true
		case "response.failed":
			return core.NewStreamIter(nil, core.CompleteResponse{}, fmt.Errorf("response failed: %s", event.Response.Error.Message)), nil
		case "error":
			return core.NewStreamIter(nil, core.CompleteResponse{}, fmt.Errorf("response error: %s", event.Message)), nil
		}
	}
	if err := stream.Err(); err != nil {
		return core.NewStreamIter(nil, core.CompleteResponse{}, err), nil
	}
	if !completed {
		return core.NewStreamIter(nil, core.CompleteResponse{}, fmt.Errorf("response stream ended without completion")), nil
	}
	var content []core.ContentBlock
	stop := "end_turn"
	for _, item := range final.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "output_text" {
					content = append(content, &core.TextBlock{Text: part.Text})
				}
			}
		case "function_call":
			content = append(content, &core.ToolCallBlock{ID: item.CallID, Name: item.Name, Input: json.RawMessage(item.Arguments)})
			stop = "tool_use"
		}
	}
	if final.Status == "incomplete" {
		if final.IncompleteDetails.Reason == "max_output_tokens" {
			stop = "max_tokens"
		} else {
			stop = final.IncompleteDetails.Reason
		}
	}
	resp := core.CompleteResponse{
		Content:    content,
		StopReason: stop,
		Usage: core.Usage{
			InputTokens:          int(final.Usage.InputTokens),
			OutputTokens:         int(final.Usage.OutputTokens),
			CacheReadInputTokens: int(final.Usage.InputTokensDetails.CachedTokens),
		},
	}
	return core.NewStreamIter(deltas, resp, nil), nil
}
