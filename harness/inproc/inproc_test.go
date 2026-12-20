package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/journal"
)

const (
	kindCreated   = "agent.created.v1"
	kindRequested = "agent.model.requested.v1"
	kindCommitted = "agent.model.committed.v1"
	kindTurn      = "agent.turn.committed.v1"
	kindFailed    = "agent.failed.v1"
)

// runToEnd starts req on a fresh harness and waits for the outcome.
func runToEnd(t *testing.T, f *fixture, req harness.Request) (harness.Result, error) {
	t.Helper()
	h := f.harness(t)
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return wait(t, e)
}

// wantCorrection asserts that turn 1 committed as a correction and that the
// second model request carries its feedback.
func wantCorrection(t *testing.T, f *fixture, id string) inproc.TurnCommitted {
	t.Helper()
	turns := f.events(t, id, kindTurn)
	if len(turns) == 0 {
		t.Fatal("no turn committed")
	}
	turn := decode[inproc.TurnCommitted](t, turns[0])
	if turn.Kind != "correction" || !turn.IsError || turn.Executed || turn.Feedback == "" {
		t.Fatalf("turn 1 = %+v, want an unexecuted error correction with feedback", turn)
	}
	reqs := f.completer.Requests()
	if len(reqs) < 2 {
		t.Fatalf("model saw %d requests, want at least 2", len(reqs))
	}
	feedback, _ := json.Marshal(turn.Feedback)
	if !strings.Contains(string(reqs[1]), string(feedback)) {
		t.Fatalf("second request does not carry the correction %s:\n%s", feedback, reqs[1])
	}
	return turn
}

func TestProseReplyGetsCorrection(t *testing.T) {
	f := newFixture(newCompleter(text("The service is probably fine."), text("Still prose.")))
	id := "prose"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantCorrection(t, f, id)
	checkGolden(t, f, id, result, err)
}

func TestWrongToolGetsCorrection(t *testing.T) {
	f := newFixture(newCompleter(
		calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "shell", Input: json.RawMessage(`{"cmd":"ls"}`)}),
		text("giving up"),
	))
	id := "wrong-tool"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantCorrection(t, f, id)
	checkGolden(t, f, id, result, err)
}

func TestTwoCallsGetCorrection(t *testing.T) {
	f := newFixture(newCompleter(
		calls("tool_use",
			&core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":"return 1"}`)},
			&core.ToolCallBlock{ID: "call_2", Name: "codemode", Input: json.RawMessage(`{"code":"return 2"}`)},
		),
		text("giving up"),
	))
	id := "two-calls"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantCorrection(t, f, id)
	checkGolden(t, f, id, result, err)
}

func TestMalformedInputJournaledAndCorrected(t *testing.T) {
	f := newFixture(newCompleter(
		calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":`)}),
		text("giving up"),
	))
	id := "malformed"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	committed := f.events(t, id, kindCommitted)
	if len(committed) == 0 {
		t.Fatal("no model.committed event")
	}
	c := decode[inproc.ModelCommitted](t, committed[0])
	if c.Status != "ok" || len(c.Content) != 1 || c.Content[0].Type != "tool_call" || c.Content[0].InputBytes != `{"code":` {
		t.Fatalf("committed content = %+v, want the malformed input verbatim", c)
	}
	if !strings.Contains(string(committed[0].Payload), `"inputBytes":"{\"code\":"`) {
		t.Fatalf("payload does not store input bytes as a string: %s", committed[0].Payload)
	}
	wantCorrection(t, f, id)
	checkGolden(t, f, id, result, err)
}

func TestTruncatedResponseCorrection(t *testing.T) {
	truncated := text("I will call codemode with")
	truncated.resp.StopReason = "max_tokens"
	f := newFixture(newCompleter(truncated, text("giving up")))
	id := "truncated"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantCorrection(t, f, id)
	checkGolden(t, f, id, result, err)
}

