// Package openai wraps the OpenAI Chat Completions and Responses APIs
// (and OpenAI-compatible gateways) behind core.Completer and core.Decider.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/nickethier/agentkit/core"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/openai/openai-go/shared"
)

// DefaultBaseURL is the default OpenAI API base URL.
const DefaultBaseURL = "https://api.openai.com/v1"

// Option configures a Completer or ResponsesCompleter.
type Option func(*clientConfig)

type clientConfig struct {
	baseURL          string
	httpClient       *http.Client
	headers          map[string]string
	maxResponseBytes int
}

// WithBaseURL overrides the API base URL (default DefaultBaseURL).
func WithBaseURL(baseURL string) Option {
	return func(c *clientConfig) { c.baseURL = baseURL }
}

// WithHTTPClient sets a custom HTTP client for API requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *clientConfig) { c.httpClient = client }
}

// WithHeader adds a static HTTP header to every API request.
func WithHeader(key, value string) Option {
	return func(c *clientConfig) {
		if c.headers == nil {
			c.headers = make(map[string]string)
		}
		c.headers[key] = value
	}
}

// WithMaxResponseBytes sets an accumulated response byte ceiling on Completer.
// Zero leaves responses unbounded.
func WithMaxResponseBytes(maxResponseBytes int) Option {
	return func(c *clientConfig) { c.maxResponseBytes = maxResponseBytes }
}

// Completer implements core.Completer using the OpenAI Chat Completions API.
type Completer struct {
	client           *openai.Client
	maxResponseBytes int
}

var _ core.Completer = (*Completer)(nil)

func init() {
	// The default SSE decoder dispatches empty-data events caused by SSE comment
	// keepalives (": ping ..."), which the SDK then fails to JSON-parse. Register
	// a wrapper that drops empty events before the SDK sees them.
	ssestream.RegisterDecoder("text/event-stream; charset=utf-8", func(rc io.ReadCloser) ssestream.Decoder {
		scn := bufio.NewScanner(rc)
		scn.Buffer(nil, bufio.MaxScanTokenSize<<9)
		return &skipEmptyDecoder{inner: &eventStreamDecoder{rc: rc, scn: scn}}
	})
}

// skipEmptyDecoder wraps the SDK's event stream decoder and skips events
// with empty data (caused by SSE comments followed by blank lines).
type skipEmptyDecoder struct {
	inner ssestream.Decoder
}

func (d *skipEmptyDecoder) Next() bool {
	for d.inner.Next() {
		if len(d.inner.Event().Data) == 0 {
			continue
		}
		return true
	}
	return false
}

func (d *skipEmptyDecoder) Event() ssestream.Event { return d.inner.Event() }
func (d *skipEmptyDecoder) Close() error           { return d.inner.Close() }
func (d *skipEmptyDecoder) Err() error             { return d.inner.Err() }

// eventStreamDecoder is a copy of the SDK's internal decoder since it's not exported.
type eventStreamDecoder struct {
	evt ssestream.Event
	rc  io.ReadCloser
	scn *bufio.Scanner
	err error
}

func (s *eventStreamDecoder) Next() bool {
	if s.err != nil {
		return false
	}
	event := ""
	data := bytes.NewBuffer(nil)
	for s.scn.Scan() {
		txt := s.scn.Bytes()
		if len(txt) == 0 {
			s.evt = ssestream.Event{Type: event, Data: data.Bytes()}
			return true
		}
		name, value, _ := bytes.Cut(txt, []byte(":"))
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch string(name) {
		case "":
			continue
		case "event":
			event = string(value)
		case "data":
			if _, s.err = data.Write(value); s.err != nil {
				return false
			}
			if _, s.err = data.WriteRune('\n'); s.err != nil {
				return false
			}
		}
	}
	if s.scn.Err() != nil {
		s.err = s.scn.Err()
	}
	return false
}

func (s *eventStreamDecoder) Event() ssestream.Event { return s.evt }
func (s *eventStreamDecoder) Close() error           { return s.rc.Close() }
func (s *eventStreamDecoder) Err() error             { return s.err }

// New creates a Chat Completions Completer using the given API key and options.
func New(apiKey string, opts ...Option) *Completer {
	cfg := applyClientOptions(opts)
	return &Completer{
		client:           newClient(apiKey, cfg),
		maxResponseBytes: cfg.maxResponseBytes,
	}
}

