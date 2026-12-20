package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
)

var errCallerEncodeFailure = errors.New("SECRET_CALLER_ENCODING")

type callerEncoder struct {
	calls int
	fail  bool
}

func (v *callerEncoder) MarshalJSON() ([]byte, error) {
	v.calls++
	if v.fail {
		return nil, errCallerEncodeFailure
	}
	if v.calls > 1 {
		return []byte(`false`), nil
	}
	return []byte(`{"n":9007199254740993,"e":1e3,"d":1000.0}`), nil
}

// Dropping the caller cause or dispatching failed encodings breaks this boundary.
func TestDeciderAnyEncodingFailure(t *testing.T) {
	calls := 0
	s := decisionServer(t, func(http.ResponseWriter, *http.Request) { calls++ })
	d, err := NewDecider("test-key", DeciderOptions{Model: "model", BaseURL: s.URL, HTTPClient: s.Client()})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"active", "cancelled", "expired"} {
		ctx, cancel := context.WithCancel(context.Background())
		if mode == "cancelled" {
			cancel()
		}
		if mode == "expired" {
			cancel()
			ctx, cancel = context.WithDeadline(context.Background(), time.Unix(0, 0))
		}
		value := &callerEncoder{fail: true}
		_, err := d.Decide(ctx, core.DecisionInput{State: value, Questions: map[string]core.DecisionQuestion{"q": &core.NoulQuestion{Instructions: "ask"}}})
		cancel()
		var safe *DeciderError
		if !errors.As(err, &safe) || safe.Category != "invalid-input" || err.Error() != "decision: invalid-input" {
			t.Fatalf("safe category=%v", err)
		}
		if !errors.Is(err, errCallerEncodeFailure) {
			t.Fatal("caller encoding error not inspectable")
		}
		if value.calls != 1 {
			t.Fatalf("calls=%d", value.calls)
		}
	}
	if calls != 0 {
		t.Fatal("encoding failure dispatched HTTP")
	}
}

// Validating one custom encoding and dispatching another breaks this test.
func TestDeciderAnyNativeSnapshot(t *testing.T) {
	value := &callerEncoder{}
	s := decisionServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
		}
		document := request["input"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		if document != "<document>\n{\"d\":1000.0,\"e\":1e3,\"n\":9007199254740993}\n</document>" {
			t.Errorf("document=%s", document)
		}
		_, _ = io.WriteString(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"answers\":{\"q\":0}}"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	d, err := NewDecider("test-key", DeciderOptions{Model: "model", BaseURL: s.URL, HTTPClient: s.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Decide(context.Background(), core.DecisionInput{State: value, Questions: map[string]core.DecisionQuestion{"q": &core.NoulQuestion{Instructions: struct {
		Ask string `json:"ask"`
	}{"review"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if value.calls != 1 {
		t.Fatalf("encoder calls=%d", value.calls)
	}
	if strings.Contains((&DeciderError{Category: "transport"}).Error(), "SECRET") || errors.Unwrap(&DeciderError{Category: "transport"}) != nil {
		t.Fatal("remote cause exposed")
	}
}