func TestOversizedResponseCorrection(t *testing.T) {
	f := newFixture(newCompleter(text(strings.Repeat("x", 2048)), text("giving up")))
	f.cfg.Session.MaxResponseBytes = 512
	id := "oversized"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantCorrection(t, f, id)
	c := decode[inproc.ModelCommitted](t, f.events(t, id, kindCommitted)[0])
	if len(c.Content) != 0 {
		t.Fatalf("oversized content was journaled: %d blocks", len(c.Content))
	}
	checkGolden(t, f, id, result, err)
}

func TestProviderFailureWithUsage(t *testing.T) {
	failure := reply{err: errors.New("upstream 500: secret detail"), resp: core.CompleteResponse{Usage: core.Usage{InputTokens: 40, OutputTokens: 7}}}
	f := newFixture(newCompleter(failure))
	tree := budget.NewTree(budget.Limits{})
	f.cfg.Budget = tree
	id := "provider-failure"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeModelProviderFailed)
	if strings.Contains(err.Error(), "secret detail") {
		t.Fatalf("provider error leaked into message: %q", err)
	}
	committed := f.events(t, id, kindCommitted)
	if len(committed) != 1 {
		t.Fatalf("committed events = %d, want 1", len(committed))
	}
	c := decode[inproc.ModelCommitted](t, committed[0])
	if c.Status != "failed" || c.ErrorCode == "" || c.Usage.InputTokens != 40 || c.Usage.OutputTokens != 7 {
		t.Fatalf("committed = %+v, want failed with usage", c)
	}
	requested := decode[inproc.ModelRequested](t, f.events(t, id, kindRequested)[0])
	charged, calls := tree.Usage(id)
	if calls != 1 || charged != c.Charge.Units || charged < requested.Reservation || charged < 47 {
		t.Fatalf("tree usage = (%d, %d), journaled charge %+v reservation %d", charged, calls, c.Charge, requested.Reservation)
	}
	checkGolden(t, f, id, result, err)
}

func TestStartIdempotent(t *testing.T) {
	first, release := held(text("prose"))
	f := newFixture(newCompleter(first, text("more prose")))
	h := f.harness(t)
	req := request("idem", harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	a, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	b, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if a.ID() != b.ID() {
		t.Fatalf("IDs differ: %q vs %q", a.ID(), b.ID())
	}
	st, err := h.Status(context.Background(), "idem")
	if err != nil || st.State != harness.StateRunning {
		t.Fatalf("Status = %+v, %v; want RUNNING", st, err)
	}
	close(release)
	_, errA := wait(t, a)
	_, errB := wait(t, b)
	wantCode(t, errA, harness.CodeCorrectionsExceeded)
	wantCode(t, errB, harness.CodeCorrectionsExceeded)

	c, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start after terminal: %v", err)
	}
	_, errC := wait(t, c)
	wantCode(t, errC, harness.CodeCorrectionsExceeded)
	if n := len(f.events(t, "idem", kindCreated)); n != 1 {
		t.Fatalf("agent.created events = %d, want 1", n)
	}
	if n := len(f.completer.Requests()); n != 2 {
		t.Fatalf("model requests = %d, want 2", n)
	}
	st, err = h.Status(context.Background(), "idem")
	if err != nil || st.State != harness.StateFailed || st.Err == nil || st.Err.Code != harness.CodeCorrectionsExceeded {
		t.Fatalf("Status = %+v, %v; want FAILED with CORRECTIONS_EXCEEDED", st, err)
	}
}

func TestStartConflictWhileRunning(t *testing.T) {
	first, release := held(text("prose"))
	f := newFixture(newCompleter(first, text("more prose")))
	h := f.harness(t)
	req := request("conflict-running", harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	other := req
	other.Task = "A different task."
	if _, err := h.Start(context.Background(), other); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("Start with a different request = %v, want ErrExecutionConflict", err)
	}
	close(release)
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeCorrectionsExceeded)
}

func TestStartConflictAfterTerminal(t *testing.T) {
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	req := request("conflict-terminal", harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	_, err := runToEnd(t, f, req)
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	other := req
	other.Limits.MaxTurns = 6
	if _, err := f.harness(t).Start(context.Background(), other); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("Start with a different request = %v, want ErrExecutionConflict", err)
	}
}

