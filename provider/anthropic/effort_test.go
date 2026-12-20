package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/nickethier/agentkit/core"
)

func TestReasoningEffortRequest(t *testing.T) {
	for _, tc := range []struct{ model, effort, want, thinking string }{
		{"claude-opus-4-6", "off", "low", "adaptive"},
		{"claude-sonnet-4-6", "off", "low", "between_tools"},
		{"claude-sonnet-4-6", "low", "low", "adaptive"},
		{"claude-sonnet-4-6", "medium", "medium", "adaptive"},
		{"claude-sonnet-4-6", "high", "high", "adaptive"},
		{"claude-opus-4-6", "minimal", "low", "adaptive"},
		{"claude-opus-4-6", "low", "low", "adaptive"},
		{"claude-opus-4-6", "medium", "medium", "adaptive"},
		{"claude-opus-4-6", "high", "high", "adaptive"},
		{"claude-opus-4-6", "xhigh", "xhigh", "adaptive"},
		{"claude-opus-4-6", "max", "max", "adaptive"},
		{"claude-opus-4-6", "", "", ""},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var body map[string]any
				if err := json.Unmarshal(data, &body); err != nil {
					t.Error(err)
					return
				}
				thinking, tp := body["thinking"]
				output, op := body["output_config"]
				if tc.want == "" {
					if tp || op {
						t.Errorf("unexpected thinking=%v output_config=%v", thinking, output)
					}
				} else {
					if !tp || thinking.(map[string]any)["type"] != tc.thinking || !op || output.(map[string]any)["effort"] != tc.want {
						t.Errorf("thinking=%v output_config=%v want thinking %s effort %s", thinking, output, tc.thinking, tc.want)
					}
				}
				endTurnHandler("ok", 1, 1)(w, r)
			}))
			defer srv.Close()
			client := sdk.NewClient(option.WithAPIKey("key"), option.WithBaseURL(srv.URL))
			it, err := New(&client, WithBetweenToolsModels("claude-sonnet-4-6")).Stream(context.Background(), core.CompleteParams{Model: tc.model, SystemPrompt: "test", MaxTokens: 100, ReasoningEffort: tc.effort, Messages: []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hi"}}}}})
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
			}
			if err := it.Err(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
