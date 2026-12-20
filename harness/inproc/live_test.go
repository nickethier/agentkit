//go:build live

package inproc_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/provider/openai"
)

// liveSequence orders model requests and tool invocations on one counter,
// so the test can tell whether a request was sent after a tool ran.
type liveSequence struct{ n atomic.Int64 }

func (s *liveSequence) next() int64 { return s.n.Add(1) }

// recordingCompleter forwards to a real Completer and keeps every request
// it was sent, with its position on the shared sequence, so the transcript
// shows exactly what the model saw and when.
type recordingCompleter struct {
	inner core.Completer
	seq   *liveSequence
	mu    sync.Mutex
	sent  []core.CompleteParams
	at    []int64
}

func (c *recordingCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	c.mu.Lock()
	c.sent = append(c.sent, p)
	c.at = append(c.at, c.seq.next())
	c.mu.Unlock()
	return c.inner.Stream(ctx, p)
}

// Sent returns a copy of every model request recorded so far, in send
// order, for transcript inspection.
func (c *recordingCompleter) Sent() []core.CompleteParams {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]core.CompleteParams(nil), c.sent...)
}

// SentAt returns the shared-sequence position of each recorded request,
// index-aligned with Sent.
func (c *recordingCompleter) SentAt() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.at...)
}

// forecastCalls records the shared-sequence position of the first
// weather.forecast invocation; zero means it never ran.
type forecastCalls struct {
	seq   *liveSequence
	first atomic.Int64
}

func (f *forecastCalls) record() { f.first.CompareAndSwap(0, f.seq.next()) }

// liveEnv returns the first non-empty value among the named environment
// variables, skipping the test with the first name when all are unset.
func liveEnv(t *testing.T, names ...string) string {
	t.Helper()
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	t.Skipf("live test not run: %s is unset", names[0])
	return ""
}

type weatherQuery struct {
	Location string `json:"location" jsonschema:"description=City name, e.g. Los Gatos"`
}

// weatherCatalog holds two read-only tools: a location lookup and a forecast.
// The forecast carries forecastID, a per-run value the model can only learn
// by calling the tool and reading its result; calls records when it first ran.
func weatherCatalog(t *testing.T, forecastID string, calls *forecastCalls) *catalog.Catalog {
	t.Helper()
	lookup := core.NewTool("weather.lookup", "Resolve a city name to coordinates and a forecast grid ID.",
		func(context.Context, weatherQuery) (string, error) {
			return `{"location":"Los Gatos, CA","lat":37.2358,"lon":-121.9624,"gridId":"MTR/97,84"}`, nil
		})
	forecast := core.NewTool("weather.forecast", "Return the multi-day forecast for a city.",
		func(context.Context, weatherQuery) (string, error) {
			calls.record()
			return `{"location":"Los Gatos, CA","forecastId":"` + forecastID + `","periods":[` +
				`{"name":"Today","temperatureF":78,"shortForecast":"Sunny","windMph":5},` +
				`{"name":"Tonight","temperatureF":52,"shortForecast":"Clear","windMph":3},` +
				`{"name":"Tomorrow","temperatureF":74,"shortForecast":"Patchy fog then sunny","windMph":8}]}`, nil
		})
	c, err := catalog.New([]catalog.Group{{Name: "weather", Description: "Read-only weather lookups.", Tools: []core.Tool{lookup, forecast}}})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	return c
}

// liveTranscript is the artifact a live run leaves behind for inspection.
type liveTranscript struct {
	Request  harness.Request       `json:"request"`
	Sent     []core.CompleteParams `json:"sent"`
	Result   *harness.Result       `json:"result,omitempty"`
	Error    string                `json:"error,omitempty"`
	ErrCode  harness.ErrorCode     `json:"errorCode,omitempty"`
	Session  []journal.Record      `json:"session"`
	Recorded time.Time             `json:"recorded"`
}

