package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/nickethier/agentkit/core"
)

func ExampleDecider_Decide() {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"completed","model":"test-model","output":[{"type":"message","content":[{"type":"output_text","text":"{\"answers\":{\"review\":0.25}}"}]}],"usage":{"input_tokens":7,"output_tokens":2}}`)
	}))
	defer srv.Close()
	d, err := NewDecider("test-key", DeciderOptions{Model: "test-model", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		panic(err)
	}
	input, err := core.NewDecisionInput("Synthetic timeout", map[string]core.DecisionQuestion{
		"review": &core.NoulQuestion{Instructions: "Human review?"},
	})
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := d.Decide(ctx, input)
	// Error returns may still have cumulative reported usage. Account first.
	if result.Usage != nil {
		fmt.Printf("usage %d %d\n", result.Usage.InputTokens, result.Usage.OutputTokens)
	}
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s %.2f\n", result.Model, result.Answers["review"].(*core.NoulAnswer).Noul)
	// Output:
	// usage 7 2
	// test-model 0.25
}
