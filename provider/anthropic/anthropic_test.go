package anthropic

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

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/nickethier/agentkit/core"
)

func TestCompleterStreamTextOnly(t *testing.T) {
	server := httptest.NewServer(endTurnHandler("Hello world", 10, 5))
	t.Cleanup(server.Close)

	client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
	completer := New(&client)

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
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
	server := httptest.NewServer(toolUseHandler("grep", "tc-1", `{"q":"foo"}`, 10, 5))
	t.Cleanup(server.Close)

	client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
	completer := New(&client)

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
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
}

func TestCompleterTranslatesMessages(t *testing.T) {
	server := httptest.NewServer(endTurnHandler("ok", 10, 5))
	t.Cleanup(server.Close)

	client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
	completer := New(&client)

	messages := []core.Message{
		{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "search for foo"}}},
		{Role: core.RoleAssistant, Content: []core.ContentBlock{
			&core.ToolCallBlock{ID: "tc-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
		}},
		{Role: core.RoleUser, Content: []core.ContentBlock{
			&core.ToolResultBlock{ID: "tc-1", Output: "found foo in bar.go", IsError: false},
		}},
	}

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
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

// --- SSE test helpers (Anthropic-specific) ---

func sseEvent(eventType, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data)
}

func messageStartEvent(inputTokens int) string {
	return sseEvent("message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5-20250929","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"output_tokens":0}}}`,
		inputTokens,
	))
}

func contentBlockStartText(index int) string {
	return sseEvent("content_block_start", fmt.Sprintf(
		`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`,
		index,
	))
}

func textDeltaEvent(index int, text string) string {
	return sseEvent("content_block_delta", fmt.Sprintf(
		`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"%s"}}`,
		index, text,
	))
}

func toolUseStartEvent(index int, id, name string) string {
	return sseEvent("content_block_start", fmt.Sprintf(
		`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"%s","name":"%s","input":{}}}`,
		index, id, name,
	))
}

func inputJSONDeltaEvent(index int, partialJSON string) string {
	// JSON-encode the partial JSON string so inner quotes are escaped.
	escaped, _ := json.Marshal(partialJSON)
	return sseEvent("content_block_delta", fmt.Sprintf(
		`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`,
		index, escaped,
	))
}

func contentBlockStopEvent(index int) string {
	return sseEvent("content_block_stop", fmt.Sprintf(
		`{"type":"content_block_stop","index":%d}`, index,
	))
}

func messageDeltaEvent(stopReason string, outputTokens int) string {
	return sseEvent("message_delta", fmt.Sprintf(
		`{"type":"message_delta","delta":{"stop_reason":"%s","stop_sequence":null},"usage":{"output_tokens":%d}}`,
		stopReason, outputTokens,
	))
}

func messageStopEvent() string {
	return sseEvent("message_stop", `{"type":"message_stop"}`)
}

func endTurnHandler(text string, inputTokens, outputTokens int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(messageStartEvent(inputTokens))
		sb.WriteString(contentBlockStartText(0))
		sb.WriteString(textDeltaEvent(0, text))
		sb.WriteString(contentBlockStopEvent(0))
		sb.WriteString(messageDeltaEvent("end_turn", outputTokens))
		sb.WriteString(messageStopEvent())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

func toolUseHandler(toolName, toolID, toolInput string, inputTokens, outputTokens int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(messageStartEvent(inputTokens))
		sb.WriteString(toolUseStartEvent(0, toolID, toolName))
		sb.WriteString(inputJSONDeltaEvent(0, toolInput))
		sb.WriteString(contentBlockStopEvent(0))
		sb.WriteString(messageDeltaEvent("tool_use", outputTokens))
		sb.WriteString(messageStopEvent())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

func messageStartEventWithCache(inputTokens, cacheRead, cacheCreation int) string {
	return sseEvent("message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5-20250929","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"output_tokens":0,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}}`,
		inputTokens, cacheRead, cacheCreation,
	))
}

func cacheHandler(text string, inputTokens, outputTokens, cacheRead, cacheCreation int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(messageStartEventWithCache(inputTokens, cacheRead, cacheCreation))
		sb.WriteString(contentBlockStartText(0))
		sb.WriteString(textDeltaEvent(0, text))
		sb.WriteString(contentBlockStopEvent(0))
		sb.WriteString(messageDeltaEvent("end_turn", outputTokens))
		sb.WriteString(messageStopEvent())
		_, _ = fmt.Fprint(w, sb.String())
	}
}

