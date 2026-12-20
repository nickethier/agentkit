package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/nickethier/agentkit/core"
)

// DefaultDecisionTimeout sets the call budget, including preparation.
const DefaultDecisionTimeout = 60 * time.Second

// DefaultDecisionMaxAttempts includes the first HTTP attempt.
const DefaultDecisionMaxAttempts = 3

// MaxDecisionResponseBytes bounds each streamed response body.
const MaxDecisionResponseBytes = 2 << 20

// DeciderOptions configures a model-bound classification backend.
type DeciderOptions struct {
	Model           string            // required, consumer-configured model
	BaseURL         string            // empty defaults to DefaultBaseURL
	ReasoningEffort string            // empty defaults to low; otherwise low/medium/high
	ServingTier     string            // empty or auto only
	Timeout         time.Duration     // zero defaults to 60s; positive is a total budget
	MaxAttempts     int               // zero defaults to 3; explicit values 1..3
	Headers         map[string]string // optional extra HTTP headers
	HTTPClient      *http.Client      // optional HTTP client (shallow-copied, redirects disabled)
}

// Decider implements core.Decider over non-streaming OpenAI Responses.
type Decider struct {
	endpoint string
	apiKey   string
	headers  map[string]string
	opts     DeciderOptions
	client   *http.Client
	draw     func(int64) int64
}

var _ core.Decider = (*Decider)(nil)

// DeciderError exposes safe metadata, never remote text or remote causes.
// Only caller input encoding failures retain an inspectable cause.
type DeciderError struct {
	Category   string
	StatusCode int
	cause      error
}

func (e *DeciderError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("decision: %s (%d)", e.Category, e.StatusCode)
	}
	return "decision: " + e.Category
}

func (e *DeciderError) Unwrap() error { return e.cause }

// NewDecider constructs a bounded Responses Decider with a private client snapshot.
func NewDecider(apiKey string, opts DeciderOptions) (*Decider, error) {
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(baseURL, "#") || strings.TrimSpace(opts.Model) == "" || opts.Timeout < 0 || opts.MaxAttempts < 0 || opts.MaxAttempts > 3 {
		return nil, &DeciderError{Category: "invalid-config"}
	}
	if opts.ReasoningEffort == "" {
		opts.ReasoningEffort = "low"
	}
	if opts.ReasoningEffort != "low" && opts.ReasoningEffort != "medium" && opts.ReasoningEffort != "high" {
		return nil, &DeciderError{Category: "invalid-config"}
	}
	if opts.ServingTier != "" && opts.ServingTier != "auto" {
		return nil, &DeciderError{Category: "invalid-config"}
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultDecisionTimeout
	}
	if opts.MaxAttempts == 0 {
		opts.MaxAttempts = DefaultDecisionMaxAttempts
	}
	client := *http.DefaultClient
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var headers map[string]string
	if len(opts.Headers) > 0 {
		headers = maps.Clone(opts.Headers)
	}
	return &Decider{
		endpoint: strings.TrimRight(baseURL, "/") + "/responses",
		apiKey:   apiKey,
		headers:  headers,
		opts:     opts,
		client:   &client,
		draw:     rand.Int64N,
	}, nil
}

