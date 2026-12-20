package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

func responseEvent(kind, body string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", kind, body)
}
func completedResponse(output, status, reason string) string {
	return responseEvent("response.completed", fmt.Sprintf(`{"type":"response.completed","response":{"status":%q,"incomplete_details":{"reason":%q},"output":%s,"usage":{"input_tokens":20,"output_tokens":5,"input_tokens_details":{"cached_tokens":8}}}}`, status, reason, output))
}
func responseServer(t *testing.T, events string, check func(*http.Request, map[string]any)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req map[string]any
		if err := json.Unmarshal(b, &req); err != nil {
			t.Error(err)
			return
		}
		if check != nil {
			check(r, req)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, events)
	}))
}
func runResponse(t *testing.T, srv *httptest.Server, p core.CompleteParams) ([]string, core.CompleteResponse, error) {
	t.Helper()
	it, err := NewResponses("test-key", WithBaseURL(srv.URL)).Stream(context.Background(), p)
	if err != nil {
		return nil, core.CompleteResponse{}, err
	}
	var deltas []string
	for it.Next() {
		if d, ok := it.Value().(*core.StreamTextDelta); ok {
			deltas = append(deltas, d.Text)
		}
	}
	return deltas, it.Response(), it.Err()
}

// Check our request-option forwarding, not the SDK's retry policy matrix.
func TestResponsesStreamForwardsMaxRetries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		params        core.CompleteParams
		clientRetries int
		wantRequests  int32
		wantError     bool
	}{
		{name: "nil_preserves_client_default", clientRetries: 1, wantRequests: 2},
		{name: "zero_overrides_client_default", params: core.CompleteParams{}.WithMaxRetries(0), clientRetries: 1, wantRequests: 1, wantError: true},
		{name: "positive_overrides_client_default", params: core.CompleteParams{}.WithMaxRetries(1), clientRetries: 0, wantRequests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "remote failure")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedResponse(`[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]`, "completed", ""))
			}))
			defer srv.Close()
			client := openai.NewClient(option.WithAPIKey("test"), option.WithBaseURL(srv.URL), option.WithHTTPClient(srv.Client()), option.WithMaxRetries(tc.clientRetries))
			c := &ResponsesCompleter{client: &client}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			params := tc.params
			params.Model = "gpt-4.1"
			it, err := c.Stream(ctx, params)
			if requests.Load() != tc.wantRequests {
				t.Errorf("requests=%d, want %d", requests.Load(), tc.wantRequests)
			}
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if tc.wantError {
				if it.Err() == nil {
					t.Fatal("missing HTTP failure")
				}
				return
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			resp := it.Response()
			if resp.StopReason != "end_turn" || len(resp.Content) != 1 || resp.Content[0].(*core.TextBlock).Text != "ok" {
				t.Fatalf("response=%+v", resp)
			}
		})
	}
}

func TestResponsesStreamRejectsNegativeMaxRetries(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer srv.Close()
	it, err := NewResponses("test-key", WithBaseURL(srv.URL), WithHTTPClient(srv.Client())).Stream(context.Background(), core.CompleteParams{Model: "test"}.WithMaxRetries(-1))
	if err == nil || it != nil {
		t.Fatalf("invalid retries must fail before dispatch: iterator=%v err=%v", it, err)
	}
	if requests.Load() != 0 {
		t.Fatal("invalid configuration reached network")
	}
}