func TestResumeNotFound(t *testing.T) {
	h := newFixture(newCompleter()).harness(t)
	if _, err := h.Resume(context.Background(), "never-created"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("Resume = %v, want ErrNotFound", err)
	}
	if _, err := h.Status(context.Background(), "never-created"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("Status = %v, want ErrNotFound", err)
	}
}

// interrupt starts req, waits for its first model call, and closes the
// harness so the journal holds agent.created and agent.model.requested only.
func interrupt(t *testing.T, f *fixture, req harness.Request) {
	t.Helper()
	first, _ := held(text("never delivered"))
	f.completer.replies = append([]reply{first}, f.completer.replies...)
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	f.completer.waitStarted(t, 1)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := wait(t, e); !errors.Is(err, inproc.ErrClosed) {
		t.Fatalf("Wait after Close = %v, want ErrClosed", err)
	}
	var kinds []string
	for _, r := range f.records(t, req.ExecutionID) {
		for _, ev := range r.Events {
			kinds = append(kinds, ev.Kind)
		}
	}
	if strings.Join(kinds, ",") != kindCreated+","+kindRequested {
		t.Fatalf("journal after interrupt = %v", kinds)
	}
	st, err := f.harness(t).Status(context.Background(), req.ExecutionID)
	if err != nil || st.State != harness.StateInterrupted {
		t.Fatalf("Status after interrupt = %+v, %v; want INTERRUPTED", st, err)
	}
}

func TestResumeReissuesUncommittedModelCall(t *testing.T) {
	f := newFixture(newCompleter(text("prose after restart"), text("more prose")))
	id := "reissue"
	req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	interrupt(t, f, req)

	e, err := f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	requested := f.events(t, id, kindRequested)
	if len(requested) != 3 {
		t.Fatalf("model.requested events = %d, want 3", len(requested))
	}
	second := decode[inproc.ModelRequested](t, requested[1])
	if second.Turn != 1 || second.Attempt != 2 || !second.Reissue || requested[1].OperationID != "t1.m2" {
		t.Fatalf("reissued request = %+v op %q, want turn 1 attempt 2 reissue", second, requested[1].OperationID)
	}
	reissued := 0
	for _, ev := range requested {
		if decode[inproc.ModelRequested](t, ev).Reissue {
			reissued++
		}
	}
	if reissued != 1 {
		t.Fatalf("reissued model calls = %d, want 1", reissued)
	}
	st, stErr := f.harness(t).Status(context.Background(), id)
	if stErr != nil || st.Usage.ModelCalls != 3 {
		t.Fatalf("Status = %+v, %v; want 3 model calls", st, stErr)
	}
	reqs := f.completer.Requests()
	if len(reqs) != 3 || string(reqs[0]) != string(reqs[1]) {
		t.Fatalf("reissue did not resend the same request:\n%s\n%s", reqs[0], reqs[len(reqs)-1])
	}
	checkGolden(t, f, id, result, err)
}

func TestContextLimit(t *testing.T) {
	req := request("context-limit", harness.Limits{MaxTurns: 5, MaxCorrections: 3})
	probe := newFixture(newCompleter(text("prose")))
	_, _ = runToEnd(t, probe, req)
	firstSize := len(probe.completer.Requests()[0])

	f := newFixture(newCompleter(text("prose"), text("more prose")))
	f.cfg.Session.MaxConversationBytes = firstSize + 16
	result, err := runToEnd(t, f, req)
	wantCode(t, err, harness.CodeContextLimit)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1", n)
	}
	if n := len(f.events(t, req.ExecutionID, kindTurn)); n != 1 {
		t.Fatalf("turns committed = %d, want 1", n)
	}
	checkGolden(t, f, req.ExecutionID, result, err)
}

