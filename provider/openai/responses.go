package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/nickethier/agentkit/core"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/responses"
	"github.com/openai/openai-go/shared"
)

// ResponsesReplayProvider tags core.ReplayData emitted and accepted by
// ResponsesCompleter.
const ResponsesReplayProvider = "openai-responses"

// ToolErrorPrefix is prepended to ToolResultBlock.Output when IsError is true
// so the OpenAI Responses API (which has no boolean is_error field on
// function_call_output) can distinguish tool failures from identical success
// payloads.
const ToolErrorPrefix = "Tool error: "

// ResponsesCompleter implements core.Completer using the stateless OpenAI
// Responses API.
type ResponsesCompleter struct {
	client           *openai.Client
	maxResponseBytes int
}

var _ core.Completer = (*ResponsesCompleter)(nil)

// NewResponses creates a Responses API completer using the given API key and
// options.
func NewResponses(apiKey string, opts ...Option) *ResponsesCompleter {
	cfg := applyClientOptions(opts)
	return &ResponsesCompleter{
		client:           newClient(apiKey, cfg),
		maxResponseBytes: cfg.maxResponseBytes,
	}
}

// Stream starts a streaming completion and returns an iterator over deltas.
func (c *ResponsesCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	if c.maxResponseBytes < 0 {
		return nil, &core.CompletionError{
			Kind:     core.KindInvalidProposal,
			Provider: ResponsesReplayProvider,
			Message:  "invalid response byte ceiling",
		}
	}
	var reqOpts []option.RequestOption
	if p.MaxRetries != nil {
		if *p.MaxRetries < 0 {
			return nil, &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: ResponsesReplayProvider,
				Message:  "invalid max retries",
			}
		}
		reqOpts = append(reqOpts, option.WithMaxRetries(*p.MaxRetries))
	}
	input, err := buildResponsesInput(p.Messages)
	if err != nil {
		return nil, err
	}
	// Store is false: every turn replays the full history, so the provider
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
			return nil, &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: ResponsesReplayProvider,
				Message:  fmt.Sprintf("tool %q schema", tool.Name),
				Err:      err,
			}
		}
		req.Tools = append(req.Tools, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name:        tool.Name,
			Description: param.NewOpt(tool.Description),
			Parameters:  schema,
		}})
	}

	stream := c.client.Responses.NewStreaming(ctx, req, reqOpts...)
	defer func() { _ = stream.Close() }()

	var deltas []core.Delta
	var final responses.Response
	var terminalType string
	bounded := c.maxResponseBytes > 0
	accumulatedBytes := 0

	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta.OfString != "" {
				if bounded {
					accumulatedBytes += len(event.Delta.OfString)
					if accumulatedBytes > c.maxResponseBytes {
						return responseSizeExceededIter(core.Usage{}), nil
					}
				}
				deltas = append(deltas, &core.StreamTextDelta{Text: event.Delta.OfString})
			}
		case "response.function_call_arguments.delta", "response.refusal.delta":
			if bounded && event.Delta.OfString != "" {
				accumulatedBytes += len(event.Delta.OfString)
				if accumulatedBytes > c.maxResponseBytes {
					return responseSizeExceededIter(core.Usage{}), nil
				}
			}
		case "response.completed", "response.incomplete":
			final = event.Response
			terminalType = event.Type
		case "response.failed":
			usage := translateResponsesUsage(event.Response.Usage)
			return core.NewStreamIter(nil, core.CompleteResponse{Usage: usage}, classifyResponsesFailed(event.Response.Error)), nil
		case "error":
			return core.NewStreamIter(nil, core.CompleteResponse{}, classifyResponsesStreamError(event.Code, event.Message)), nil
		}
	}
	if err := stream.Err(); err != nil {
		return core.NewStreamIter(nil, core.CompleteResponse{}, classifyOpenAIError(ResponsesReplayProvider, err)), nil
	}
	if terminalType == "" {
		return core.NewStreamIter(nil, core.CompleteResponse{}, &core.CompletionError{
			Kind:     core.KindInterrupted,
			Provider: ResponsesReplayProvider,
			Message:  "response stream ended without terminal event",
		}), nil
	}

	usage := translateResponsesUsage(final.Usage)
	if terminalType == "response.incomplete" || final.Status == "incomplete" {
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: usage}, classifyIncomplete(final.IncompleteDetails.Reason)), nil
	}
	if final.Status != "completed" {
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: usage}, &core.CompletionError{
			Kind:     core.KindInterrupted,
			Provider: ResponsesReplayProvider,
			Code:     string(final.Status),
			Message:  fmt.Sprintf("unexpected terminal response status %q", final.Status),
		}), nil
	}

	resp, err := validateAndBuildResponse(final, usage, bounded, c.maxResponseBytes)
	if err != nil {
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: usage}, err), nil
	}
	return core.NewStreamIter(deltas, resp, nil), nil
}