func applyClientOptions(opts []Option) clientConfig {
	var cfg clientConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func newClient(apiKey string, cfg clientConfig) *openai.Client {
	reqOpts := make([]option.RequestOption, 0, 2+len(cfg.headers))
	if apiKey != "" {
		reqOpts = append(reqOpts, option.WithAPIKey(apiKey))
	} else {
		reqOpts = append(reqOpts, option.WithAPIKey("unused"))
	}
	if cfg.baseURL != "" {
		reqOpts = append(reqOpts, option.WithBaseURL(cfg.baseURL))
	}
	for k, v := range cfg.headers {
		reqOpts = append(reqOpts, option.WithHeader(k, v))
	}
	if cfg.httpClient != nil {
		reqOpts = append(reqOpts, option.WithHTTPClient(cfg.httpClient))
	}
	client := openai.NewClient(reqOpts...)
	return &client
}

// reasoningEffortValues maps the provider-agnostic effort vocabulary to the
// reasoning_effort values accepted by OpenAI-compatible reasoning models.
// "off" disables reasoning ("none"); the remaining levels pass through
// unchanged.
var reasoningEffortValues = map[string]string{
	"off":     "none",
	"minimal": "minimal",
	"low":     "low",
	"medium":  "medium",
	"high":    "high",
	"xhigh":   "xhigh",
	"max":     "max",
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
	messages, err := translateMessages(params.SystemPrompt, params.Messages)
	if err != nil {
		return nil, err
	}

	sdkParams := openai.ChatCompletionNewParams{
		Model:    params.Model,
		Messages: messages,
		StreamOptions: openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: param.NewOpt(true),
		},
	}
	if params.MaxTokens > 0 {
		sdkParams.MaxCompletionTokens = param.NewOpt(int64(params.MaxTokens))
	}
	if len(params.Tools) > 0 {
		sdkParams.Tools = translateTools(params.Tools)
	}
	if params.ReasoningEffort != "" {
		effort := params.ReasoningEffort
		if v, ok := reasoningEffortValues[effort]; ok {
			effort = v
		}
		sdkParams.ReasoningEffort = shared.ReasoningEffort(effort)
	}

	stream := c.client.Chat.Completions.NewStreaming(ctx, sdkParams, requestOptions...)
	defer func() { _ = stream.Close() }()

	var deltas []core.Delta
	acc := openai.ChatCompletionAccumulator{}
	var cachedTokens int64
	var hasPromptUsage, hasCompletionUsage bool
	remaining := byteLimit

	for stream.Next() {
		chunk := stream.Current()
		if chunk.Usage.JSON.PromptTokens.Valid() {
			hasPromptUsage = true
		}
		if chunk.Usage.JSON.CompletionTokens.Valid() {
			hasCompletionUsage = true
		}
		if bounded {
			exceeded := false
			if len(chunk.Choices) > 1 {
				return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, errors.New("invalid provider stream")), nil
			}
			for _, choice := range chunk.Choices {
				if choice.Index != 0 {
					return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, errors.New("invalid provider stream")), nil
				}
				toolCount := 0
				if len(acc.Choices) > 0 {
					toolCount = len(acc.Choices[0].Message.ToolCalls)
				}
				for _, tc := range choice.Delta.ToolCalls {
					if tc.Index < 0 || tc.Index > int64(toolCount) {
						return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, errors.New("invalid provider stream")), nil
					}
					if tc.Index == int64(toolCount) {
						toolCount++
					}
					// Size-derived collection ceiling: empty id/name/argument
					// deltas consume no byte allowance, so the response byte
					// budget doubles as the tool-call count ceiling.
					if toolCount > byteLimit {
						exceeded = true
						break
					}
				}
				parts := []string{choice.Delta.Content, choice.Delta.Refusal}
				if raw := choice.Logprobs.RawJSON(); raw != "" && raw != "null" {
					parts = append(parts, raw)
				}
				for _, tc := range choice.Delta.ToolCalls {
					parts = append(parts, tc.ID, tc.Function.Name, tc.Function.Arguments)
				}
				for _, part := range parts {
					if len(part) > remaining {
						exceeded = true
						break
					}
					remaining -= len(part)
				}
				if exceeded {
					break
				}
			}
			if exceeded {
				if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
					acc.Usage = chunk.Usage
				}
				if chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
					cachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
				}
				return core.NewStreamIter(nil, boundedResponse(acc, cachedTokens), nil), nil
			}
		}
		if !acc.AddChunk(chunk) && bounded {
			return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, errors.New("invalid provider stream")), nil
		}
		// OpenAI emits usage on the final chunk only (when IncludeUsage is set),
		// and that chunk carries totals — not deltas — so the latest non-zero
		// value wins. Overwriting is safer than += against a future gateway
		// that might repeat the usage chunk and cause double-counting.
		if c := chunk.Usage.PromptTokensDetails.CachedTokens; c > 0 {
			cachedTokens = c
		}

		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			deltas = append(deltas, &core.StreamTextDelta{Text: chunk.Choices[0].Delta.Content})
		}
	}
	if err := stream.Err(); err != nil {
		classified := classifyOpenAIError("openai", err)
		if bounded {
			// Sanitize remote payload on bounded streams while keeping typed kind/status.
			var ce *core.CompletionError
			if errors.As(classified, &ce) {
				classified = &core.CompletionError{
					Kind:       ce.Kind,
					Provider:   ce.Provider,
					Code:       ce.Code,
					StatusCode: ce.StatusCode,
					Message:    "provider stream failed",
				}
			}
		}
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, classified), nil
	}

	// Clean SDK EOF (including [DONE]) is not evidence of a completed answer.
	// Require a native terminal finish before exposing any accumulated output.
	finish := ""
	if len(acc.Choices) > 0 {
		finish = acc.Choices[0].FinishReason
	}
	switch finish {
	case "stop", "length", "tool_calls", "content_filter", "function_call":
	default:
		return core.NewStreamIter(nil, core.CompleteResponse{Usage: buildResponse(acc, cachedTokens, false).Usage}, &core.CompletionError{
			Kind:     core.KindInterrupted,
			Provider: "openai",
			Message:  "incomplete provider stream",
		}), nil
	}

	resp := buildResponse(acc, cachedTokens, hasPromptUsage && hasCompletionUsage)
	if len(acc.Choices) > 0 && acc.Choices[0].Message.Refusal != "" {
		resp.StopReason = "refusal"
	}
	return core.NewStreamIter(deltas, resp, nil), nil
}