func TestWallTimeAbsolute(t *testing.T) {
	f := newFixture(newCompleter())
	id := "wall-time"
	req := request(id, harness.Limits{MaxTurns: 5, MaxWallTime: time.Hour})
	interrupt(t, f, req)
	f.clock.Advance(2 * time.Hour)

	e, err := f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeTimeout)
	if n := len(f.completer.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1 (no reissue after the deadline)", n)
	}
	if n := len(f.events(t, id, kindFailed)); n != 1 {
		t.Fatalf("agent.failed events = %d, want 1", n)
	}
	checkGolden(t, f, id, result, err)
}

// sentParams decodes the fields of a recorded model request the tests check.
type sentParams struct {
	SystemPrompt string `json:"system_prompt"`
	MaxTokens    int    `json:"max_tokens"`
}

func sent(t *testing.T, f *fixture) []sentParams {
	t.Helper()
	var out []sentParams
	for _, r := range f.completer.Requests() {
		var p sentParams
		if err := json.Unmarshal(r, &p); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		out = append(out, p)
	}
	return out
}

func TestModelCallOutputCap(t *testing.T) {
	cases := []struct {
		name              string
		maxResponseTokens int
		maxOutputTokens   int64
		want              []int
	}{
		// Each scripted reply reports 3 output tokens.
		{name: "default", want: []int{8192, 8192}},
		{name: "remaining_allowance", maxOutputTokens: 100, want: []int{100, 97}},
		{name: "host_cap", maxResponseTokens: 50, maxOutputTokens: 100, want: []int{50, 50}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(newCompleter(text("prose"), text("more prose")))
			f.cfg.MaxResponseTokens = tc.maxResponseTokens
			id := "output-cap"
			result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1, MaxInputTokens: 1 << 20, MaxOutputTokens: tc.maxOutputTokens}))
			wantCode(t, err, harness.CodeCorrectionsExceeded)
			params := sent(t, f)
			if len(params) != len(tc.want) {
				t.Fatalf("model requests = %d, want %d", len(params), len(tc.want))
			}
			for i, p := range params {
				if p.MaxTokens != tc.want[i] {
					t.Fatalf("request %d max_tokens = %d, want %d", i+1, p.MaxTokens, tc.want[i])
				}
			}
			checkGolden(t, f, id, result, err)
		})
	}
}

func TestResumeClassifiesWithJournaledLimits(t *testing.T) {
	codeCall := calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":"return '` + strings.Repeat("a", 300) + `'"}`)})
	cases := []struct {
		name    string
		reply   reply
		resumed inproc.SessionLimits
	}{
		// Live: a valid call. Under the resumed config it would be a
		// source-size correction.
		{name: "source_ceiling", reply: codeCall, resumed: inproc.SessionLimits{MaxSourceBytes: 100}},
		// Live: a prose correction. Under the resumed config it would be a
		// response-size correction.
		{name: "response_ceiling", reply: text(strings.Repeat("x", 2048)), resumed: inproc.SessionLimits{MaxResponseBytes: 512}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := "journaled-limits"
			req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1})
			live := newFixture(newCompleter(tc.reply, text("giving up")))
			_, liveErr := runToEnd(t, live, req)
			liveTurns := live.events(t, id, kindTurn)

			resumed := newFixture(newCompleter(text("giving up")))
			resumed.cfg.Session = tc.resumed
			resumed.cfg.MaxResponseTokens = 7
			copySession(t, live.journal, resumed.journal, id, kindCommitted)
			e, err := resumed.harness(t).Resume(context.Background(), id)
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			_, resumedErr := wait(t, e)

			var liveAE, resumedAE *harness.ExecutionError
			if !errors.As(liveErr, &liveAE) || !errors.As(resumedErr, &resumedAE) || *liveAE != *resumedAE {
				t.Fatalf("resumed outcome %v, want the live outcome %v", resumedErr, liveErr)
			}
			resumedTurns := resumed.events(t, id, kindTurn)
			if len(resumedTurns) != len(liveTurns) {
				t.Fatalf("resumed turns = %d, live turns = %d", len(resumedTurns), len(liveTurns))
			}
			for i := range liveTurns {
				if string(resumedTurns[i].Payload) != string(liveTurns[i].Payload) {
					t.Fatalf("turn %d: resumed %s, live %s", i+1, resumedTurns[i].Payload, liveTurns[i].Payload)
				}
			}
			for i, p := range sent(t, resumed) {
				if p.MaxTokens != 8192 {
					t.Fatalf("resumed request %d max_tokens = %d, want the journaled 8192", i+1, p.MaxTokens)
				}
			}
		})
	}
}