func TestCompleterPopulatesCacheTokensFromResponse(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		uncached, read, creation int
		wantInput                int
	}{
		{
			name:      "cache read",
			uncached:  200,
			read:      8000,
			creation:  0,
			wantInput: 8200,
		},
		{
			name:      "cache write",
			uncached:  200,
			read:      0,
			creation:  3000,
			wantInput: 3200,
		},
		{
			name:      "read and write",
			uncached:  200,
			read:      8000,
			creation:  3000,
			wantInput: 11200,
		},
		{
			name:      "no cache",
			uncached:  200,
			read:      0,
			creation:  0,
			wantInput: 200,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(cacheHandler("Hello", tc.uncached, 5, tc.read, tc.creation))
			t.Cleanup(server.Close)

			client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
			completer := New(&client)

			iter, err := completer.Stream(context.Background(), core.CompleteParams{
				Model:        "claude-sonnet-4-5-20250929",
				SystemPrompt: "You are helpful.",
				Messages:     []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "Hi"}}}},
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
			if resp.Usage.CacheReadInputTokens != tc.read {
				t.Errorf("CacheReadInputTokens = %d, want %d", resp.Usage.CacheReadInputTokens, tc.read)
			}
			if resp.Usage.CacheCreationInputTokens != tc.creation {
				t.Errorf("CacheCreationInputTokens = %d, want %d", resp.Usage.CacheCreationInputTokens, tc.creation)
			}
			// InputTokens is the full prompt: uncached plus cache read plus cache write.
			if resp.Usage.InputTokens != tc.wantInput {
				t.Errorf("InputTokens = %d, want %d", resp.Usage.InputTokens, tc.wantInput)
			}
		})
	}
}

func TestCompleterSetsCacheControlOnSystemAndLastMessage(t *testing.T) {
	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		capturedBody = body
		// Reply with a minimal valid stream so the SDK doesn't error.
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(messageStartEvent(10))
		sb.WriteString(contentBlockStartText(0))
		sb.WriteString(textDeltaEvent(0, "ok"))
		sb.WriteString(contentBlockStopEvent(0))
		sb.WriteString(messageDeltaEvent("end_turn", 1))
		sb.WriteString(messageStopEvent())
		_, _ = fmt.Fprint(w, sb.String())
	}))
	t.Cleanup(server.Close)

	client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
	completer := New(&client)

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
		SystemPrompt: "You are helpful.",
		Messages:     []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "Hi"}}}},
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

	// Decode the request body and assert cache_control is on the system block
	// and the last content block of the last message.
	var req struct {
		System []struct {
			Type         string          `json:"type"`
			Text         string          `json:"text"`
			CacheControl json.RawMessage `json:"cache_control,omitempty"`
		} `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string          `json:"type"`
				Text         string          `json:"text,omitempty"`
				CacheControl json.RawMessage `json:"cache_control,omitempty"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(capturedBody, &req); err != nil {
		t.Fatalf("decode request body: %v\nbody: %s", err, capturedBody)
	}
	if len(req.System) == 0 {
		t.Fatalf("expected system blocks, got none. body=%s", capturedBody)
	}
	if len(req.System[0].CacheControl) == 0 {
		t.Errorf("system block missing cache_control. body=%s", capturedBody)
	}
	if !strings.Contains(string(req.System[0].CacheControl), `"ephemeral"`) {
		t.Errorf("system cache_control = %s, want type=ephemeral", req.System[0].CacheControl)
	}

	if len(req.Messages) == 0 {
		t.Fatal("expected messages, got none")
	}
	last := req.Messages[len(req.Messages)-1]
	if len(last.Content) == 0 {
		t.Fatalf("last message has no content. body=%s", capturedBody)
	}
	lastBlock := last.Content[len(last.Content)-1]
	if len(lastBlock.CacheControl) == 0 {
		t.Errorf("last content block missing cache_control. body=%s", capturedBody)
	}
}

