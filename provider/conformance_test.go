package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/provider/anthropic"
	"github.com/nickethier/agentkit/provider/openai"
)

type providerAdapter struct {
	name string
	new  func(t *testing.T, url string, client *http.Client, maxBytes int) core.Completer

	// SSE payloads for each conformance scenario.
	interruptedAfterToolCall func() string
	tokenLimitAfterToolCall  func() string
	refusal                  func() string
	oversizedText            func() string
	oversizedToolArgs        func() string
	explicitZeroUsage        func() string
	mismatchedReplayProvider string
}

func anthropicSSE(event, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data)
}

func responsesSSE(event, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data)
}

func adapters() []providerAdapter {
	return []providerAdapter{
		{
			name: "anthropic",
			new: func(_ *testing.T, url string, client *http.Client, maxBytes int) core.Completer {
				c := sdk.NewClient(
					anthropicopt.WithAPIKey("test-key"),
					anthropicopt.WithBaseURL(url),
					anthropicopt.WithHTTPClient(client),
				)
				if maxBytes > 0 {
					return anthropic.New(&c, anthropic.WithMaxResponseBytes(maxBytes))
				}
				return anthropic.New(&c)
			},
			interruptedAfterToolCall: func() string {
				// Complete tool block + message_delta, but NO message_stop.
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{}}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"ok\"}"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
			},
			tokenLimitAfterToolCall: func() string {
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":12,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{}}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"ok\"}"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":64}}`) +
					anthropicSSE("message_stop", `{"type":"message_stop"}`)
			},
			refusal: func() string {
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_3","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cannot comply"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":3}}`) +
					anthropicSSE("message_stop", `{"type":"message_stop"}`)
			},
			oversizedText: func() string {
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_4","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"0123456789abcdef0123456789"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`) +
					anthropicSSE("message_stop", `{"type":"message_stop"}`)
			},
			oversizedToolArgs: func() string {
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_5","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{}}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"0123456789abcdef0123456789\"}"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}`) +
					anthropicSSE("message_stop", `{"type":"message_stop"}`)
			},
			explicitZeroUsage: func() string {
				return anthropicSSE("message_start", `{"type":"message_start","message":{"id":"msg_6","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":0,"output_tokens":0}}}`) +
					anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
					anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`) +
					anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
					anthropicSSE("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`) +
					anthropicSSE("message_stop", `{"type":"message_stop"}`)
			},
			mismatchedReplayProvider: openai.ResponsesReplayProvider,
		},
		{
			name: "openai-responses",
			new: func(_ *testing.T, url string, client *http.Client, maxBytes int) core.Completer {
				opts := []openai.Option{openai.WithBaseURL(url), openai.WithHTTPClient(client)}
				if maxBytes > 0 {
					opts = append(opts, openai.WithMaxResponseBytes(maxBytes))
				}
				return openai.NewResponses("test-key", opts...)
			},
			interruptedAfterToolCall: func() string {
				return responsesSSE("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","delta":"{\"q\":\"ok\"}"}`)
			},
			tokenLimitAfterToolCall: func() string {
				return responsesSSE("response.incomplete", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"ok\"}"}],"usage":{"input_tokens":12,"output_tokens":64,"input_tokens_details":{"cached_tokens":0}}}}`)
			},
			refusal: func() string {
				return responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"refusal","refusal":"cannot comply"}]}],"usage":{"input_tokens":10,"output_tokens":3,"input_tokens_details":{"cached_tokens":0}}}}`)
			},
			oversizedText: func() string {
				return responsesSSE("response.output_text.delta", `{"type":"response.output_text.delta","delta":"0123456789abcdef0123456789"}`) +
					responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"0123456789abcdef0123456789"}]}],"usage":{"input_tokens":10,"output_tokens":8,"input_tokens_details":{"cached_tokens":0}}}}`)
			},
			oversizedToolArgs: func() string {
				return responsesSSE("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","delta":"{\"q\":\"0123456789abcdef0123456789\"}"}`) +
					responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"0123456789abcdef0123456789\"}"}],"usage":{"input_tokens":10,"output_tokens":8,"input_tokens_details":{"cached_tokens":0}}}}`)
			},
			explicitZeroUsage: func() string {
				return responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}}`)
			},
			mismatchedReplayProvider: "anthropic",
		},
		{
			name: "openai-chat",
			new: func(_ *testing.T, url string, client *http.Client, maxBytes int) core.Completer {
				opts := []openai.Option{openai.WithBaseURL(url), openai.WithHTTPClient(client)}
				if maxBytes > 0 {
					opts = append(opts, openai.WithMaxResponseBytes(maxBytes))
				}
				return openai.New("test-key", opts...)
			},
			interruptedAfterToolCall: func() string {
				return "data: " + `{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"ok\"}"}}]}}]}` + "\n\n"
			},
			tokenLimitAfterToolCall: func() string {
				return "data: " + `{"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"ok\"}"}}]}}]}` + "\n\n" +
					"data: " + `{"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\n" +
					"data: " + `{"id":"c2","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":64}}` + "\n\n" +
					"data: [DONE]\n\n"
			},
			refusal: func() string {
				return "data: " + `{"id":"c3","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","refusal":"cannot comply"}}]}` + "\n\n" +
					"data: " + `{"id":"c3","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
					"data: " + `{"id":"c3","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n\n" +
					"data: [DONE]\n\n"
			},
			oversizedText: func() string {
				return "data: " + `{"id":"c4","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"0123456789abcdef0123456789"}}]}` + "\n\n" +
					"data: " + `{"id":"c4","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
					"data: [DONE]\n\n"
			},
			oversizedToolArgs: func() string {
				return "data: " + `{"id":"c5","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"0123456789abcdef0123456789\"}"}}]}}]}` + "\n\n" +
					"data: " + `{"id":"c5","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
					"data: [DONE]\n\n"
			},
			explicitZeroUsage: func() string {
				return "data: " + `{"id":"c6","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}` + "\n\n" +
					"data: " + `{"id":"c6","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
					"data: " + `{"id":"c6","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n" +
					"data: [DONE]\n\n"
			},
			mismatchedReplayProvider: openai.ResponsesReplayProvider,
		},
	}
}

func sseServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProviderSingleTurnConformance(t *testing.T) {
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			for _, statusCode := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout} {
				t.Run(fmt.Sprintf("http %d with max retries 0 sees exactly one attempt", statusCode), func(t *testing.T) {
					var attempts atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						attempts.Add(1)
						_, _ = io.Copy(io.Discard, r.Body)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(statusCode)
						_, _ = io.WriteString(w, `{"error":{"type":"transient_error","code":"transient","message":"retry later"}}`)
					}))
					defer srv.Close()

					c := a.new(t, srv.URL, srv.Client(), 0)
					resp, err := core.Complete(context.Background(), c, core.CompleteParams{
						Model:    "test-model",
						Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
					}.WithMaxRetries(0))
					if !errors.Is(err, core.ErrTransient) {
						t.Fatalf("err = %v, want ErrTransient", err)
					}
					var ce *core.CompletionError
					if !errors.As(err, &ce) || ce.StatusCode != statusCode {
						t.Fatalf("CompletionError = %+v, want StatusCode %d", ce, statusCode)
					}
					if attempts.Load() != 1 {
						t.Fatalf("attempts = %d, want 1", attempts.Load())
					}
					if len(resp.Content) != 0 {
						t.Fatalf("%d response exposed content: %+v", statusCode, resp.Content)
					}
				})
			}

			for _, bounded := range []int{0, 4096} {
				mode := "unbounded"
				if bounded > 0 {
					mode = "bounded"
				}
				t.Run("interrupted stream withholds tool call ("+mode+")", func(t *testing.T) {
					srv := sseServer(t, a.interruptedAfterToolCall())
					c := a.new(t, srv.URL, srv.Client(), bounded)
					resp, err := core.Complete(context.Background(), c, core.CompleteParams{
						Model:    "test-model",
						Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
					}.WithMaxRetries(0))
					if !errors.Is(err, core.ErrInterrupted) {
						t.Fatalf("err = %v, want ErrInterrupted", err)
					}
					if len(resp.Content) != 0 {
						t.Fatalf("interrupted stream exposed content: %+v", resp.Content)
					}
					if resp.Usage.Complete {
						t.Fatalf("interrupted stream marked usage complete: %+v", resp.Usage)
					}
				})
			}

			t.Run("token limit after valid tool call withholds call and keeps usage", func(t *testing.T) {
				srv := sseServer(t, a.tokenLimitAfterToolCall())
				c := a.new(t, srv.URL, srv.Client(), 0)
				resp, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "test-model",
					Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrTokenLimit) {
					t.Fatalf("err = %v, want ErrTokenLimit", err)
				}
				if len(resp.Content) != 0 {
					t.Fatalf("token-limit turn exposed actionable calls: %+v", resp.Content)
				}
				if !resp.Usage.Complete || resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 64 {
					t.Fatalf("usage = %+v, want complete 12/64", resp.Usage)
				}
			})

			t.Run("refusal returns ErrRejected with zero calls", func(t *testing.T) {
				srv := sseServer(t, a.refusal())
				c := a.new(t, srv.URL, srv.Client(), 0)
				resp, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "test-model",
					Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrRejected) {
					t.Fatalf("err = %v, want ErrRejected", err)
				}
				if len(resp.Content) != 0 {
					t.Fatalf("refusal exposed content: %+v", resp.Content)
				}
			})

			t.Run("max response bytes caps text deltas without partial calls", func(t *testing.T) {
				srv := sseServer(t, a.oversizedText())
				c := a.new(t, srv.URL, srv.Client(), 10)
				resp, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "test-model",
					Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrTokenLimit) {
					t.Fatalf("err = %v, want ErrTokenLimit", err)
				}
				if len(resp.Content) != 0 {
					t.Fatalf("oversized text exposed content: %+v", resp.Content)
				}
			})

			t.Run("max response bytes caps function arguments without partial calls", func(t *testing.T) {
				srv := sseServer(t, a.oversizedToolArgs())
				c := a.new(t, srv.URL, srv.Client(), 10)
				resp, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "test-model",
					Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrTokenLimit) {
					t.Fatalf("err = %v, want ErrTokenLimit", err)
				}
				if len(resp.Content) != 0 {
					t.Fatalf("oversized tool args exposed partial calls: %+v", resp.Content)
				}
			})

			t.Run("explicit zero usage sets Complete true", func(t *testing.T) {
				srv := sseServer(t, a.explicitZeroUsage())
				c := a.new(t, srv.URL, srv.Client(), 0)
				resp, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "test-model",
					Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
				}.WithMaxRetries(0))
				if err != nil {
					t.Fatalf("Complete: %v", err)
				}
				if !resp.Usage.Complete || resp.Usage.InputTokens != 0 || resp.Usage.OutputTokens != 0 {
					t.Fatalf("usage = %+v, want complete 0/0", resp.Usage)
				}
			})

			t.Run("mismatched replay provider rejected", func(t *testing.T) {
				srv := sseServer(t, a.explicitZeroUsage())
				c := a.new(t, srv.URL, srv.Client(), 0)
				_, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model: "test-model",
					Messages: []core.Message{{
						Role:    core.RoleAssistant,
						Content: []core.ContentBlock{&core.TextBlock{Text: "prev"}},
						Replay:  &core.ReplayData{Provider: a.mismatchedReplayProvider, Items: []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}},
					}},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrInvalidProposal) {
					t.Fatalf("err = %v, want ErrInvalidProposal", err)
				}
			})
		})
	}
}

