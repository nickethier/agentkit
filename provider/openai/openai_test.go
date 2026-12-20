package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

// --- OpenAI SSE test helpers ---

func sseData(data string) string {
	return fmt.Sprintf("data: %s\n\n", data)
}

func roleChunk() string {
	return sseData(`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`)
}

func textChunk(content string) string {
	escaped, _ := json.Marshal(content)
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[{"index":0,"delta":{"content":%s},"finish_reason":null}]}`,
		escaped,
	))
}

func finishChunk(reason string) string {
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[{"index":0,"delta":{},"finish_reason":"%s"}]}`,
		reason,
	))
}

func usageChunk(promptTokens, completionTokens int) string {
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
		promptTokens, completionTokens, promptTokens+completionTokens,
	))
}

func usageChunkWithCache(promptTokens, completionTokens, cachedTokens int) string {
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`,
		promptTokens, completionTokens, promptTokens+completionTokens, cachedTokens,
	))
}

func textHandlerWithCache(text string, promptTokens, completionTokens, cachedTokens int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(roleChunk())
		sb.WriteString(textChunk(text))
		sb.WriteString(finishChunk("stop"))
		sb.WriteString(usageChunkWithCache(promptTokens, completionTokens, cachedTokens))
		sb.WriteString(doneChunk())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

func doneChunk() string {
	return "data: [DONE]\n\n"
}

func textHandler(text string, promptTokens, completionTokens int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(roleChunk())
		sb.WriteString(textChunk(text))
		sb.WriteString(finishChunk("stop"))
		sb.WriteString(usageChunk(promptTokens, completionTokens))
		sb.WriteString(doneChunk())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

// toolCallStartChunk returns a chunk that begins a tool call.
func toolCallStartChunk(index int, id, name string) string {
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":"%s","type":"function","function":{"name":"%s","arguments":""}}]},"finish_reason":null}]}`,
		index, id, name,
	))
}

// toolCallArgsChunk returns a chunk with incremental tool call arguments.
func toolCallArgsChunk(index int, partialArgs string) string {
	escaped, _ := json.Marshal(partialArgs)
	return sseData(fmt.Sprintf(
		`{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1234567890,"model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]},"finish_reason":null}]}`,
		index, escaped,
	))
}

// toolCallHandler returns an HTTP handler that streams a tool call response.
func toolCallHandler(toolName, toolID, toolArgs string, promptTokens, completionTokens int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(roleChunk())
		sb.WriteString(toolCallStartChunk(0, toolID, toolName))
		sb.WriteString(toolCallArgsChunk(0, toolArgs))
		sb.WriteString(finishChunk("tool_calls"))
		sb.WriteString(usageChunk(promptTokens, completionTokens))
		sb.WriteString(doneChunk())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

func TestCompleterStreamTextOnly(t *testing.T) {
	server := httptest.NewServer(textHandler("Hello world", 10, 5))
	t.Cleanup(server.Close)

	completer := New("test-key", WithBaseURL(server.URL))

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "gpt-4o",
		SystemPrompt: "You are helpful.",
		Messages:     []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "Hi"}}}},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	var texts []string
	for iter.Next() {
		if d, ok := iter.Value().(*core.StreamTextDelta); ok {
			texts = append(texts, d.Text)
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	if len(texts) == 0 {
		t.Fatal("no text deltas received")
	}

	resp := iter.Response()
	if resp.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, "end_turn")
	}
	if resp.Usage.InputTokens != 10 {
		t.Errorf("InputTokens = %d, want 10", resp.Usage.InputTokens)
	}
	if resp.Usage.OutputTokens != 5 {
		t.Errorf("OutputTokens = %d, want 5", resp.Usage.OutputTokens)
	}
	if len(resp.Content) == 0 {
		t.Fatal("no content blocks")
	}
	tb, ok := resp.Content[0].(*core.TextBlock)
	if !ok {
		t.Fatalf("Content[0] is %T, want *core.TextBlock", resp.Content[0])
	}
	if tb.Text != "Hello world" {
		t.Errorf("Text = %q, want %q", tb.Text, "Hello world")
	}
}

