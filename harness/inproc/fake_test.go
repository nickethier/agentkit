package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/journal"
)

var update = flag.Bool("update", false, "rewrite golden files")

// stepClock advances by one second on every reading, so journal timestamps
// are deterministic.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func newStepClock() *stepClock {
	return &stepClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Second)
	return c.now
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// reply is one scripted completer outcome. A non-nil hold blocks the call
// until it is closed or the call's context ends (only until it is closed
// with ignoreCtx); with untilDeadline the call instead blocks until its
// context ends and returns resp a millisecond later, as a response that
// arrives just after the deadline.
type reply struct {
	resp          core.CompleteResponse
	err           error
	hold          chan struct{}
	ignoreCtx     bool
	untilDeadline bool
}

// scriptedCompleter returns scripted replies in order and records every
// request it receives as JSON.
type scriptedCompleter struct {
	mu       sync.Mutex
	replies  []reply
	requests []json.RawMessage
	started  chan struct{}
}

func newCompleter(replies ...reply) *scriptedCompleter {
	return &scriptedCompleter{replies: replies, started: make(chan struct{}, 64)}
}

func (c *scriptedCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	if p.MaxTokens <= 0 {
		// Providers such as Anthropic require a positive output cap and
		// reject the request before it reaches the model.
		return nil, fmt.Errorf("max_tokens must be positive, got %d", p.MaxTokens)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.requests = append(c.requests, data)
	if len(c.replies) == 0 {
		c.mu.Unlock()
		return nil, errors.New("no scripted reply")
	}
	r := c.replies[0]
	c.replies = c.replies[1:]
	c.mu.Unlock()
	c.started <- struct{}{}
	if r.untilDeadline {
		<-ctx.Done()
		time.Sleep(time.Millisecond)
		return core.NewStreamIter(nil, r.resp, r.err), nil
	}
	if r.hold != nil && r.ignoreCtx {
		<-r.hold
	} else if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return core.NewStreamIter(nil, r.resp, r.err), nil
}

func (c *scriptedCompleter) Requests() []json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]json.RawMessage(nil), c.requests...)
}

// waitStarted blocks until the completer has received n more calls.
func (c *scriptedCompleter) waitStarted(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-c.started:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for a model call")
		}
	}
}

func text(s string) reply {
	return reply{resp: core.CompleteResponse{Content: []core.ContentBlock{&core.TextBlock{Text: s}}, StopReason: "end_turn", Usage: core.Usage{InputTokens: 10, OutputTokens: 3}}}
}

func calls(stop string, blocks ...*core.ToolCallBlock) reply {
	content := make([]core.ContentBlock, len(blocks))
	for i, b := range blocks {
		content[i] = b
	}
	return reply{resp: core.CompleteResponse{Content: content, StopReason: stop, Usage: core.Usage{InputTokens: 10, OutputTokens: 3}}}
}

func held(r reply) (reply, chan struct{}) {
	r.hold = make(chan struct{})
	return r, r.hold
}

// hookedAccounting runs onCompletion before settling each completion, so a
// test can make accounting slow or move the clock.
type hookedAccounting struct {
	budget.Accounting
	onCompletion func()
}

func (a hookedAccounting) Completion(u core.Usage, err error) budget.Charge {
	a.onCompletion()
	return a.Accounting.Completion(u, err)
}

// fixture is a harness wired to deterministic fakes.
type fixture struct {
	cfg       inproc.Config
	completer *scriptedCompleter
	journal   *journal.Memory
	clock     *stepClock
}

func newFixture(c *scriptedCompleter) *fixture {
	clock := newStepClock()
	j := journal.NewMemory()
	return &fixture{
		completer: c,
		journal:   j,
		clock:     clock,
		cfg: inproc.Config{
			Completer:  c,
			Model:      "test-model",
			Journal:    j,
			Accounting: budget.ConservativeOpenAI{FixedOverhead: 1},
			Clock:      clock.Now,
			Seed:       func() [16]byte { return [16]byte{1} },
		},
	}
}