func TestCompleterSetsCacheControlOnLastToolResult(t *testing.T) {
	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		capturedBody = body
		// Reply with a minimal valid stream so the SDK doesn't error.
		w.Header().Set("Content-Type", "text/event-stream")
		var sb strings.Builder
		sb.WriteString(messageStartEvent(10))
		sb.WriteString(contentBlockStartText(0))
		sb.WriteString(textDeltaEvent(0, "ok"))
		sb.WriteString(contentBlockStopEvent(0))
		sb.WriteString(messageDeltaEvent("end_turn", 1))
		sb.WriteString(messageStopEvent())
		_, _ = fmt.Fprint(w, sb.String())
	}))
	t.Cleanup(server.Close)

	client := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL))
	completer := New(&client)

	messages := []core.Message{
		{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "search for foo"}}},
		{Role: core.RoleAssistant, Content: []core.ContentBlock{
			&core.ToolCallBlock{ID: "tc-1", Name: "grep", Input: json.RawMessage(`{"q":"foo"}`)},
		}},
		{Role: core.RoleUser, Content: []core.ContentBlock{
			&core.ToolResultBlock{ID: "tc-1", Output: "found foo in bar.go", IsError: false},
		}},
	}

	iter, err := completer.Stream(context.Background(), core.CompleteParams{
		Model:        "claude-sonnet-4-5-20250929",
		SystemPrompt: "You are helpful.",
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

	// Decode the request body and assert cache_control is on the last content
	// block of the last message (the tool_result block).
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string          `json:"type"`
				CacheControl json.RawMessage `json:"cache_control,omitempty"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(capturedBody, &req); err != nil {
		t.Fatalf("decode request body: %v\nbody: %s", err, capturedBody)
	}
	if len(req.Messages) == 0 {
		t.Fatal("expected messages, got none")
	}
	last := req.Messages[len(req.Messages)-1]
	if len(last.Content) == 0 {
		t.Fatalf("last message has no content. body=%s", capturedBody)
	}
	lastBlock := last.Content[len(last.Content)-1]
	if lastBlock.Type != "tool_result" {
		t.Errorf("last block type = %q, want tool_result. body=%s", lastBlock.Type, capturedBody)
	}
	if len(lastBlock.CacheControl) == 0 {
		t.Errorf("last tool_result block missing cache_control. body=%s", capturedBody)
	}
	if !strings.Contains(string(lastBlock.CacheControl), `"ephemeral"`) {
		t.Errorf("last tool_result cache_control = %s, want type=ephemeral", lastBlock.CacheControl)
	}
}

func streamBounded(ctx context.Context, c *Completer, params core.CompleteParams, maxResponseBytes int) (*core.StreamIter, error) {
	clone := *c
	clone.maxResponseBytes = maxResponseBytes
	return clone.Stream(ctx, params.WithMaxRetries(0))
}

// These fixtures catch retry overrides, client-default retries, and bounded
// responses staying independent from retry settings.
func TestStreamMaxRetriesNilUsesClientDefault(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		endTurnHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	client := sdk.NewClient(
		option.WithAPIKey("test"),
		option.WithBaseURL(server.URL),
		option.WithHTTPClient(server.Client()),
		option.WithMaxRetries(1),
	)
	it, err := New(&client).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if requests.Load() != 2 || it.Response().StopReason != "end_turn" {
		t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
	}
}

func TestBoundedStreamSanitizesHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "private remote body")
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
	it, err := New(&client, WithMaxResponseBytes(1024)).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() == nil {
		t.Fatal("missing HTTP failure")
	}
	if strings.Contains(it.Err().Error(), "private remote body") {
		t.Fatal("remote body leaked")
	}
}

func TestStreamMaxRetriesZeroDisablesRetries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		endTurnHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
	it, err := New(&client).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(0))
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
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "private remote body")
			return
		}
		endTurnHandler("ok", 10, 5)(w, r)
	}))
	defer server.Close()
	client := sdk.NewClient(
		option.WithAPIKey("test"),
		option.WithBaseURL(server.URL),
		option.WithHTTPClient(server.Client()),
		option.WithMaxRetries(0),
	)
	it, err := New(&client).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(1))
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if requests.Load() != 2 || it.Response().StopReason != "end_turn" {
		t.Fatalf("requests=%d response=%+v", requests.Load(), it.Response())
	}
}

func TestStreamRejectsInvalidConfigBeforeDispatch(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
	c := New(&client)
	params := core.CompleteParams{Model: "test", MaxTokens: 32}
	if _, err := New(&client, WithMaxResponseBytes(-1)).Stream(context.Background(), params); err == nil {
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
	server := httptest.NewServer(endTurnHandler("abcde", 10, 5))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
	it, err := New(&client, WithMaxResponseBytes(0)).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32})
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
		endTurnHandler("abcde", 10, 5)(w, r)
	}))
	defer server.Close()
	client := sdk.NewClient(
		option.WithAPIKey("test"),
		option.WithBaseURL(server.URL),
		option.WithHTTPClient(server.Client()),
		option.WithMaxRetries(0),
	)
	it, err := New(&client, WithMaxResponseBytes(4)).Stream(context.Background(), core.CompleteParams{Model: "test", MaxTokens: 32}.WithMaxRetries(1))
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

func TestBoundedResponseCancellation(t *testing.T) {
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
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
	c := New(&client)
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

func TestBoundedResponseByteLimit(t *testing.T) {
	for _, tc := range []struct{ name, text, stop string }{{"boundary", "abcd", "end_turn"}, {"overflow", "abcde", "response_size_exceeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(endTurnHandler(tc.text, 10, 5))
			defer server.Close()
			client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
			it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 4)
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

func TestSingleAttemptTruncatedInput(t *testing.T) {
	for _, tc := range []struct{ name, input, stop string }{{"truncated", `{"code":`, "max_tokens"}, {"valid", `{"code":"ok"}`, "tool_use"}, {"malformed", `{"code":`, "tool_use"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, messageStartEvent(10)+toolUseStartEvent(0, "tc-1", "run")+inputJSONDeltaEvent(0, tc.input)+contentBlockStopEvent(0)+messageDeltaEvent(tc.stop, 5)+messageStopEvent())
			}))
			defer server.Close()
			client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
			c := New(&client)
			it, err := streamBounded(context.Background(), c, core.CompleteParams{Model: "test", MaxTokens: 32}, 1024)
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
			call, ok := resp.Content[0].(*core.ToolCallBlock)
			if !ok || call.ID != "tc-1" || call.Name != "run" || string(call.Input) != tc.input {
				t.Fatalf("call=%+v", call)
			}
			if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 {
				t.Fatal("usage lost")
			}
		})
	}
}
func TestSingleAttemptStreamErrors(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"malformed", "event: message_start\ndata: {invalid\n\n"},
		{"missing_stop", messageStartEvent(1) + contentBlockStartText(0) + textDeltaEvent(0, "hi")},
		{"bad_index", messageStartEvent(1) + contentBlockStartText(1) + contentBlockStopEvent(1) + messageDeltaEvent("end_turn", 1) + messageStopEvent()},
		{"delta_without_start", messageStartEvent(1) + textDeltaEvent(0, "hi") + messageStopEvent()},
		{"unknown", sseEvent("unknown", `{"type":"unknown"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
			it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 1024)
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if it.Err() == nil {
				t.Fatal("invalid stream accepted")
			}
		})
	}
}