func TestCompleterStreamWithToolCalls(t *testing.T) {
	server := httptest.NewServer(toolCallHandler("grep", "call-1", `{"q":"foo"}`, 10, 5))
	t.Cleanup(server.Close)

	completer := New("test-key", WithBaseURL(server.URL))

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "gpt-4o",
		SystemPrompt: "test",
		Messages:     []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "search"}}}},
		Tools: []core.ToolDef{{
			Name:        "grep",
			Description: "search",
			Schema:      json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		}},
		MaxTokens: 1024,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	for iter.Next() {
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	resp := iter.Response()
	if resp.StopReason != "tool_use" {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, "tool_use")
	}

	var toolCalls []*core.ToolCallBlock
	for _, block := range resp.Content {
		if tc, ok := block.(*core.ToolCallBlock); ok {
			toolCalls = append(toolCalls, tc)
		}
	}
	if len(toolCalls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(toolCalls))
	}
	if toolCalls[0].Name != "grep" {
		t.Errorf("Name = %q, want %q", toolCalls[0].Name, "grep")
	}
	if toolCalls[0].ID != "call-1" {
		t.Errorf("ID = %q, want %q", toolCalls[0].ID, "call-1")
	}
	var input map[string]string
	if err := json.Unmarshal(toolCalls[0].Input, &input); err != nil {
		t.Fatalf("Unmarshal Input: %v", err)
	}
	if input["q"] != "foo" {
		t.Errorf("Input[q] = %q, want %q", input["q"], "foo")
	}
}

func TestCompleterStreamWithSSEKeepalive(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		var sb strings.Builder
		sb.WriteString(roleChunk())
		sb.WriteString(textChunk("Hello"))
		sb.WriteString(": ping - 2026-02-26 16:47:53.829601+00:00\r\n\r\n")
		sb.WriteString(textChunk(" world"))
		sb.WriteString(": ping - 2026-02-26 16:47:58.000000+00:00\r\n\r\n")
		sb.WriteString(finishChunk("stop"))
		sb.WriteString(usageChunk(10, 5))
		sb.WriteString(doneChunk())
		_, _ = fmt.Fprint(w, sb.String())
	}

	server := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(server.Close)

	completer := New("test-key", WithBaseURL(server.URL))

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "gpt-4o",
		SystemPrompt: "test",
		Messages:     []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "Hi"}}}},
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	var texts []string
	for iter.Next() {
		if d, ok := iter.Value().(*core.StreamTextDelta); ok {
			texts = append(texts, d.Text)
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	if len(texts) == 0 {
		t.Fatal("no text deltas received")
	}

	resp := iter.Response()
	if resp.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, "end_turn")
	}

	tb, ok := resp.Content[0].(*core.TextBlock)
	if !ok {
		t.Fatalf("Content[0] is %T, want *core.TextBlock", resp.Content[0])
	}
	if tb.Text != "Hello world" {
		t.Errorf("Text = %q, want %q", tb.Text, "Hello world")
	}
}