func TestOpenAIResponsesSpecificContract(t *testing.T) {
	t.Run("unsupported output item rejected", func(t *testing.T) {
		body := responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"web_search_call","status":"completed","id":"ws_1"}],"usage":{"input_tokens":5,"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}`)
		srv := sseServer(t, body)
		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()))
		resp, err := core.Complete(context.Background(), c, core.CompleteParams{Model: "gpt-4.1"}.WithMaxRetries(0))
		if !errors.Is(err, core.ErrUnsupportedOutput) {
			t.Fatalf("err = %v, want ErrUnsupportedOutput", err)
		}
		if len(resp.Content) != 0 || !resp.Usage.Complete {
			t.Fatalf("resp = %+v", resp)
		}
	})

	t.Run("response.failed preserves final usage and structured code", func(t *testing.T) {
		body := responsesSSE("response.failed", `{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"quota"},"usage":{"input_tokens":30,"output_tokens":4,"input_tokens_details":{"cached_tokens":0}}}}`)
		srv := sseServer(t, body)
		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()))
		resp, err := core.Complete(context.Background(), c, core.CompleteParams{Model: "gpt-4.1"}.WithMaxRetries(0))
		if !errors.Is(err, core.ErrTransient) {
			t.Fatalf("err = %v, want ErrTransient", err)
		}
		var ce *core.CompletionError
		if !errors.As(err, &ce) || ce.Code != "rate_limit_exceeded" {
			t.Fatalf("CompletionError = %+v, want code rate_limit_exceeded", ce)
		}
		if !resp.Usage.Complete || resp.Usage.InputTokens != 30 || resp.Usage.OutputTokens != 4 {
			t.Fatalf("usage = %+v, want complete 30/4", resp.Usage)
		}
	})

	t.Run("ToolResultBlock IsError distinguishes identical payloads", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":10,"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}`))
		}))
		defer srv.Close()

		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()))
		_, err := core.Complete(context.Background(), c, core.CompleteParams{
			Model: "gpt-4.1",
			Messages: []core.Message{
				{Role: core.RoleUser, Content: []core.ContentBlock{
					&core.ToolResultBlock{ID: "call-ok", Output: "not found", IsError: false},
					&core.ToolResultBlock{ID: "call-err", Output: "not found", IsError: true},
				}},
			},
		}.WithMaxRetries(0))
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		items := captured["input"].([]any)
		okOut := items[0].(map[string]any)["output"].(string)
		errOut := items[1].(map[string]any)["output"].(string)
		if okOut != "not found" {
			t.Errorf("success output = %q, want %q", okOut, "not found")
		}
		if errOut != openai.ToolErrorPrefix+"not found" {
			t.Errorf("error output = %q, want %q", errOut, openai.ToolErrorPrefix+"not found")
		}
	})

	t.Run("stateless replay JSON round-trip preserves reasoning encrypted_content and item order", func(t *testing.T) {
		var turn int
		var turn2Body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			turn++
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if turn == 1 {
				_, _ = io.WriteString(w, responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs_42","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"enc_secret_xyz"},{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"checking"}]},{"type":"function_call","status":"completed","call_id":"call_99","name":"lookup","arguments":"{ \"id\": 7, \"tag\": \"<a&b>\" }"}],"usage":{"input_tokens":15,"output_tokens":9,"input_tokens_details":{"cached_tokens":0}}}}`))
				return
			}
			_ = json.Unmarshal(raw, &turn2Body)
			_, _ = io.WriteString(w, responsesSSE("response.completed", `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"all good"}]}],"usage":{"input_tokens":20,"output_tokens":3,"input_tokens_details":{"cached_tokens":0}}}}`))
		}))
		defer srv.Close()

		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()))
		resp1, err := core.Complete(context.Background(), c, core.CompleteParams{
			Model:    "gpt-4.1",
			Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "check 7"}}}},
		}.WithMaxRetries(0))
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}

		// Serialize turn 1 assistant message to JSON and restore it.
		msgJSON, err := json.Marshal(core.AssistantMessage(resp1))
		if err != nil {
			t.Fatalf("marshal assistant message: %v", err)
		}
		var restored core.Message
		if err := json.Unmarshal(msgJSON, &restored); err != nil {
			t.Fatalf("unmarshal assistant message: %v", err)
		}

		_, err = core.Complete(context.Background(), c, core.CompleteParams{
			Model: "gpt-4.1",
			Messages: []core.Message{
				{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "check 7"}}},
				restored,
				core.ToolResultMessage([]*core.ToolResultBlock{{ID: "call_99", Output: "ok"}}),
			},
		}.WithMaxRetries(0))
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}

		items := turn2Body["input"].([]any)
		// Expected order: user message, reasoning, assistant message, function_call, function_call_output.
		if len(items) != 5 {
			t.Fatalf("turn 2 input len = %d, want 5: %v", len(items), items)
		}
		reasoning := items[1].(map[string]any)
		if reasoning["type"] != "reasoning" || reasoning["encrypted_content"] != "enc_secret_xyz" {
			t.Errorf("reasoning item = %v", reasoning)
		}
		fc := items[3].(map[string]any)
		if fc["type"] != "function_call" || fc["call_id"] != "call_99" {
			t.Errorf("function_call item = %v", fc)
		}
		if fc["arguments"] != `{ "id": 7, "tag": "<a&b>" }` {
			t.Errorf("replay changed original arguments: %v", fc["arguments"])
		}
		fco := items[4].(map[string]any)
		if fco["type"] != "function_call_output" || fco["call_id"] != "call_99" || !strings.EqualFold(fco["output"].(string), "ok") {
			t.Errorf("function_call_output item = %v", fco)
		}
	})

	t.Run("large encrypted_content bounded by WithMaxResponseBytes", func(t *testing.T) {
		huge := strings.Repeat("x", 200)
		body := responsesSSE("response.completed", fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":%q},{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}`, huge))
		srv := sseServer(t, body)
		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()), openai.WithMaxResponseBytes(64))
		resp, err := core.Complete(context.Background(), c, core.CompleteParams{Model: "gpt-4.1"}.WithMaxRetries(0))
		if !errors.Is(err, core.ErrTokenLimit) {
			t.Fatalf("err = %v, want ErrTokenLimit", err)
		}
		if len(resp.Content) != 0 || resp.Replay != nil {
			t.Fatalf("oversized replay exposed content/replay: %+v", resp)
		}
		if !resp.Usage.Complete || resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 2 {
			t.Fatalf("usage = %+v, want complete 10/2", resp.Usage)
		}
	})

	t.Run("edited restored message or invalid replay rejected before HTTP", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		c := openai.NewResponses("test-key", openai.WithBaseURL(srv.URL), openai.WithHTTPClient(srv.Client()))

		validItems := []json.RawMessage{
			json.RawMessage(`{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"original secret"}]}`),
		}
		for _, tc := range []struct {
			name string
			msg  core.Message
		}{
			{
				name: "redacted text",
				msg: core.Message{
					Role:    core.RoleAssistant,
					Content: []core.ContentBlock{&core.TextBlock{Text: "[REDACTED]"}},
					Replay:  &core.ReplayData{Provider: openai.ResponsesReplayProvider, Items: validItems},
				},
			},
			{
				name: "edited integer beyond float64 precision",
				msg: core.Message{
					Role: core.RoleAssistant,
					Content: []core.ContentBlock{
						&core.ToolCallBlock{ID: "c", Name: "lookup", Input: json.RawMessage(`{"id":9007199254740993}`)},
					},
					Replay: &core.ReplayData{Provider: openai.ResponsesReplayProvider, Items: []json.RawMessage{
						json.RawMessage(`{"type":"function_call","call_id":"c","name":"lookup","arguments":"{\"id\":9007199254740992}"}`),
					}},
				},
			},
			{
				name: "empty replay items",
				msg: core.Message{
					Role:    core.RoleAssistant,
					Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}},
					Replay:  &core.ReplayData{Provider: openai.ResponsesReplayProvider, Items: nil},
				},
			},
			{
				name: "replay on user message",
				msg: core.Message{
					Role:    core.RoleUser,
					Content: []core.ContentBlock{&core.TextBlock{Text: "original secret"}},
					Replay:  &core.ReplayData{Provider: openai.ResponsesReplayProvider, Items: validItems},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := core.Complete(context.Background(), c, core.CompleteParams{
					Model:    "gpt-4.1",
					Messages: []core.Message{tc.msg},
				}.WithMaxRetries(0))
				if !errors.Is(err, core.ErrInvalidProposal) {
					t.Fatalf("err = %v, want ErrInvalidProposal", err)
				}
			})
		}
		if requests.Load() != 0 {
			t.Fatalf("invalid replay sent %d HTTP requests, want 0", requests.Load())
		}
	})
}