// TestLiveTwoTurnTask runs the in-process harness against a real model
// through the GenAI gateway: the model must call the weather tools, see the
// result as an observation on a later turn, and then complete with a summary
// quoting the per-run forecast ID only that result reveals.
func TestLiveTwoTurnTask(t *testing.T) {
	apiKey := liveEnv(t, "AGENTKIT_OPENAI_API_KEY", "OPENAI_API_KEY")
	baseURL := os.Getenv("AGENTKIT_OPENAI_BASE_URL")
	model := liveEnv(t, "AGENTKIT_LIVE_MODEL")

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	forecastID := "forecast-" + hex.EncodeToString(nonce)

	const maxResponseBytes = 1 << 20
	seq := &liveSequence{}
	calls := &forecastCalls{seq: seq}
	rec := &recordingCompleter{inner: openai.New(apiKey, openai.WithBaseURL(baseURL), openai.WithMaxResponseBytes(maxResponseBytes)), seq: seq}
	j := journal.NewMemory()
	h, err := inproc.New(inproc.Config{
		Completer:  rec,
		Model:      model,
		Catalog:    weatherCatalog(t, forecastID, calls),
		Journal:    j,
		Accounting: budget.ConservativeOpenAI{FixedOverhead: 256},
		Session:    inproc.SessionLimits{MaxResponseBytes: maxResponseBytes},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	now := time.Now().UTC()
	stamp := now.Format("20060102T150405Z")
	req := harness.Request{
		ExecutionID: "live-" + stamp,
		Task: "Find the forecast for Los Gatos and return {summary}. " +
			"First call the weather tools and print their result; do not complete in the same script. " +
			"After reading the result, complete with a summary that quotes the forecast's forecastId verbatim.",
		Tools:  harness.ToolGrant{All: true},
		Output: harness.OutputDefinition{Schema: json.RawMessage(summarySchema)},
		Limits: harness.Limits{MaxTurns: 8, MaxWallTime: 5 * time.Minute},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	result, runErr := harness.Run(ctx, h, req)

	session, err := j.Range(context.Background(), req.ExecutionID+"/session", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	writeLiveTranscript(t, stamp, liveTranscript{
		Request: req, Sent: rec.Sent(), Result: resultOrNil(result, runErr),
		Error: errString(runErr), ErrCode: errCode(runErr), Session: session, Recorded: now,
	})

	if runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}
	st, err := h.Status(context.Background(), req.ExecutionID)
	if err != nil || st.State != harness.StateCompleted {
		t.Fatalf("Status = %+v, %v; want COMPLETED", st, err)
	}
	var out struct{ Summary string }
	if err := json.Unmarshal(result.Output, &out); err != nil || out.Summary == "" {
		t.Fatalf("output = %s (%v), want a non-empty summary", result.Output, err)
	}
	if !strings.Contains(out.Summary, forecastID) {
		t.Errorf("summary step missing: summary %q does not quote forecast ID %s, so the forecast result never informed it", out.Summary, forecastID)
	}
	wantForecastDelivered(t, session, rec.Sent(), rec.SentAt(), calls.first.Load(), forecastID)
	t.Logf("completed in %d turns: %s", result.Metadata.Turns, out.Summary)
}

// wantForecastDelivered asserts that the forecast result reached the model
// before it completed: weather.forecast ran, and a model request sent after
// that first call, no later than the request whose response completed the
// run, carries the forecast ID. Completion ends the run, so the completing
// request is the last one recorded. A script that calls the forecast and
// completes in the same turn sends no such request and fails.
func wantForecastDelivered(t *testing.T, session []journal.Record, sent []core.CompleteParams, sentAt []int64, forecastAt int64, forecastID string) {
	t.Helper()
	completed := false
	for _, r := range session {
		for _, e := range r.Events {
			if e.Kind == kindCompleted {
				completed = true
			}
		}
	}
	if !completed {
		t.Fatal("completion step missing: session has no agent.completed event")
	}
	if forecastAt == 0 {
		t.Fatal("forecast step missing: weather.forecast was never invoked")
	}
	for i, p := range sent {
		if sentAt[i] > forecastAt && requestCarries(p, forecastID) {
			return
		}
	}
	t.Fatalf("forecast delivery step missing: none of the %d model request(s) sent after weather.forecast first ran carries forecast ID %s, so the model completed without seeing the forecast result", len(sent), forecastID)
}

// requestCarries reports whether request p contains text in a text or
// tool-result block.
func requestCarries(p core.CompleteParams, text string) bool {
	for _, m := range p.Messages {
		for _, b := range m.Content {
			switch b := b.(type) {
			case *core.TextBlock:
				if strings.Contains(b.Text, text) {
					return true
				}
			case *core.ToolResultBlock:
				if strings.Contains(b.Output, text) {
					return true
				}
			}
		}
	}
	return false
}

// writeLiveTranscript writes tr as indented JSON under $AGENTKIT_ARTIFACT_DIR;
// it does nothing when the variable is unset.
func writeLiveTranscript(t *testing.T, stamp string, tr liveTranscript) {
	t.Helper()
	dir := os.Getenv("AGENTKIT_ARTIFACT_DIR")
	if dir == "" {
		return
	}
	data, err := json.MarshalIndent(tr, "", "  ")
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("artifact dir: %v", err)
	}
	path := filepath.Join(dir, "live-"+stamp+".json")
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	t.Logf("transcript: %s", path)
}

func resultOrNil(r harness.Result, err error) *harness.Result {
	if err != nil {
		return nil
	}
	return &r
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func errCode(err error) harness.ErrorCode {
	var ae *harness.ExecutionError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}