func TestStream_SendsAuthAndCustomHeaders(t *testing.T) {
	var authHeader, customHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		customHeader = r.Header.Get("X-Custom-Header")
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(roleChunk())
		sb.WriteString(textChunk("ok"))
		sb.WriteString(finishChunk("stop"))
		sb.WriteString(usageChunk(1, 1))
		sb.WriteString(doneChunk())
		_, _ = fmt.Fprint(w, sb.String())
	}))
	defer srv.Close()

	c := New("test-key", WithBaseURL(srv.URL), WithHeader("X-Custom-Header", "custom-val"))
	iter, err := c.Stream(context.Background(), core.CompleteParams{
		Model:    "m",
		Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for iter.Next() {
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iter error: %v", err)
	}
	if authHeader != "Bearer test-key" {
		t.Errorf("Authorization = %q, want %q", authHeader, "Bearer test-key")
	}
	if customHeader != "custom-val" {
		t.Errorf("X-Custom-Header = %q, want %q", customHeader, "custom-val")
	}
}

func TestStream_SendsReasoningEffort(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   any // nil means the field should be absent
	}{
		{name: "off maps to none", effort: "off", want: "none"},
		{name: "medium passes through", effort: "medium", want: "medium"},
		{name: "high passes through", effort: "high", want: "high"},
		{name: "max passes through", effort: "max", want: "max"},
		{name: "empty omits field", effort: "", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				captured = b
				w.Header().Set("Content-Type", "text/event-stream")
				var sb strings.Builder
				sb.WriteString(roleChunk())
				sb.WriteString(textChunk("ok"))
				sb.WriteString(finishChunk("stop"))
				sb.WriteString(usageChunk(1, 1))
				sb.WriteString(doneChunk())
				_, _ = fmt.Fprint(w, sb.String())
			}))
			defer srv.Close()

			c := New("test-key", WithBaseURL(srv.URL))
			_, err := c.Stream(context.Background(), core.CompleteParams{
				Model:           "m",
				ReasoningEffort: tt.effort,
				Messages:        []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}},
			})
			if err != nil {
				t.Fatalf("stream: %v", err)
			}

			var body map[string]any
			if err := json.Unmarshal(captured, &body); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			got, present := body["reasoning_effort"]
			if tt.want == nil {
				if present {
					t.Errorf("reasoning_effort present = %v, want absent", got)
				}
				return
			}
			if !present {
				t.Fatalf("reasoning_effort missing; body=%v", body)
			}
			if got != tt.want {
				t.Errorf("reasoning_effort = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompleterPopulatesCachedTokensFromPromptDetails(t *testing.T) {
	server := httptest.NewServer(textHandlerWithCache("Hello", 1000, 50, 800))
	t.Cleanup(server.Close)

	completer := New("test-key", WithBaseURL(server.URL))
	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:    "gemini-2.5-flash",
		Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "Hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for iter.Next() {
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	resp := iter.Response()
	if resp.Usage.CacheReadInputTokens != 800 {
		t.Errorf("CacheReadInputTokens = %d, want 800", resp.Usage.CacheReadInputTokens)
	}
	if resp.Usage.CacheCreationInputTokens != 0 {
		t.Errorf("CacheCreationInputTokens = %d, want 0 (OpenAI has no concept of cache writes)", resp.Usage.CacheCreationInputTokens)
	}
	if resp.Usage.InputTokens != 1000 {
		t.Errorf("InputTokens = %d, want 1000", resp.Usage.InputTokens)
	}
}

func TestCompleterTranslatesMessages(t *testing.T) {
	server := httptest.NewServer(textHandler("ok", 10, 5))
	t.Cleanup(server.Close)

	completer := New("test-key", WithBaseURL(server.URL))

	messages := []core.Message{
		{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "search for foo"}}},
		{Role: core.RoleAssistant, Content: []core.ContentBlock{
			&core.ToolCallBlock{ID: "call-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
		}},
		{Role: core.RoleUser, Content: []core.ContentBlock{
			&core.ToolResultBlock{ID: "call-1", Output: "found foo in bar.go"},
		}},
	}

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "gpt-4o",
		SystemPrompt: "test",
		Messages:     messages,
		MaxTokens:    1024,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for iter.Next() {
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	resp := iter.Response()
	if resp.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, "end_turn")
	}
}

func streamBounded(ctx context.Context, c *Completer, params core.CompleteParams, maxResponseBytes int) (*core.StreamIter, error) {
	clone := *c
	clone.maxResponseBytes = maxResponseBytes
	return clone.Stream(ctx, params.WithMaxRetries(0))
}

func newTestCompleterWithRetries(baseURL string, httpClient *http.Client, retries int) *Completer {
	client := openai.NewClient(
		option.WithBaseURL(baseURL),
		option.WithAPIKey("unused"),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(retries),
	)
	return &Completer{client: &client}
}

func TestStreamMaxRetriesNilUsesClientDefault(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		textHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	it, err := newTestCompleterWithRetries(server.URL, server.Client(), 3).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if requests.Load() != 4 || it.Response().StopReason != "end_turn" {
		t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
	}
}

func TestStreamMaxRetriesZeroDisablesRetriesWithoutByteCap(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		textHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	it, err := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() == nil {
		t.Fatal("missing HTTP failure")
	}
	if requests.Load() != 1 {
		t.Fatalf("requests=%d, want 1", requests.Load())
	}
}

func TestStreamMaxRetriesPositiveOverridesClientDefault(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		textHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	it, err := newTestCompleterWithRetries(server.URL, server.Client(), 0).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(2))
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if requests.Load() != 3 || it.Response().StopReason != "end_turn" {
		t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
	}
}

func TestStreamRejectsInvalidConfigBeforeDispatch(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	params := core.CompleteParams{Model: "test", MaxTokens: 32}
	if _, err := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithMaxResponseBytes(-1)).Stream(context.Background(), params); err == nil {
		t.Fatal("negative response ceiling accepted")
	}
	if _, err := c.Stream(context.Background(), params.WithMaxRetries(-1)); err == nil {
		t.Fatal("negative retries accepted")
	}
	if requests.Load() != 0 {
		t.Fatal("invalid configuration reached network")
	}
}