func TestResponsesTextKeepaliveAndRequest(t *testing.T) {
	events := responseEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"Hello"}`) + ": ping\r\n\r\n" + responseEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":" world"}`) + completedResponse(`[{"type":"message","content":[{"type":"output_text","text":"Hello world"}]}]`, "completed", "") + "data: [DONE]\n\n"
	srv := responseServer(t, events, func(r *http.Request, b map[string]any) {
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("path/header: %s %v", r.URL.Path, r.Header)
		}
		if b["store"] != false || b["instructions"] != "Be helpful" || b["max_output_tokens"] != float64(42) || b["stream"] != true {
			t.Errorf("request: %v", b)
		}
		// The gateway's Responses route rejects extra_headers with 400
		// unknown_parameter, unlike its chat completions route.
		if _, ok := b["extra_headers"]; ok {
			t.Errorf("extra_headers must not be sent: %v", b)
		}
	})
	defer srv.Close()
	ds, resp, err := runResponse(t, srv, core.CompleteParams{Model: "gpt-4.1", SystemPrompt: "Be helpful", MaxTokens: 42, Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ds, []string{"Hello", " world"}) || resp.StopReason != "end_turn" || len(resp.Content) != 1 || resp.Content[0].(*core.TextBlock).Text != "Hello world" || resp.Usage.InputTokens != 20 || resp.Usage.OutputTokens != 5 || resp.Usage.CacheReadInputTokens != 8 {
		t.Errorf("deltas=%v response=%+v", ds, resp)
	}
}
func TestResponsesToolRoundTripAndEfforts(t *testing.T) {
	for _, tc := range []struct{ effort, want string }{{"off", "none"}, {"minimal", "low"}, {"low", "low"}, {"medium", "medium"}, {"high", "high"}, {"xhigh", "xhigh"}, {"max", "max"}, {"", ""}} {
		t.Run(tc.effort, func(t *testing.T) {
			srv := responseServer(t, completedResponse(`[{"type":"function_call","call_id":"call-2","name":"grep","arguments":"{\"q\":\"bar\"}"}]`, "completed", ""), func(_ *http.Request, b map[string]any) {
				if b["store"] != false {
					t.Errorf("store: %v", b)
				}
				reasoning, present := b["reasoning"]
				if tc.want == "" {
					if present {
						t.Errorf("unexpected reasoning: %v", reasoning)
					}
				} else if !present || reasoning.(map[string]any)["effort"] != tc.want {
					t.Errorf("reasoning: %v", reasoning)
				}
				input := b["input"].([]any)
				want := []map[string]any{{"type": "message", "role": "user", "content": "search"}, {"type": "message", "role": "assistant", "content": "looking"}, {"type": "function_call", "call_id": "call-1", "name": "grep", "arguments": `{"q":"foo"}`}, {"type": "function_call_output", "call_id": "call-1", "output": "found"}}
				if len(input) != len(want) {
					t.Fatalf("input: %v", input)
				}
				for i, item := range input {
					got := item.(map[string]any)
					for k, v := range want[i] {
						if got[k] != v {
							t.Errorf("input[%d].%s=%v want %v", i, k, got[k], v)
						}
					}
				}
				tools := b["tools"].([]any)
				tool := tools[0].(map[string]any)
				if tool["type"] != "function" || tool["name"] != "grep" || tool["description"] != "search" || tool["parameters"].(map[string]any)["type"] != "object" {
					t.Errorf("tools: %v", tools)
				}
			})
			defer srv.Close()
			_, resp, err := runResponse(t, srv, core.CompleteParams{Model: "gpt-4.1", ReasoningEffort: tc.effort, Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "search"}}}, {Role: core.RoleAssistant, Content: []core.ContentBlock{&core.TextBlock{Text: "looking"}, &core.ToolCallBlock{ID: "call-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)}}}, {Role: core.RoleUser, Content: []core.ContentBlock{&core.ToolResultBlock{ID: "call-1", Output: "found"}}}}, Tools: []core.ToolDef{{Name: "grep", Description: "search", Schema: json.RawMessage(`{"type":"object"}`)}}})
			if err != nil {
				t.Fatal(err)
			}
			if resp.StopReason != "tool_use" || len(resp.Content) != 1 {
				t.Fatalf("response: %+v", resp)
			}
			call, ok := resp.Content[0].(*core.ToolCallBlock)
			if !ok || call.ID != "call-2" || call.Name != "grep" || string(call.Input) != `{"q":"bar"}` {
				t.Errorf("call: %+v", resp.Content[0])
			}
		})
	}
}
func TestResponsesIncompleteAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		events   string
		wantKind error
		wantSub  string
	}{
		{"incomplete", responseEvent("response.incomplete", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`), core.ErrTokenLimit, "max_output_tokens"},
		{"failed", responseEvent("response.failed", `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"gateway failed"}}}`), core.ErrTransient, "gateway failed"},
		{"error", responseEvent("error", `{"type":"error","code":"invalid_request","message":"bad request"}`), core.ErrRejected, "bad request"},
		{"truncated stream", responseEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"partial"}`), core.ErrInterrupted, "without terminal event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := responseServer(t, tc.events, nil)
			defer srv.Close()
			_, resp, err := runResponse(t, srv, core.CompleteParams{Model: "gpt-4.1"})
			if err == nil {
				t.Fatalf("expected error, got resp=%+v", resp)
			}
			if !errors.Is(err, tc.wantKind) {
				t.Errorf("err=%v, want errors.Is(_, %v)", err, tc.wantKind)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("err=%q, want substring %q", err.Error(), tc.wantSub)
			}
			if len(resp.Content) != 0 {
				t.Errorf("failed response exposed content: %+v", resp.Content)
			}
		})
	}
}