func buildResponsesInput(msgs []core.Message) (responses.ResponseInputParam, error) {
	input := make(responses.ResponseInputParam, 0)
	for _, msg := range msgs {
		if msg.Replay != nil {
			if msg.Role != core.RoleAssistant {
				return nil, &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  fmt.Sprintf("replay data only allowed on assistant messages, got %q", msg.Role),
				}
			}
			if msg.Replay.Provider != ResponsesReplayProvider {
				return nil, &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  fmt.Sprintf("mismatched replay provider %q", msg.Replay.Provider),
				}
			}
			if len(msg.Replay.Items) == 0 {
				return nil, &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  "replay data has no items",
				}
			}
			if err := verifyReplayMatchesContent(msg.Replay.Items, msg.Content); err != nil {
				return nil, err
			}
			for _, raw := range msg.Replay.Items {
				input = append(input, param.Override[responses.ResponseInputItemUnionParam](json.RawMessage(raw)))
			}
			continue
		}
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
				output := b.Output
				if b.IsError {
					output = ToolErrorPrefix + output
				}
				input = append(input, responses.ResponseInputItemParamOfFunctionCallOutput(b.ID, output))
			}
		}
	}
	return input, nil
}

// verifyReplayMatchesContent ensures the ordered text and function_call items
// in replay agree with msg.Content so editing/redacting a restored message
// cannot silently resend the original content.
func verifyReplayMatchesContent(items []json.RawMessage, content []core.ContentBlock) error {
	var replayed []core.ContentBlock
	for _, raw := range items {
		var item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil || item.Type == "" {
			return &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: ResponsesReplayProvider,
				Message:  "invalid replay item",
				Err:      err,
			}
		}
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "output_text" {
					replayed = append(replayed, &core.TextBlock{Text: part.Text})
				}
			}
		case "function_call":
			replayed = append(replayed, &core.ToolCallBlock{
				ID:    item.CallID,
				Name:  item.Name,
				Input: json.RawMessage(item.Arguments),
			})
		case "reasoning":
			// Opaque reasoning items have no counterpart in normalized Content.
		default:
			return &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: ResponsesReplayProvider,
				Message:  fmt.Sprintf("unsupported replay item type %q", item.Type),
			}
		}
	}

	if len(replayed) != len(content) {
		return &core.CompletionError{
			Kind:     core.KindInvalidProposal,
			Provider: ResponsesReplayProvider,
			Message:  "replay items do not match message content",
		}
	}
	for i := range content {
		switch want := content[i].(type) {
		case *core.TextBlock:
			got, ok := replayed[i].(*core.TextBlock)
			if !ok || got.Text != want.Text {
				return &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  "replay text does not match message content",
				}
			}
		case *core.ToolCallBlock:
			got, ok := replayed[i].(*core.ToolCallBlock)
			if !ok || got.ID != want.ID || got.Name != want.Name || !sameReplayArguments(got.Input, want.Input) {
				return &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  "replay tool call does not match message content",
				}
			}
		default:
			return &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: ResponsesReplayProvider,
				Message:  "replay contains unsupported message content block",
			}
		}
	}
	return nil
}