func TestWithMaxResponseBytesZeroLeavesResponsesUnbounded(t *testing.T) {
	server := httptest.NewServer(textHandler("abcde", 10, 5))
	defer server.Close()
	it, err := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithMaxResponseBytes(0)).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if it.Response().StopReason != "end_turn" {
		t.Fatalf("stop=%q want %q", it.Response().StopReason, "end_turn")
	}
	text, ok := it.Response().Content[0].(*core.TextBlock)
	if !ok || text.Text != "abcde" {
		t.Fatalf("content=%+v", it.Response().Content)
	}
}

func TestBoundedResponseWithRetriesPositive(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		textHandler("abcde", 10, 5)(w, r)
	}))
	defer server.Close()
	it, err := func() *Completer {
		c := newTestCompleterWithRetries(server.URL, server.Client(), 0)
		c.maxResponseBytes = 4
		return c
	}().Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(1))
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if requests.Load() != 2 || it.Response().StopReason != "response_size_exceeded" {
		t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
	}
}

// These fixtures catch retry overrides leaking into ordinary Stream, or failing to
// disable SDK retries in bounded path.
func TestSingleAttemptNoRetry(t *testing.T) {
	for _, status := range []int{429, 503} {
		for _, single := range []bool{true, false} {
			t.Run(fmt.Sprintf("status_%d_single_%t", status, single), func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if requests.Add(1) == 1 {
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "private remote body")
						return
					}
					textHandler("ok", 10, 5)(w, r)
				}))
				defer server.Close()
				c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
				var it *core.StreamIter
				var err error
				if single {
					it, err = streamBounded(context.Background(), c, core.CompleteParams{Model: "test", MaxTokens: 32}, 1024)
				} else {
					it, err = c.Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
				}
				if err != nil {
					t.Fatal(err)
				}
				for it.Next() {
				}
				if single {
					if it.Err() == nil {
						t.Fatal("missing HTTP failure")
					}
					if strings.Contains(it.Err().Error(), "private remote body") {
						t.Fatal("remote body leaked")
					}
					if requests.Load() != 1 {
						t.Fatalf("requests=%d, want 1", requests.Load())
					}
				} else {
					if it.Err() != nil {
						t.Fatal(it.Err())
					}
					if requests.Load() != 2 || it.Response().StopReason != "end_turn" {
						t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
					}
				}
			})
		}
	}
}
func TestSingleAttemptCancellation(t *testing.T) {
	var requests atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		requests.Add(1)
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan *core.StreamIter, 1)
	go func() {
		it, err := streamBounded(ctx, c, core.CompleteParams{Model: "test", MaxTokens: 32}, 1024)
		if err != nil {
			result <- core.NewStreamIter(nil, core.CompleteResponse{}, err)
		} else {
			result <- it
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("request not entered")
	}
	cancel()
	select {
	case it := <-result:
		if it.Err() == nil {
			t.Fatal("missing cancellation error")
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation blocked")
	}
	if requests.Load() != 1 {
		t.Fatalf("requests=%d, want 1", requests.Load())
	}
}
func TestSingleAttemptInvalidLimit(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	for _, limit := range []int{-1} {
		if _, err := streamBounded(context.Background(), c, core.CompleteParams{Model: "test", MaxTokens: 32}, limit); err == nil {
			t.Fatal("invalid ceiling accepted")
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid configuration reached network")
	}
}
func TestSingleAttemptResponseByteLimit(t *testing.T) {
	for _, tc := range []struct{ name, text, stop string }{{"boundary", "abcd", "end_turn"}, {"overflow", "abcde", "response_size_exceeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(textHandler(tc.text, 10, 5))
			defer server.Close()
			c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
			it, err := streamBounded(context.Background(), c, core.CompleteParams{Model: "test", MaxTokens: 32}, 4)
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			if it.Response().StopReason != tc.stop {
				t.Fatalf("stop=%q want %q", it.Response().StopReason, tc.stop)
			}
			if tc.name == "overflow" && len(it.Response().Content) != 0 {
				t.Fatal("overflow returned partial success")
			}
		})
	}
}

func TestSingleAttemptStreamingRefusal(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(fmt.Sprintf("single_%t", single), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, roleChunk()+sseData(`{"id":"chatcmpl-test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"refusal":"private refusal"}}]}`)+finishChunk("stop")+usageChunk(10, 5)+doneChunk())
			}))
			defer server.Close()
			c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
			var it *core.StreamIter
			var err error
			if single {
				it, err = streamBounded(context.Background(), c, core.CompleteParams{Model: "test"}, 1024)
			} else {
				it, err = c.Stream(context.Background(), core.CompleteParams{Model: "test"})
			}
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			want := "end_turn"
			if single {
				want = "refusal"
			}
			if it.Response().StopReason != want {
				t.Fatalf("stop=%q want %q", it.Response().StopReason, want)
			}
			if it.Response().Usage.InputTokens != 10 {
				t.Fatal("usage lost")
			}
		})
	}
}