func TestAnthropicUsageFieldCompleteness(t *testing.T) {
	for _, bounded := range []int{0, 4096} {
		mode := "unbounded"
		if bounded > 0 {
			mode = "bounded"
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				startUsage string
				deltaUsage string
				want       core.Usage
			}{
				{"missing input", `{"output_tokens":0}`, `{"output_tokens":5}`, core.Usage{OutputTokens: 5}},
				{"missing final output", `{"input_tokens":10,"output_tokens":0}`, `{}`, core.Usage{InputTokens: 10}},
				{"explicit zeros", `{"input_tokens":0,"output_tokens":0}`, `{"output_tokens":0}`, core.Usage{Complete: true}},
				{"input only in delta", `{"output_tokens":0}`, `{"input_tokens":100,"output_tokens":25}`, core.Usage{InputTokens: 100, OutputTokens: 25, Complete: true}},
				{
					"delta updates input and cache totals",
					`{"input_tokens":1,"cache_read_input_tokens":2,"cache_creation_input_tokens":3}`,
					`{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"output_tokens":4}`,
					core.Usage{InputTokens: 15, CacheCreationInputTokens: 5, OutputTokens: 4, Complete: true},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := anthropicSSE("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":%s}}`, tc.startUsage)) +
						anthropicSSE("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
						anthropicSSE("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`) +
						anthropicSSE("content_block_stop", `{"type":"content_block_stop","index":0}`) +
						anthropicSSE("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":%s}`, tc.deltaUsage)) +
						anthropicSSE("message_stop", `{"type":"message_stop"}`)
					srv := sseServer(t, body)
					client := sdk.NewClient(
						anthropicopt.WithAPIKey("test-key"),
						anthropicopt.WithBaseURL(srv.URL),
						anthropicopt.WithHTTPClient(srv.Client()),
					)
					var c core.Completer
					if bounded > 0 {
						c = anthropic.New(&client, anthropic.WithMaxResponseBytes(bounded))
					} else {
						c = anthropic.New(&client)
					}
					resp, err := core.Complete(context.Background(), c, core.CompleteParams{
						Model:    "claude-sonnet-4-6",
						Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
					}.WithMaxRetries(0))
					if err != nil {
						t.Fatalf("Complete: %v", err)
					}
					if resp.Usage != tc.want {
						t.Fatalf("Usage = %+v, want %+v", resp.Usage, tc.want)
					}
				})
			}
		})
	}
}