// TestWallTimeInterruptsModelCall runs in a synctest bubble: the held call
// observes the deadline through its context, which needs the time package's
// clock, and the bubble's fake clock passes the deadline only once the call
// is blocked, never while the run is still reaching it.
func TestWallTimeInterruptsModelCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalled, _ := held(text("never delivered"))
		f := newFixture(newCompleter(stalled))
		f.cfg.Clock = time.Now
		id := "wall-time-call"
		_, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxWallTime: 200 * time.Millisecond}))
		wantCode(t, err, harness.CodeTimeout)
		var kinds []string
		for _, r := range f.records(t, id) {
			for _, ev := range r.Events {
				kinds = append(kinds, ev.Kind)
			}
		}
		if got := strings.Join(kinds, ","); got != strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindFailed}, ",") {
			t.Fatalf("journal = %s", got)
		}
		c := decode[inproc.ModelCommitted](t, f.events(t, id, kindCommitted)[0])
		if c.Status != "failed" {
			t.Fatalf("committed = %+v, want failed", c)
		}
	})
}

func TestPromptCarriesCatalogContract(t *testing.T) {
	cat, err := catalog.New([]catalog.Group{
		{Name: "logs", Description: "Search service logs.", Tools: []core.Tool{fakeTool{"logs_search", "Search logs by query."}}},
		{Name: "metrics", Description: "Query service metrics.", Tools: []core.Tool{fakeTool{"metrics_query", "Query a metric."}}},
	})
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	f.cfg.Catalog = cat
	id := "catalog-prompt"
	req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	req.Tools = harness.ToolGrant{Names: []string{"logs_search"}}
	result, err := runToEnd(t, f, req)
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	prompt := sent(t, f)[0].SystemPrompt
	for _, want := range []string{"Tool discovery:", "declare function searchTools", "- logs (1 tool): Search service logs.", "agent.complete("} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("system prompt lacks %q:\n%s", want, prompt)
		}
	}
	for _, absent := range []string{"metrics", "Classification:"} {
		if strings.Contains(prompt, absent) {
			t.Fatalf("system prompt carries %q outside the grant:\n%s", absent, prompt)
		}
	}
	wantAgentModeContract(t, prompt)
	checkGolden(t, f, id, result, err)
}

func TestPromptCarriesClassifyContract(t *testing.T) {
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	f.cfg.Decider = fakeDecider{}
	id := "classify-prompt"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	prompt := sent(t, f)[0].SystemPrompt
	for _, want := range []string{"Classification:", "classify({state, questions})", "agent.complete("} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("system prompt lacks %q:\n%s", want, prompt)
		}
	}
	wantAgentModeContract(t, prompt)
	checkGolden(t, f, id, result, err)
}

// kinds lists the session journal's event kinds in order.
func kinds(t *testing.T, f *fixture, id string) string {
	t.Helper()
	var out []string
	for _, r := range f.records(t, id) {
		for _, ev := range r.Events {
			out = append(out, ev.Kind)
		}
	}
	return strings.Join(out, ",")
}