func (f *fixture) harness(t *testing.T) *inproc.Harness {
	t.Helper()
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func (f *fixture) records(t *testing.T, id string) []journal.Record {
	t.Helper()
	recs, err := f.journal.Range(context.Background(), id+"/session", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	return recs
}

// events returns the session events of the given kind, in order.
func (f *fixture) events(t *testing.T, id, kind string) []journal.Event {
	t.Helper()
	var out []journal.Event
	for _, r := range f.records(t, id) {
		for _, e := range r.Events {
			if e.Kind == kind {
				out = append(out, e)
			}
		}
	}
	return out
}

func request(id string, l harness.Limits) harness.Request {
	return harness.Request{
		ExecutionID: id,
		Task:        "Find the failing service.",
		Context:     json.RawMessage(`{"alert":"latency"}`),
		Limits:      l,
	}
}

// wait runs Wait with a test timeout.
func wait(t *testing.T, e harness.Execution) (harness.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return e.Wait(ctx)
}

func wantCode(t *testing.T, err error, code harness.ErrorCode) {
	t.Helper()
	var ae *harness.ExecutionError
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v, want *ExecutionError %s", err, code)
	}
	if ae.Code != code {
		t.Fatalf("error code = %s (%s), want %s", ae.Code, ae.Message, code)
	}
}

func decode[T any](t *testing.T, e journal.Event) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(e.Payload, &v); err != nil {
		t.Fatalf("decode %s: %v", e.Kind, err)
	}
	return v
}

// sessionGolden is the verifiable artifact of one session: what the model
// saw, how the execution ended, and the session journal.
type sessionGolden struct {
	Requests []json.RawMessage       `json:"requests"`
	Result   *harness.Result         `json:"result,omitempty"`
	Error    *harness.ExecutionError `json:"error,omitempty"`
	Journal  []journal.Record        `json:"journal"`
	// State is the session state a test checks beside the journal.
	State any `json:"state,omitempty"`
}

func checkGolden(t *testing.T, f *fixture, id string, result harness.Result, err error) {
	t.Helper()
	checkStateGolden(t, f, id, result, err, nil)
}

// checkStateGolden is checkGolden with state artifacts in the golden.
func checkStateGolden(t *testing.T, f *fixture, id string, result harness.Result, err error, state any) {
	t.Helper()
	g := sessionGolden{Requests: f.completer.Requests(), Journal: f.records(t, id), State: state}
	var ae *harness.ExecutionError
	switch {
	case errors.As(err, &ae):
		g.Error = ae
	case err != nil:
		t.Fatalf("Wait: %v", err)
	default:
		g.Result = &result
	}
	got, mErr := json.MarshalIndent(g, "", "  ")
	if mErr != nil {
		t.Fatalf("marshal golden: %v", mErr)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "session", t.Name()+".golden.json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, rErr := os.ReadFile(path)
	if rErr != nil {
		t.Fatalf("read golden (run with -update): %v", rErr)
	}
	if string(got) != string(want) {
		t.Fatalf("session differs from %s (run with -update to accept):\n%s", path, got)
	}
}

// fakeTool is a catalog tool the session never executes in these tests.
type fakeTool struct{ name, description string }

func (t fakeTool) Name() string        { return t.name }
func (t fakeTool) Description() string { return t.description }
func (t fakeTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)
}
func (t fakeTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "", errors.New("fakeTool is never executed")
}

// fakeDecider enables classify; the session never calls it in these tests.
type fakeDecider struct{}

func (fakeDecider) Decide(context.Context, core.DecisionInput) (core.DecisionResult, error) {
	return core.DecisionResult{}, errors.New("fakeDecider is never called")
}

// copySession writes src's session records for id into dst, up to and
// including the first event of kind stopKind, so a test can rebuild the
// journal a crash at that point would have left.
func copySession(t *testing.T, src, dst *journal.Memory, id, stopKind string) {
	t.Helper()
	ctx := context.Background()
	recs, err := src.Range(ctx, id+"/session", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	for _, r := range recs {
		var events []journal.Event
		stop := false
		for _, e := range r.Events {
			events = append(events, e)
			if e.Kind == stopKind {
				stop = true
				break
			}
		}
		if _, err := dst.Append(ctx, id+"/session", r.Seq-1, events); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if stop {
			return
		}
	}
	t.Fatalf("no %s event in session %s", stopKind, id)
}