func buildResponse(acc openai.ChatCompletionAccumulator, cachedTokens int64, complete bool) core.CompleteResponse {
	var content []core.ContentBlock
	var stopReason string

	if len(acc.Choices) > 0 {
		msg := acc.Choices[0].Message
		if msg.Content != "" {
			content = append(content, &core.TextBlock{Text: msg.Content})
		}
		for _, tc := range msg.ToolCalls {
			content = append(content, &core.ToolCallBlock{
				ID:    tc.ID,
				Name:  tc.Function.Name,
				Input: json.RawMessage(tc.Function.Arguments),
			})
		}
		stopReason = normalizeStopReason(acc.Choices[0].FinishReason)
	}

	return core.CompleteResponse{
		Content:    content,
		StopReason: stopReason,
		Usage: core.Usage{
			InputTokens:  int(acc.Usage.PromptTokens),
			OutputTokens: int(acc.Usage.CompletionTokens),
			// The v1 SDK accumulator doesn't propagate PromptTokensDetails, so
			// the caller sources CachedTokens directly from the streaming chunks.
			// CacheCreationInputTokens stays zero — OpenAI auto-caches with no
			// concept of an explicit cache write.
			CacheReadInputTokens: int(cachedTokens),
			Complete:             complete,
		},
	}
}

func normalizeStopReason(reason string) string {
	switch reason {
	case "stop":
		return "end_turn"
	case "tool_calls":
		return "tool_use"
	default:
		return reason
	}
}

func translateMessages(systemPrompt string, msgs []core.Message) ([]openai.ChatCompletionMessageParamUnion, error) {
	var result []openai.ChatCompletionMessageParamUnion
	if systemPrompt != "" {
		result = append(result, openai.SystemMessage(systemPrompt))
	}
	for _, msg := range msgs {
		if msg.Replay != nil && msg.Replay.Provider != "openai" {
			return nil, &core.CompletionError{
				Kind:     core.KindInvalidProposal,
				Provider: "openai",
				Message:  fmt.Sprintf("mismatched replay provider %q", msg.Replay.Provider),
			}
		}
		switch msg.Role {
		case core.RoleUser:
			for _, block := range msg.Content {
				switch b := block.(type) {
				case *core.TextBlock:
					result = append(result, openai.UserMessage(b.Text))
				case *core.ToolResultBlock:
					result = append(result, openai.ToolMessage(b.Output, b.ID))
				}
			}
		case core.RoleAssistant:
			result = append(result, translateAssistantMessage(msg))
		}
	}
	return result, nil
}

func translateAssistantMessage(msg core.Message) openai.ChatCompletionMessageParamUnion {
	var toolCalls []openai.ChatCompletionMessageToolCallParam
	var textContent string
	for _, block := range msg.Content {
		switch b := block.(type) {
		case *core.TextBlock:
			textContent = b.Text
		case *core.ToolCallBlock:
			toolCalls = append(toolCalls, openai.ChatCompletionMessageToolCallParam{
				ID: b.ID,
				Function: openai.ChatCompletionMessageToolCallFunctionParam{
					Name:      b.Name,
					Arguments: string(b.Input),
				},
			})
		}
	}
	am := openai.AssistantMessage(textContent)
	if len(toolCalls) > 0 {
		am.OfAssistant.ToolCalls = toolCalls
	}
	return am
}

func translateTools(tools []core.ToolDef) []openai.ChatCompletionToolParam {
	result := make([]openai.ChatCompletionToolParam, len(tools))
	for i, t := range tools {
		var schema shared.FunctionParameters
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			panic(fmt.Sprintf("failed to unmarshal tool schema for %q: %v", t.Name, err))
		}
		result[i] = openai.ChatCompletionToolParam{
			Function: shared.FunctionDefinitionParam{
				Name:        t.Name,
				Description: param.NewOpt(t.Description),
				Parameters:  schema,
			},
		}
	}
	return result
}

// Overflow never returns text or executable arguments, even from earlier chunks.
func boundedResponse(acc openai.ChatCompletionAccumulator, cachedTokens int64) core.CompleteResponse {
	resp := buildResponse(acc, cachedTokens, false)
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