// TestWallTimeRejectsLateModelResponse covers successful responses that
// commit after the wall-time deadline: they are journaled as they arrived,
// then the execution times out without classifying them.
func TestWallTimeRejectsLateModelResponse(t *testing.T) {
	codeCall := calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":"return 1"}`)})
	wantKinds := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindFailed}, ",")
	check := func(t *testing.T, f *fixture, id string, err error) {
		t.Helper()
		wantCode(t, err, harness.CodeTimeout)
		if got := kinds(t, f, id); got != wantKinds {
			t.Fatalf("journal = %s, want %s", got, wantKinds)
		}
		c := decode[inproc.ModelCommitted](t, f.events(t, id, kindCommitted)[0])
		if c.Status != "ok" || len(c.Content) != 1 || c.Content[0].Name != "codemode" {
			t.Fatalf("committed = %+v, want the successful response as delivered", c)
		}
	}

	t.Run("success_at_deadline", func(t *testing.T) {
		// The call observes the deadline through its context, so the clock
		// is the time package's; the synctest bubble's fake clock passes the
		// deadline only once the call is blocked on it.
		synctest.Test(t, func(t *testing.T) {
			late := codeCall
			late.untilDeadline = true
			f := newFixture(newCompleter(late))
			f.cfg.Clock = time.Now
			id := "late-success"
			_, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxWallTime: 50 * time.Millisecond}))
			check(t, f, id, err)
		})
	})

	t.Run("slow_accounting", func(t *testing.T) {
		f := newFixture(newCompleter(codeCall))
		f.cfg.Accounting = hookedAccounting{Accounting: f.cfg.Accounting, onCompletion: func() { f.clock.Advance(2 * time.Hour) }}
		id := "slow-accounting"
		result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxWallTime: time.Hour}))
		check(t, f, id, err)
		checkGolden(t, f, id, result, err)
	})
}

// TestModelAdmissionReservesOutputAllowance checks that a model call
// reserves its output cap on top of the request estimate, so a quota that
// fits the request but not its possible output refuses the call.
func TestModelAdmissionReservesOutputAllowance(t *testing.T) {
	const small, large = 100, 5000
	id := "output-reservation"
	req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1})
	run := func(t *testing.T, maxResponseTokens int, tree *budget.Tree) (*fixture, error) {
		t.Helper()
		f := newFixture(newCompleter(text("prose"), text("more prose")))
		f.cfg.MaxResponseTokens = maxResponseTokens
		f.cfg.Budget = tree
		_, err := runToEnd(t, f, req)
		return f, err
	}
	reservation := func(t *testing.T, f *fixture) int64 {
		t.Helper()
		return decode[inproc.ModelRequested](t, f.events(t, id, kindRequested)[0]).Reservation
	}

	probeSmall, _ := run(t, small, budget.NewTree(budget.Limits{}))
	probeLarge, _ := run(t, large, budget.NewTree(budget.Limits{}))
	// The two requests differ only in max_tokens, so their estimates differ
	// by at most the digits of the cap.
	if d := reservation(t, probeLarge) - reservation(t, probeSmall); d < large-small || d > large-small+4 {
		t.Fatalf("reservations %d and %d differ by %d, want the output caps' difference %d", reservation(t, probeSmall), reservation(t, probeLarge), d, large-small)
	}

	// The quota fits the request estimate plus the small cap only.
	quota := reservation(t, probeSmall)
	f, err := run(t, large, budget.NewTree(budget.Limits{TokenQuota: quota}))
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(f.completer.Requests()); n != 0 {
		t.Fatalf("model requests = %d, want 0 after refused admission", n)
	}
	f, _ = run(t, small, budget.NewTree(budget.Limits{TokenQuota: quota}))
	if n := len(f.completer.Requests()); n == 0 {
		t.Fatal("a call whose estimate and output cap fit the quota was refused")
	}
}

// wantAgentModeContract asserts the prompt states AgentMode script semantics
// and none of the codemode tool's options, printing or cancellation promises.
func wantAgentModeContract(t *testing.T, prompt string) {
	t.Helper()
	for _, absent := range []string{"@options", "timeout_ms", "max_output_tokens", "adds value like text()", "Calls still running when the script ends are cancelled."} {
		if strings.Contains(prompt, absent) {
			t.Errorf("system prompt carries the ToolMode promise %q:\n%s", absent, prompt)
		}
	}
	for _, want := range []string{"It is not printed; you see it in the next turn.", "Effectful calls still pending when the script ends are awaited and fail the script; read-only calls still pending are cancelled."} {
		if !strings.Contains(prompt, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, prompt)
		}
	}
}