// Decide classifies validated document data; on error only Usage is meaningful.
func (d *Decider) Decide(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	snapshot, err := core.NormalizeDecisionInput(in)
	if err != nil {
		var encoding *core.DecisionEncodingError
		if errors.As(err, &encoding) {
			return core.DecisionResult{}, &DeciderError{Category: "invalid-input", cause: err}
		}
		return core.DecisionResult{}, &DeciderError{Category: "invalid-input"}
	}
	in = snapshot
	body, err := buildDecisionRequest(in, d.opts)
	if err != nil {
		return core.DecisionResult{}, &DeciderError{Category: "invalid-input"}
	}
	var usage *core.DecisionUsage
	for attempt := 1; attempt <= d.opts.MaxAttempts; attempt++ {
		if err := callCtx.Err(); err != nil {
			return core.DecisionResult{Usage: usage}, decisionContextError(err)
		}
		result, retry, attemptErr := d.decisionAttempt(callCtx, in, body)
		combined, ok := addDecisionUsage(usage, result.Usage)
		if !ok {
			return core.DecisionResult{Usage: combined}, &DeciderError{Category: "protocol"}
		}
		usage = combined
		if err := callCtx.Err(); err != nil {
			return core.DecisionResult{Usage: usage}, decisionContextError(err)
		}
		if attemptErr == nil {
			result.Usage = usage
			return result, nil
		}
		if !retry || attempt == d.opts.MaxAttempts {
			return core.DecisionResult{Usage: usage}, attemptErr
		}
		timer := time.NewTimer(decisionBackoff(attempt, d.draw))
		select {
		case <-callCtx.Done():
			timer.Stop()
			return core.DecisionResult{Usage: usage}, decisionContextError(callCtx.Err())
		case <-timer.C:
		}
	}
	return core.DecisionResult{Usage: usage}, &DeciderError{Category: "protocol"}
}
func decisionContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("decision: cancelled: %w", context.Canceled)
	}
	return fmt.Errorf("decision: deadline: %w", context.DeadlineExceeded)
}
func decisionBackoff(attempt int, draw func(int64) int64) time.Duration {
	return time.Duration(draw(int64(time.Duration(attempt)*100*time.Millisecond) + 1))
}
func decisionRetryStatus(status int) bool {
	return status == 429 || status == 529 || status == 502 || status == 503 || status == 504
}
func decisionRetryTransport(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var network net.Error
	// The bounded retry contract explicitly includes legacy temporary network errors.
	return errors.As(err, &network) && (network.Timeout() || network.Temporary()) //nolint:staticcheck // SA1019: approved net.Error transient signal.
}
func addDecisionUsage(previous, next *core.DecisionUsage) (*core.DecisionUsage, bool) {
	if next == nil {
		return previous, true
	}
	if previous == nil {
		copyUsage := *next
		return &copyUsage, true
	}
	if previous.InputTokens > math.MaxInt64-next.InputTokens {
		return previous, false
	}
	if next.OutputTokens > math.MaxInt64-previous.OutputTokens {
		return previous, false
	}
	result := &core.DecisionUsage{InputTokens: previous.InputTokens + next.InputTokens, OutputTokens: previous.OutputTokens + next.OutputTokens}
	if previous.Cost != nil && next.Cost != nil {
		cost := *previous.Cost + *next.Cost
		if math.IsInf(cost, 0) || math.IsNaN(cost) {
			return result, false
		}
		result.Cost = &cost
	}
	return result, true
}
func (d *Decider) decisionAttempt(ctx context.Context, in core.DecisionInput, body []byte) (core.DecisionResult, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint, bytes.NewReader(body))
	if err != nil {
		return core.DecisionResult{}, false, &DeciderError{Category: "transport"}
	}
	req.Header.Set("Content-Type", "application/json")
	if d.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+d.apiKey)
	}
	for k, v := range d.headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return core.DecisionResult{}, decisionRetryTransport(err), &DeciderError{Category: "transport"}
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxDecisionResponseBytes+1))
	_ = resp.Body.Close()
	if len(responseBody) > MaxDecisionResponseBytes {
		return core.DecisionResult{}, false, &DeciderError{Category: "response-too-large"}
	}
	if readErr != nil {
		return core.DecisionResult{}, decisionRetryTransport(readErr), &DeciderError{Category: "transport"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var raw map[string]json.RawMessage
		_ = json.Unmarshal(responseBody, &raw)
		usage, _ := decisionUsage(raw["usage"])
		return core.DecisionResult{Usage: usage}, decisionRetryStatus(resp.StatusCode), &DeciderError{Category: "http-status", StatusCode: resp.StatusCode}
	}
	result, err := d.decodeResponse(in, responseBody)
	return result, false, err
}
func (d *Decider) decodeResponse(in core.DecisionInput, body []byte) (core.DecisionResult, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return core.DecisionResult{}, &DeciderError{Category: "protocol"}
	}
	usage, validUsage := decisionUsage(raw["usage"])
	failed := core.DecisionResult{Usage: usage}
	var wire decisionWire
	if err := json.Unmarshal(body, &wire); err != nil || wire.Status != "completed" || !validUsage {
		return failed, &DeciderError{Category: "protocol"}
	}
	var texts []string
	for _, item := range wire.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			if part.Type == "refusal" {
				return core.DecisionResult{Usage: usage}, &DeciderError{Category: "protocol"}
			}
			if part.Type == "output_text" {
				texts = append(texts, part.Text)
			}
		}
	}
	answers, err := decodeDecisionOutput(in, strings.Join(texts, ""))
	if err != nil {
		return core.DecisionResult{Usage: usage}, &DeciderError{Category: "protocol"}
	}
	model := wire.Model
	if model == "" {
		model = d.opts.Model
	}
	result := core.DecisionResult{Model: model, ID: wire.ID, Answers: answers, Usage: usage}
	if err := core.ValidateDecisionResult(in, result); err != nil {
		return failed, &DeciderError{Category: "protocol"}
	}
	return result, nil
}
func decisionUsage(raw json.RawMessage) (*core.DecisionUsage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	selected := map[string]json.RawMessage{}
	for _, key := range []string{"input_tokens", "output_tokens"} {
		if value, ok := fields[key]; ok {
			selected[key] = value
		}
	}
	b, err := json.Marshal(selected)
	if err != nil {
		return nil, false
	}
	var tokens core.DecisionUsage
	if err := json.Unmarshal(b, &tokens); err != nil {
		return nil, false
	}
	if cost, ok := fields["cost"]; ok {
		selected["cost"] = cost
		b, err = json.Marshal(selected)
		if err != nil {
			return &tokens, false
		}
		var complete core.DecisionUsage
		if err := json.Unmarshal(b, &complete); err != nil {
			return &tokens, false
		}
		return &complete, true
	}
	return &tokens, true
}

type decisionWire struct {
	Status string  `json:"status"`
	Model  string  `json:"model"`
	ID     *string `json:"id"`
	Output []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}