func TestSingleAttemptToolByteLimit(t *testing.T) {
	for _, tc := range []struct{ name, input, stop string }{{"boundary", `{}`, "tool_use"}, {"overflow", `{} `, "response_size_exceeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, roleChunk()+toolCallStartChunk(0, "id", "run")+toolCallArgsChunk(0, tc.input)+finishChunk("tool_calls")+doneChunk())
			}))
			defer server.Close()
			it, err := streamBounded(context.Background(), New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())), core.CompleteParams{Model: "test"}, 7)
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			resp := it.Response()
			if resp.StopReason != tc.stop || len(resp.Content) != 1 {
				t.Fatalf("response=%+v", resp)
			}
			call := resp.Content[0].(*core.ToolCallBlock)
			if call.ID != "id" || call.Name != "run" || string(call.Input) != `{}` {
				t.Fatalf("call=%+v", call)
			}
		})
	}
}
func TestSingleAttemptMalformedStream(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"malformed_json", sseData(`{invalid`) + doneChunk()},
		{"choice_index", sseData(`{"choices":[{"index":2,"delta":{"content":"x"}}]}`) + doneChunk()},
		{"tool_index", toolCallStartChunk(2, "id", "run") + doneChunk()},
		{"missing_finish", roleChunk() + textChunk("partial answ")},
		{"missing_choices", usageChunk(10, 5) + doneChunk()},
		{"empty_finish", roleChunk() + textChunk("partial answ") + finishChunk("") + doneChunk()},
		{"invalid_finish", roleChunk() + textChunk("partial answ") + finishChunk("unknown") + doneChunk()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			it, err := streamBounded(context.Background(), New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())), core.CompleteParams{Model: "test"}, 32)
			if err != nil {
				t.Fatal(err)
			}
			if it.Next() {
				t.Fatal("invalid stream returned a delta")
			}
			if it.Err() == nil {
				t.Fatal("invalid stream accepted")
			}
			if strings.Contains(it.Err().Error(), "partial answ") {
				t.Fatal("partial response leaked into error")
			}
			if len(it.Response().Content) != 0 {
				t.Fatal("invalid stream returned accepted content")
			}
			if requests.Load() != 1 {
				t.Fatalf("requests=%d, want 1", requests.Load())
			}
		})
	}
}

// A blocked tail proves overflow returns before requesting the rest of the
// response, rather than accumulating it and clipping only after completion.
func TestSingleAttemptResponseByteLimitEarlyReturn(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, roleChunk()+textChunk("abcde"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan *core.StreamIter, 1)
	go func() {
		it, err := streamBounded(ctx, c, core.CompleteParams{Model: "test", MaxTokens: 32}, 4)
		if err != nil {
			result <- core.NewStreamIter(nil, core.CompleteResponse{}, err)
		} else {
			result <- it
		}
	}()
	select {
	case it := <-result:
		if it.Err() != nil || it.Response().StopReason != "response_size_exceeded" {
			t.Fatal("overflow did not return size marker")
		}
		if it.Next() || len(it.Response().Content) != 0 {
			t.Fatal("overflow returned partial output")
		}
	case <-ctx.Done():
		t.Fatal("overflow waited for unbounded tail")
	}
}

func TestSingleAttemptAuxiliaryBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseData(`{"choices":[{"index":0,"delta":{"content":"ok"},"logprobs":{"content":[{"token":"long token payload","logprob":-1,"bytes":[1],"top_logprobs":[]}]}}]}`)+finishChunk("stop")+doneChunk())
	}))
	defer server.Close()
	it, err := streamBounded(context.Background(), New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())), core.CompleteParams{Model: "test"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if it.Response().StopReason != "response_size_exceeded" {
		t.Fatal("unbounded logprobs accepted")
	}
}

func TestSingleAttemptTerminalFinish(t *testing.T) {
	for _, reason := range []string{"stop", "length", "tool_calls", "content_filter", "function_call"} {
		t.Run(reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, roleChunk()+textChunk("complete")+finishChunk(reason)+doneChunk())
			}))
			defer server.Close()
			it, err := streamBounded(context.Background(), New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())), core.CompleteParams{Model: "test"}, 32)
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			if len(it.Response().Content) != 1 {
				t.Fatal("completed response lost")
			}
			want := reason
			if reason == "stop" {
				want = "end_turn"
			}
			if reason == "tool_calls" {
				want = "tool_use"
			}
			if it.Response().StopReason != want {
				t.Fatalf("stop=%q want %q", it.Response().StopReason, want)
			}
		})
	}
}

func TestStreamMissingFinishUnchanged(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, roleChunk()+textChunk("partial answ"))
	}))
	defer server.Close()
	it, err := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client())).Stream(context.Background(), core.CompleteParams{Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	resp := it.Response()
	if resp.StopReason != "" || len(resp.Content) != 1 {
		t.Fatalf("response=%+v", resp)
	}
	text, ok := resp.Content[0].(*core.TextBlock)
	if !ok || text.Text != "partial answ" {
		t.Fatalf("content=%+v", resp.Content)
	}
}

// Already-reported native counters must survive every opt-in failure arm;
// partial content remains unusable and no retry is allowed.
// Usage comparison is field-wise.
func TestSingleAttemptUsageOnError(t *testing.T) {
	known := roleChunk() + textChunk("private partial answer") + usageChunkWithCache(7, 1, 3)
	for _, tc := range []struct {
		name, body string
		single     bool
		want       core.Usage
	}{{"stream_error", known + sseData(`{private remote body`), true, core.Usage{InputTokens: 7, OutputTokens: 1, CacheReadInputTokens: 3}},
		{"incomplete", known, true, core.Usage{InputTokens: 7, OutputTokens: 1, CacheReadInputTokens: 3}},
		{"choices_error", known + sseData(`{"choices":[{"index":0,"delta":{}},{"index":1,"delta":{}}]}`), true, core.Usage{InputTokens: 7, OutputTokens: 1, CacheReadInputTokens: 3}},
		{"index_error", known + sseData(`{"choices":[{"index":1,"delta":{}}]}`), true, core.Usage{InputTokens: 7, OutputTokens: 1, CacheReadInputTokens: 3}},
		{"tool_index_error", known + toolCallStartChunk(2, "id", "run"), true, core.Usage{InputTokens: 7, OutputTokens: 1, CacheReadInputTokens: 3}},
		{"no_usage_error", sseData(`{private remote body`), true, core.Usage{}},
		{"no_usage_incomplete", roleChunk() + textChunk("private partial answer"), true, core.Usage{}},
		{"ordinary_error", known + sseData(`{private remote body`), false, core.Usage{}}} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c := New("test-key", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
			var it *core.StreamIter
			var err error
			if tc.single {
				it, err = streamBounded(context.Background(), c, core.CompleteParams{Model: "test", MaxTokens: 32}, 1024)
			} else {
				it, err = c.Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
			}
			if err != nil {
				t.Fatal(err)
			}
			if it.Err() == nil {
				t.Fatal("missing stream failure")
			}
			if tc.single && (strings.Contains(it.Err().Error(), "private remote body") || strings.Contains(it.Err().Error(), "private partial answer")) {
				t.Fatal("provider payload leaked")
			}
			if it.Next() || len(it.Response().Content) != 0 || it.Response().StopReason != "" {
				t.Fatal("failed stream exposed partial success")
			}
			if u := it.Response().Usage; u.InputTokens != tc.want.InputTokens || u.OutputTokens != tc.want.OutputTokens || u.CacheReadInputTokens != tc.want.CacheReadInputTokens {
				t.Fatalf("usage=%+v, want %+v", u, tc.want)
			}
			if requests.Load() != 1 {
				t.Fatalf("requests=%d, want 1", requests.Load())
			}
		})
	}
}