// Message persistence compacts RawMessage and escapes HTML, but replay stores
// arguments inside a string. Apply the same encoding to both without decoding
// numbers into float64 or losing duplicate keys.
func sameReplayArguments(a, b json.RawMessage) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

func validateAndBuildResponse(final responses.Response, usage core.Usage, bounded bool, maxBytes int) (core.CompleteResponse, error) {
	var content []core.ContentBlock
	var replayItems []json.RawMessage
	stop := "end_turn"
	finalBytes := 0
	replayBytes := 0

	for _, item := range final.Output {
		if item.Status != "" && item.Status != "completed" {
			return core.CompleteResponse{}, &core.CompletionError{
				Kind:     core.KindInterrupted,
				Provider: ResponsesReplayProvider,
				Code:     item.Status,
				Message:  fmt.Sprintf("output item %q ended with status %q", item.Type, item.Status),
			}
		}
		raw := item.RawJSON()
		if bounded {
			replayBytes += len(raw)
			if replayBytes > maxBytes {
				return core.CompleteResponse{}, responseSizeExceededError()
			}
		}
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					if bounded {
						finalBytes += len(part.Text)
						if finalBytes > maxBytes {
							return core.CompleteResponse{}, responseSizeExceededError()
						}
					}
					content = append(content, &core.TextBlock{Text: part.Text})
				case "refusal":
					return core.CompleteResponse{}, &core.CompletionError{
						Kind:     core.KindRejected,
						Provider: ResponsesReplayProvider,
						Code:     "refusal",
						Message:  part.Refusal,
					}
				default:
					return core.CompleteResponse{}, &core.CompletionError{
						Kind:     core.KindUnsupportedOutput,
						Provider: ResponsesReplayProvider,
						Code:     part.Type,
						Message:  fmt.Sprintf("unsupported message content part %q", part.Type),
					}
				}
			}
		case "function_call":
			trimmedArgs := strings.TrimSpace(item.Arguments)
			if item.CallID == "" || item.Name == "" || len(trimmedArgs) < 2 || trimmedArgs[0] != '{' || trimmedArgs[len(trimmedArgs)-1] != '}' || !json.Valid([]byte(trimmedArgs)) {
				return core.CompleteResponse{}, &core.CompletionError{
					Kind:     core.KindInvalidProposal,
					Provider: ResponsesReplayProvider,
					Message:  fmt.Sprintf("invalid function_call item %q", item.Name),
				}
			}
			if bounded {
				finalBytes += len(item.CallID) + len(item.Name) + len(item.Arguments)
				if finalBytes > maxBytes {
					return core.CompleteResponse{}, responseSizeExceededError()
				}
			}
			content = append(content, &core.ToolCallBlock{
				ID:    item.CallID,
				Name:  item.Name,
				Input: json.RawMessage(item.Arguments),
			})
			stop = "tool_use"
		case "reasoning":
			// Preserved verbatim in Replay for stateless (store: false) turns.
		default:
			return core.CompleteResponse{}, &core.CompletionError{
				Kind:     core.KindUnsupportedOutput,
				Provider: ResponsesReplayProvider,
				Code:     item.Type,
				Message:  fmt.Sprintf("unsupported output item type %q", item.Type),
			}
		}
		if raw != "" && json.Valid([]byte(raw)) {
			replayItems = append(replayItems, json.RawMessage(raw))
		}
	}

	resp := core.CompleteResponse{
		Content:    content,
		StopReason: stop,
		Usage:      usage,
	}
	if len(replayItems) > 0 {
		resp.Replay = &core.ReplayData{
			Provider: ResponsesReplayProvider,
			Items:    replayItems,
		}
	}
	return resp, nil
}