func TestSingleAttemptToolByteLimit(t *testing.T) {
	for _, tc := range []struct{ name, input, stop string }{{"boundary", `{}`, "tool_use"}, {"overflow", `{} `, "response_size_exceeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(toolUseHandler("run", "id", tc.input, 10, 5))
			defer server.Close()
			client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
			it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 9)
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
func TestSingleAttemptEmptyBlocksBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, messageStartEvent(1)+contentBlockStartText(0)+contentBlockStopEvent(0)+contentBlockStartText(1)+contentBlockStopEvent(1)+messageDeltaEvent("end_turn", 1)+messageStopEvent())
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
	it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 1)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if it.Response().StopReason != "response_size_exceeded" {
		t.Fatal("unbounded empty blocks accepted")
	}
}

// A blocked tail proves overflow returns before requesting the rest of the
// response, rather than accumulating it and clipping only after completion.
func TestSingleAttemptResponseByteLimitEarlyReturn(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, messageStartEvent(10)+contentBlockStartText(0)+textDeltaEvent(0, "abcde"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	c := func() *Completer {
		client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
		return New(&client)
	}()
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
		_, _ = io.WriteString(w, messageStartEvent(1)+sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok","citations":[{"type":"char_location","cited_text":"long citation payload","document_index":0,"document_title":"title","start_char_index":0,"end_char_index":4}]}}`)+contentBlockStopEvent(0)+messageDeltaEvent("end_turn", 1)+messageStopEvent())
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
	it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 4)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if it.Response().StopReason != "response_size_exceeded" {
		t.Fatal("unbounded citations accepted")
	}
}
func TestSingleAttemptMissingIndex(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, messageStartEvent(1)+sseEvent("content_block_start", `{"type":"content_block_start","content_block":{"type":"text","text":""}}`)+contentBlockStopEvent(0)+messageDeltaEvent("end_turn", 1)+messageStopEvent())
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
	it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 32)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() == nil {
		t.Fatal("missing index accepted")
	}
}

func TestSingleAttemptNativeUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, messageStartEventWithCache(10, 2, 3)+contentBlockStartText(0)+textDeltaEvent(0, "ok")+contentBlockStopEvent(0)+sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":11,"output_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":9}}`)+messageStopEvent())
	}))
	defer server.Close()
	client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL))
	it, err := streamBounded(context.Background(), New(&client), core.CompleteParams{Model: "test", MaxTokens: 32}, 32)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	u := it.Response().Usage
	// InputTokens is the full prompt: native input_tokens plus both cache counters.
	if u.InputTokens != 27 || u.OutputTokens != 5 || u.CacheReadInputTokens != 7 || u.CacheCreationInputTokens != 9 {
		t.Fatalf("usage=%+v", u)
	}
}

// Already-reported native counters must survive every opt-in failure arm;
// partial content remains unusable and no retry is allowed.
func TestSingleAttemptUsageOnError(t *testing.T) {
	known := messageStartEventWithCache(2, 3, 4) + contentBlockStartText(0) + textDeltaEvent(0, "private partial answer") + contentBlockStopEvent(0) + messageDeltaEvent("end_turn", 1)
	for _, tc := range []struct {
		name, body string
		single     bool
		want       core.Usage
	}{{"stream_error", known + sseEvent("message_stop", `{private remote body`), true, core.Usage{InputTokens: 9, OutputTokens: 1, CacheReadInputTokens: 3, CacheCreationInputTokens: 4}},
		{"incomplete", known, true, core.Usage{InputTokens: 9, OutputTokens: 1, CacheReadInputTokens: 3, CacheCreationInputTokens: 4}},
		{"accumulation_error", known + textDeltaEvent(0, "private remote body"), true, core.Usage{InputTokens: 9, OutputTokens: 1, CacheReadInputTokens: 3, CacheCreationInputTokens: 4}},
		{"no_usage_error", sseEvent("message_start", `{private remote body`), true, core.Usage{}},
		{"no_usage_incomplete", "", true, core.Usage{}},
		{"ordinary_error", known + sseEvent("message_stop", `{private remote body`), false, core.Usage{InputTokens: 9, OutputTokens: 1, CacheReadInputTokens: 3, CacheCreationInputTokens: 4}}} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c := func() *Completer {
				client := sdk.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()))
				return New(&client)
			}()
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
			if it.Response().Usage != tc.want {
				t.Fatalf("usage=%+v, want %+v", it.Response().Usage, tc.want)
			}
			if requests.Load() != 1 {
				t.Fatalf("requests=%d, want 1", requests.Load())
			}
		})
	}
}