func TestPromptCarriesAgentModeContract(t *testing.T) {
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	_, err := runToEnd(t, f, request("agent-mode-prompt", harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	wantAgentModeContract(t, sent(t, f)[0].SystemPrompt)
}

// commitClockJournal advances the clock while it appends agent.model.committed,
// so the commitment itself crosses the wall-time deadline.
type commitClockJournal struct {
	journal.Journal
	clock *stepClock
}

func (j commitClockJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	for _, e := range events {
		if e.Kind == kindCommitted {
			j.clock.Advance(2 * time.Hour)
		}
	}
	return j.Journal.Append(ctx, stream, expected, events)
}

// TestWallTimeDecidedAfterCommit covers commits near the wall-time deadline.
// The commit time is stamped when the call and its accounting finish, so a
// clock that crosses the deadline only inside Journal.Append does not time
// the call out, while a commit stamped late does, on resume as well.
func TestWallTimeDecidedAfterCommit(t *testing.T) {
	codeCall := calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":"return 1"}`)})
	wantKinds := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindFailed}, ",")
	req := func(id string) harness.Request {
		return request(id, harness.Limits{MaxTurns: 5, MaxWallTime: time.Hour})
	}

	t.Run("deadline_during_commit", func(t *testing.T) {
		f := newFixture(newCompleter(codeCall))
		f.cfg.Journal = commitClockJournal{Journal: f.journal, clock: f.clock}
		id := "deadline-during-commit"
		result, err := runToEnd(t, f, req(id))
		// The call is classified and its script started; the script then
		// starts past the deadline, times out, and the next turn fails.
		wantCode(t, err, harness.CodeTimeout)
		classified := strings.Join([]string{kindCreated, kindRequested, kindCommitted, kindCodeStarted, kindTurn, kindFailed}, ",")
		if got := kinds(t, f, id); got != classified {
			t.Fatalf("journal = %s, want %s", got, classified)
		}
		checkGolden(t, f, id, result, err)
	})

	t.Run("resume_late_commit", func(t *testing.T) {
		id := "resume-late-commit"
		live := newFixture(newCompleter(codeCall))
		live.cfg.Accounting = hookedAccounting{Accounting: live.cfg.Accounting, onCompletion: func() { live.clock.Advance(2 * time.Hour) }}
		_, _ = runToEnd(t, live, req(id))

		// The resumed clock reads before the deadline, so only the
		// journaled commit time can decide the timeout.
		resumed := newFixture(newCompleter())
		copySession(t, live.journal, resumed.journal, id, kindCommitted)
		e, err := resumed.harness(t).Resume(context.Background(), id)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		result, err := wait(t, e)
		wantCode(t, err, harness.CodeTimeout)
		if got := kinds(t, resumed, id); got != wantKinds {
			t.Fatalf("journal = %s, want %s", got, wantKinds)
		}
		checkGolden(t, resumed, id, result, err)
	})
}

func TestNewRejectsTreeOutputAllowance(t *testing.T) {
	f := newFixture(newCompleter())
	f.cfg.Budget = budget.NewTree(budget.Limits{OutputAllowance: 100})
	if _, err := inproc.New(f.cfg); err == nil {
		t.Fatal("New accepted a budget tree that reserves output itself")
	}
}

// negativeEstimate reports a malformed negative completion estimate once
// armed and estimates normally before, so New accepts it and the session
// must refuse the estimate.
type negativeEstimate struct {
	budget.Accounting
	armed *atomic.Bool
}

func (a negativeEstimate) EstimateCompletion(p core.CompleteParams) (int64, error) {
	if !a.armed.Load() {
		return a.Accounting.EstimateCompletion(p)
	}
	return -100, nil
}