func translateResponsesUsage(u responses.ResponseUsage) core.Usage {
	return core.Usage{
		InputTokens:          int(u.InputTokens),
		OutputTokens:         int(u.OutputTokens),
		CacheReadInputTokens: int(u.InputTokensDetails.CachedTokens),
		Complete:             u.JSON.InputTokens.Valid() && u.JSON.OutputTokens.Valid(),
	}
}

func responseSizeExceededError() error {
	return &core.CompletionError{
		Kind:     core.KindTokenLimit,
		Provider: ResponsesReplayProvider,
		Code:     "response_size_exceeded",
		Message:  "response exceeded configured byte limit",
	}
}

func responseSizeExceededIter(usage core.Usage) *core.StreamIter {
	return core.NewStreamIter(nil, core.CompleteResponse{Usage: usage}, responseSizeExceededError())
}

func classifyIncomplete(reason string) error {
	switch reason {
	case "max_output_tokens":
		return &core.CompletionError{
			Kind:     core.KindTokenLimit,
			Provider: ResponsesReplayProvider,
			Code:     reason,
			Message:  "response reached max_output_tokens",
		}
	case "content_filter":
		return &core.CompletionError{
			Kind:     core.KindRejected,
			Provider: ResponsesReplayProvider,
			Code:     reason,
			Message:  "response stopped by content filter",
		}
	default:
		return &core.CompletionError{
			Kind:     core.KindInterrupted,
			Provider: ResponsesReplayProvider,
			Code:     reason,
			Message:  fmt.Sprintf("response incomplete: %s", reason),
		}
	}
}

func classifyResponsesFailed(apiErr responses.ResponseError) error {
	code := string(apiErr.Code)
	return &core.CompletionError{
		Kind:     classifyErrorCode(code, apiErr.Message),
		Provider: ResponsesReplayProvider,
		Code:     code,
		Message:  apiErr.Message,
	}
}

func classifyResponsesStreamError(code, msg string) error {
	return &core.CompletionError{
		Kind:     classifyErrorCode(code, msg),
		Provider: ResponsesReplayProvider,
		Code:     code,
		Message:  msg,
	}
}

func classifyErrorCode(code, msg string) core.CompletionErrorKind {
	lc := strings.ToLower(code)
	lm := strings.ToLower(msg)
	switch lc {
	case "rate_limit_exceeded", "server_error", "timeout", "overloaded":
		return core.KindTransient
	case "context_length_exceeded", "max_output_tokens", "response_size_exceeded":
		return core.KindTokenLimit
	}
	if strings.Contains(lm, "rate limit") || strings.Contains(lm, "overloaded") || strings.Contains(lm, "temporarily") {
		return core.KindTransient
	}
	if strings.Contains(lm, "context length") || strings.Contains(lm, "context window") || strings.Contains(lm, "max_output_tokens") {
		return core.KindTokenLimit
	}
	return core.KindRejected
}

func classifyOpenAIError(provider string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		kind := core.KindRejected
		switch {
		case apiErr.StatusCode == 408 || apiErr.StatusCode == 429 || apiErr.StatusCode >= 500:
			kind = core.KindTransient
		case apiErr.Code == "context_length_exceeded":
			kind = core.KindTokenLimit
		}
		return &core.CompletionError{
			Kind:       kind,
			Provider:   provider,
			Code:       apiErr.Code,
			StatusCode: apiErr.StatusCode,
			Message:    apiErr.Message,
			Err:        err,
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return &core.CompletionError{
			Kind:     core.KindTransient,
			Provider: provider,
			Message:  "network error",
			Err:      err,
		}
	}
	return &core.CompletionError{
		Kind:     core.KindInterrupted,
		Provider: provider,
		Message:  "provider stream failed",
		Err:      err,
	}
}