func TestNegativeEstimateRefusedBeforeModelCall(t *testing.T) {
	f := newFixture(newCompleter(text("prose")))
	armed := &atomic.Bool{}
	f.cfg.Accounting = negativeEstimate{Accounting: f.cfg.Accounting, armed: armed}
	f.cfg.MaxResponseTokens = 100
	f.cfg.Budget = budget.NewTree(budget.Limits{TokenQuota: 1})
	h := f.harness(t)
	armed.Store(true)
	e, err := h.Start(context.Background(), request("negative-estimate", harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeBudgetExceeded)
	if n := len(f.completer.Requests()); n != 0 {
		t.Fatalf("model requests = %d, want 0 after a negative estimate", n)
	}
}

// TestWallTimeDecidedByCommittedEvent checks that the timeout decision for a
// committed model call depends only on its journaled commit: a live run and a
// resume of the same prefix through agent.model.committed decide the same
// next step, whatever the resuming clock reads. Steps after a classified
// call (the script and later turns) run on the clock of whoever runs them,
// so outcomes are compared only when the commit itself decided the outcome.
func TestWallTimeDecidedByCommittedEvent(t *testing.T) {
	codeCall := calls("tool_use", &core.ToolCallBlock{ID: "call_1", Name: "codemode", Input: json.RawMessage(`{"code":"return 1"}`)})
	providerError := reply{err: errors.New("upstream 500"), resp: core.CompleteResponse{Usage: core.Usage{InputTokens: 10, OutputTokens: 3}}}
	cases := []struct {
		name  string
		reply reply
		setup func(f *fixture)
		// next is the event kind journaled after agent.model.committed.
		next string
	}{
		// Committed well before the deadline: classified, however late the
		// resume runs.
		{name: "predeadline_commit", reply: codeCall, setup: func(*fixture) {}, next: kindCodeStarted},
		// The clock crosses the deadline only inside Journal.Append, which
		// is not part of the call.
		{name: "deadline_during_append", reply: codeCall, setup: func(f *fixture) {
			f.cfg.Journal = commitClockJournal{Journal: f.journal, clock: f.clock}
		}, next: kindCodeStarted},
		// A failed call whose accounting finishes past the deadline times out.
		{name: "provider_error_late_accounting", reply: providerError, setup: func(f *fixture) {
			f.cfg.Accounting = hookedAccounting{Accounting: f.cfg.Accounting, onCompletion: func() { f.clock.Advance(2 * time.Hour) }}
		}, next: kindFailed},
	}
	nextAfterCommit := func(t *testing.T, f *fixture, id string) string {
		t.Helper()
		ks := strings.Split(kinds(t, f, id), ",")
		for i, k := range ks {
			if k == kindCommitted && i+1 < len(ks) {
				return ks[i+1]
			}
		}
		return ""
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := "committed-deadline"
			req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1, MaxWallTime: time.Hour})
			live := newFixture(newCompleter(tc.reply))
			tc.setup(live)
			_, liveErr := runToEnd(t, live, req)
			if got := nextAfterCommit(t, live, id); got != tc.next {
				t.Fatalf("live run journaled %q after the commit, want %q", got, tc.next)
			}
			if tc.next == kindFailed {
				wantCode(t, liveErr, harness.CodeTimeout)
			}

			for _, skew := range []time.Duration{0, 2 * time.Hour} {
				resumed := newFixture(newCompleter())
				resumed.clock.Advance(skew)
				copySession(t, live.journal, resumed.journal, id, kindCommitted)
				e, err := resumed.harness(t).Resume(context.Background(), id)
				if err != nil {
					t.Fatalf("Resume: %v", err)
				}
				_, resumedErr := wait(t, e)
				if got := nextAfterCommit(t, resumed, id); got != tc.next {
					t.Fatalf("resume with clock skew %v journaled %q after the commit, want %q", skew, got, tc.next)
				}
				if tc.next != kindFailed {
					continue
				}
				var liveAE, resumedAE *harness.ExecutionError
				if !errors.As(liveErr, &liveAE) || !errors.As(resumedErr, &resumedAE) || *liveAE != *resumedAE {
					t.Fatalf("resume with clock skew %v ended %v, want the live outcome %v", skew, resumedErr, liveErr)
				}
			}
		})
	}
}
