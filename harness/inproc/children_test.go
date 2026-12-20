package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/journal"
)

// Ways live dispatch could fail, each covered below:
//   - a child that does not run on the parent's harness, journal and budget
//     tree, or does not record its parent;
//   - result() delivering something other than the child's committed
//     envelope, or a failed child resolving instead of rejecting;
//   - a child granted a tool its parent cannot delegate (unknown, not
//     granted to the parent, or refused by policy), or a refusal that
//     tells those cases apart or still creates a child;
//   - a child able to call or discover a tool outside its grant;
//   - spawns past the tree's caps admitted, or agents.* offered at max depth;
//   - a grandchild drawing tools from its grandparent rather than its parent;
//   - cancel() returning before the child is terminal.

// listingJournal is a Memory journal that remembers every stream appended
// to, so a golden can hold the whole tree.
type listingJournal struct {
	*journal.Memory
	mu      sync.Mutex
	streams []string
}

func (j *listingJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	r, err := j.Memory.Append(ctx, stream, expected, events)
	if err == nil {
		j.mu.Lock()
		if !slices.Contains(j.streams, stream) {
			j.streams = append(j.streams, stream)
		}
		j.mu.Unlock()
	}
	return r, err
}

func (j *listingJournal) names() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := slices.Clone(j.streams)
	slices.Sort(out)
	return out
}

// routedCompleter answers each execution from its own reply queue, chosen
// by the route token (e.g. "#A#") its task contains, and records each
// route's requests in order. Executions run concurrently, so only the
// order within a route is deterministic.
type routedCompleter struct {
	mu       sync.Mutex
	routes   map[string][]reply
	requests map[string][]json.RawMessage
	started  map[string]chan struct{}
}

func newRoutedCompleter(routes map[string][]reply) *routedCompleter {
	c := &routedCompleter{routes: routes, requests: map[string][]json.RawMessage{}, started: map[string]chan struct{}{}}
	for k := range routes {
		c.started[k] = make(chan struct{}, 64)
	}
	return c
}

func (c *routedCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	data, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	first, err := json.Marshal(p.Messages[0])
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	route := ""
	for k := range c.routes {
		if strings.Contains(string(first), k) {
			route = k
		}
	}
	c.requests[route] = append(c.requests[route], data)
	if route == "" || len(c.routes[route]) == 0 {
		c.mu.Unlock()
		return nil, fmt.Errorf("no scripted reply for route %q", route)
	}
	r := c.routes[route][0]
	c.routes[route] = c.routes[route][1:]
	started := c.started[route]
	c.mu.Unlock()
	started <- struct{}{}
	if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return core.NewStreamIter(nil, r.resp, r.err), nil
}

func (c *routedCompleter) Requests() map[string][]json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string][]json.RawMessage, len(c.requests))
	for k, v := range c.requests {
		out[k] = slices.Clone(v)
	}
	return out
}

func (c *routedCompleter) waitStarted(t *testing.T, route string) {
	t.Helper()
	select {
	case <-c.started[route]:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for a model call on route %s", route)
	}
}

// treeFixture is a harness with children enabled, on a listing journal.
// Its clock is fixed: executions append concurrently, so a stepping clock
// would stamp records in a different order on every run.
type treeFixture struct {
	cfg       inproc.Config
	completer *routedCompleter
	journal   *listingJournal
}

func newTreeFixture(routes map[string][]reply) *treeFixture {
	c := newRoutedCompleter(routes)
	j := &listingJournal{Memory: journal.NewMemory()}
	return &treeFixture{completer: c, journal: j, cfg: inproc.Config{
		Completer:  c,
		Model:      "test-model",
		Journal:    j,
		Accounting: budget.ConservativeOpenAI{FixedOverhead: 1},
		Clock:      func() time.Time { return fixedTime },
		Seed:       func() [16]byte { return [16]byte{1} },
		Children:   &inproc.ChildConfig{},
	}}
}

func (f *treeFixture) harness(t *testing.T) *inproc.Harness {
	t.Helper()
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// run starts req and waits for its outcome.
func (f *treeFixture) run(t *testing.T, h *inproc.Harness, req harness.Request) (harness.Result, error) {
	t.Helper()
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return wait(t, e)
}

func (f *treeFixture) childStreams() []string {
	var out []string
	for _, s := range f.journal.names() {
		if strings.HasPrefix(s, "c-") {
			out = append(out, s)
		}
	}
	return out
}

var fixedTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// treeGolden is the verifiable artifact of an execution tree: every model
// request by route, the root's outcome, and every stream.
type treeGolden struct {
	Requests map[string][]json.RawMessage `json:"requests"`
	Result   *harness.Result              `json:"result,omitempty"`
	Error    *harness.ExecutionError      `json:"error,omitempty"`
	Streams  map[string][]journal.Record  `json:"streams"`
}

func (f *treeFixture) checkGolden(t *testing.T, result harness.Result, err error) {
	t.Helper()
	g := treeGolden{Requests: f.completer.Requests(), Streams: map[string][]journal.Record{}}
	var ae *harness.ExecutionError
	switch {
	case errors.As(err, &ae):
		g.Error = ae
	case err != nil:
		t.Fatalf("Wait: %v", err)
	default:
		g.Result = &result
	}
	for _, s := range f.journal.names() {
		recs, rErr := f.journal.Range(context.Background(), s, 0, 0)
		if rErr != nil {
			t.Fatal(rErr)
		}
		g.Streams[s] = recs
	}
	got, mErr := json.MarshalIndent(g, "", "  ")
	if mErr != nil {
		t.Fatal(mErr)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "session", t.Name()+".golden.json")
	if *update {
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
		t.Fatalf("tree differs from %s (run with -update to accept):\n%s", path, got)
	}
}

func rootRequest(id, task string, grant harness.ToolGrant) harness.Request {
	return harness.Request{ExecutionID: id, Task: task, Tools: grant, Limits: harness.Limits{MaxTurns: 5}}
}

// gateTool blocks until its channel is closed, then returns "ok".
func gateTool(name string, gate <-chan struct{}) funcTool {
	return funcTool{name: name, description: "Waits for the test.", fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
		select {
		case <-gate:
			return `"ok"`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
}

// actionTool runs fn and returns "ok".
func actionTool(name string, fn func()) funcTool {
	return funcTool{name: name, description: "Acts for the test.", fn: func(context.Context, json.RawMessage) (string, error) {
		fn()
		return `"ok"`, nil
	}}
}

func TestDispatchFanOut(t *testing.T) {
	replyA, holdA := held(script("a1", `return agent.complete({summary: (await tools.search({q: "a"})).hits[0]})`))
	replyB, holdB := held(script("b1", `return agent.complete({summary: "b"})`))
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const ha = await agents.spawn({task: "#A# find service a", tools: ["search"], output: {schema: {type: "object", properties: {summary: {type: "string"}}, required: ["summary"]}}});
const hb = await agents.spawn({task: "#B# find service b", context: {hint: "b"}});
const [a, b] = await Promise.all([ha.result(), hb.result()]);
return agent.complete({summary: [a.output.summary, b.output.summary, a.metadata.parentExecutionId, b.metadata.turns].join(",")});`)},
		"#A#": {replyA},
		"#B#": {replyB},
	})
	f.cfg.Catalog = newCatalog(t, searchTool())
	tree := budget.NewTree(budget.Limits{MaxDepth: 2})
	f.cfg.Budget = tree
	h := f.harness(t)
	e, err := h.Start(context.Background(), rootRequest("fanout", "#P# fan out", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatal(err)
	}
	// Both children run at once; release them one at a time, each after
	// the parent has journaled the previous delivery, so the parent's
	// code stream is deterministic.
	childA, childB := harness.ChildExecutionID("fanout/t1#1"), harness.ChildExecutionID("fanout/t1#2")
	f.completer.waitStarted(t, "#A#")
	f.completer.waitStarted(t, "#B#")
	close(holdA)
	f.waitSettled(t, "fanout/t1", 3)
	close(holdB)
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"svc-a,b,fanout,1"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	if got := f.childStreams(); !slices.Contains(got, childA+"/session") || !slices.Contains(got, childB+"/session") {
		t.Fatalf("child streams = %q", got)
	}
	if _, calls := tree.Total(); calls != 3 {
		t.Fatalf("tree calls = %d, want 3 (parent and two children)", calls)
	}
	f.checkGolden(t, result, err)
}

// waitSettled polls the code stream of codeExecID until op ordinal has a
// settled event.
func (f *treeFixture) waitSettled(t *testing.T, codeExecID string, ordinal int) {
	t.Helper()
	f.waitOp(t, codeExecID, ordinal, "code.op.settled.v1")
}

// waitOp polls the code stream of codeExecID until op ordinal has an event
// of kind.
func (f *treeFixture) waitOp(t *testing.T, codeExecID string, ordinal int, kind string) {
	t.Helper()
	op := fmt.Sprintf("%s#%d", codeExecID, ordinal)
	deadline := time.Now().Add(10 * time.Second)
	for {
		recs, err := f.journal.Range(context.Background(), codeExecID+"/code", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			for _, e := range r.Events {
				if e.Kind == kind && e.OperationID == op {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("op %s has no %s event", op, kind)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSpawnHandleCancel(t *testing.T) {
	replyA, _ := held(script("a1", `return agent.complete(1)`)) // never released
	ready := make(chan struct{})
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const h = await agents.spawn({task: "#A# wait forever"});
await tools.ready({});
await h.cancel("enough");
try { await h.result(); return agent.complete({summary: "resolved"}); }
catch (e) { return agent.complete({summary: [e.code, e.childCode, e.childId === h.id, e.message].join(" ")}); }`)},
		"#A#": {replyA},
	})
	f.cfg.Catalog = newCatalog(t, gateTool("ready", ready))
	h := f.harness(t)
	e, err := h.Start(context.Background(), rootRequest("cancel-child", "#P# cancel a child", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatal(err)
	}
	f.completer.waitStarted(t, "#A#")
	close(ready)
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"CHILD_CANCELLED EXECUTION_CANCELLED true enough"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	f.checkGolden(t, result, err)
}

func TestChildFailureRejects(t *testing.T) {
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
try { await agents.dispatch({task: "#A# observe only", limits: {maxTurns: 1}}); return agent.complete({summary: "resolved"}); }
catch (e) { return agent.complete({summary: [e.code, e.childCode].join(" ")}); }`)},
		"#A#": {script("a1", `return 1`)},
	})
	result, err := f.run(t, f.harness(t), rootRequest("child-fails", "#P# child fails", harness.ToolGrant{}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"CHILD_FAILED TURNS_EXCEEDED"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	f.checkGolden(t, result, err)
}

func TestChildToolNotDelegable(t *testing.T) {
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const tries = [["nope"], ["secret"], ["guarded"], "everything"];
const out = [];
for (const tools of tries) {
  try { await agents.spawn({task: "#A# never runs", tools}); out.push("spawned"); }
  catch (e) { out.push(e.code + ": " + e.message); }
}
return agent.complete({summary: out.join(" | ")});`)},
	})
	noop := func() {}
	f.cfg.Catalog = newCatalog(t, actionTool("search", noop), actionTool("secret", noop), actionTool("guarded", noop))
	f.cfg.Children.Delegable = func(t core.Tool) bool { return t.Name() != "guarded" }
	result, err := f.run(t, f.harness(t), rootRequest("not-delegable", "#P# delegate", harness.ToolGrant{Names: []string{"search", "guarded"}}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	var out struct{ Summary string }
	if err := json.Unmarshal(result.Output, &out); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(out.Summary, " | ")
	if len(parts) != 4 || parts[3] != "INVALID_DISPATCH_REQUEST: tools must be an array of tool names or \"all\"" {
		t.Fatalf("outcomes = %q", parts)
	}
	for _, p := range parts[:3] {
		if p != "TOOL_NOT_DELEGABLE: a requested tool cannot be delegated" {
			t.Fatalf("outcomes = %q, want identical TOOL_NOT_DELEGABLE refusals", parts)
		}
	}
	if got := f.childStreams(); len(got) != 0 {
		t.Fatalf("refused spawns created streams %q", got)
	}
	f.checkGolden(t, result, err)
}

func TestChildToolsAttenuated(t *testing.T) {
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `return agent.complete((await agents.dispatch({task: "#A# probe", tools: ["search"]})).output)`)},
		"#A#": {script("a1", `
const found = await searchTools("other search", {kind: "tool", limit: 20});
let call;
try { await tools.other({}); call = "called"; } catch (e) { call = e.name; }
return agent.complete({summary: JSON.stringify([typeof tools.other, found.map((m) => m.id), call])});`)},
	})
	noop := func() {}
	f.cfg.Catalog = newCatalog(t, actionTool("search", noop), actionTool("other", noop))
	result, err := f.run(t, f.harness(t), rootRequest("attenuated", "#P# attenuate", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"[\"undefined\",[\"search\"],\"TypeError\"]"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
}

func TestTreeLimitsDenied(t *testing.T) {
	replyA, holdA := held(script("a1", `return agent.complete({summary: typeof agents})`))
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const a = await agents.spawn({task: "#A# at max depth"});
let refused;
try { await agents.spawn({task: "#B# over the cap"}); refused = "spawned"; } catch (e) { refused = e.code; }
await tools.release({});
return agent.complete({summary: refused + " " + (await a.result()).output.summary});`)},
		"#A#": {replyA},
	})
	var once sync.Once
	f.cfg.Catalog = newCatalog(t, actionTool("release", func() { once.Do(func() { close(holdA) }) }))
	f.cfg.Budget = budget.NewTree(budget.Limits{MaxDepth: 1, MaxActiveChildrenPerParent: 1})
	result, err := f.run(t, f.harness(t), rootRequest("tree-limits", "#P# limits", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"TOO_MANY_CHILDREN undefined"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	f.checkGolden(t, result, err)
}

func TestGrandchild(t *testing.T) {
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `return agent.complete((await agents.dispatch({task: "#A# delegate further", tools: ["search"]})).output)`)},
		"#A#": {script("a1", `
let refused;
try { await agents.spawn({task: "#X# never runs", tools: ["other"]}); refused = "spawned"; } catch (e) { refused = e.code; }
const r = await agents.dispatch({task: "#G# search", tools: ["search"]});
return agent.complete({summary: refused + " " + r.output.summary});`)},
		"#G#": {script("g1", `return agent.complete({summary: (await tools.search({q: "g"})).hits[0]})`)},
	})
	f.cfg.Catalog = newCatalog(t, searchTool(), actionTool("other", func() {}))
	result, err := f.run(t, f.harness(t), rootRequest("grandchild", "#P# recurse", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"summary":"TOOL_NOT_DELEGABLE svc-g"}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	grandchild := harness.ChildExecutionID(harness.ChildExecutionID("grandchild/t1#1") + "/t1#2")
	if !slices.Contains(f.childStreams(), grandchild+"/session") {
		t.Fatalf("no grandchild stream %s in %q", grandchild, f.childStreams())
	}
	f.checkGolden(t, result, err)
}

// Ways structured concurrency could fail, each covered below:
//   - a script that ends without observing a child succeeding, completing
//     the parent, or leaving the child running;
//   - a parent Cancel leaving a child or grandchild running;
//   - a Cancel without a live owner deadlocking when it reaches children on
//     the same harness, or leaving them running.

func TestChildrenPendingAtScriptEnd(t *testing.T) {
	replyA, _ := held(script("a1", `return agent.complete(1)`)) // never released
	ready := make(chan struct{})
	f := newTreeFixture(map[string][]reply{
		"#P#": {
			script("p1", `await agents.spawn({task: "#A# forgotten"}); await tools.ready({}); return agent.complete({summary: "too early"});`),
			script("p2", `return agent.complete({summary: "after"})`),
		},
		"#A#": {replyA},
	})
	f.cfg.Catalog = newCatalog(t, gateTool("ready", ready))
	h := f.harness(t)
	e, err := h.Start(context.Background(), rootRequest("pending", "#P# forget a child", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatal(err)
	}
	f.completer.waitStarted(t, "#A#")
	close(ready)
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"summary":"after"}` {
		t.Fatalf("output = %s", result.Output)
	}
	child := harness.ChildExecutionID("pending/t1#1")
	st, err := h.Status(context.Background(), child)
	if err != nil || st.State != harness.StateCancelled {
		t.Fatalf("child status = %+v, %v; want CANCELLED", st, err)
	}
	f.checkGolden(t, result, err)
}

// childStates returns the state of every child execution in the journal.
func (f *treeFixture) childStates(t *testing.T, h *inproc.Harness) map[string]harness.State {
	t.Helper()
	out := map[string]harness.State{}
	for _, s := range f.childStreams() {
		id, ok := strings.CutSuffix(s, "/session")
		if !ok {
			continue
		}
		st, err := h.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status(%s): %v", id, err)
		}
		out[id] = st.State
	}
	return out
}

// waitCascadeBlocked waits until the grandchild is in its model call and
// the parent and child are each waiting in result().
func (f *treeFixture) waitCascadeBlocked(t *testing.T, root string) {
	t.Helper()
	f.completer.waitStarted(t, "#G#")
	f.waitOp(t, root+"/t1", 2, "code.op.started.v1")
	f.waitOp(t, harness.ChildExecutionID(root+"/t1#1")+"/t1", 2, "code.op.started.v1")
}

// cascadeRoutes is a parent whose child spawns a grandchild that blocks in
// its model call; the parent awaits the child.
func cascadeRoutes() (map[string][]reply, chan struct{}) {
	replyG, holdG := held(script("g1", `return agent.complete(1)`))
	return map[string][]reply{
		"#P#": {script("p1", `return agent.complete((await agents.dispatch({task: "#A# delegate"})).output)`)},
		"#A#": {script("a1", `return agent.complete((await agents.dispatch({task: "#G# block"})).output)`)},
		"#G#": {replyG},
	}, holdG
}

func TestCancelCascades(t *testing.T) {
	routes, holdG := cascadeRoutes()
	defer close(holdG)
	f := newTreeFixture(routes)
	h := f.harness(t)
	e, err := h.Start(context.Background(), rootRequest("cascade", "#P# cascade", harness.ToolGrant{}))
	if err != nil {
		t.Fatal(err)
	}
	f.waitCascadeBlocked(t, "cascade")
	if err := h.Cancel(context.Background(), "cascade", "stop everything"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	for id, st := range f.childStates(t, h) {
		if st != harness.StateCancelled {
			t.Errorf("%s = %s, want CANCELLED", id, st)
		}
	}
	if n := len(f.childStates(t, h)); n != 2 {
		t.Fatalf("children = %d, want 2", n)
	}
	f.checkGolden(t, result, err)
}

func TestCancelStoredCascades(t *testing.T) {
	routes, holdG := cascadeRoutes()
	defer close(holdG)
	f := newTreeFixture(routes)
	h := f.harness(t)
	if _, err := h.Start(context.Background(), rootRequest("cascade-stored", "#P# cascade", harness.ToolGrant{})); err != nil {
		t.Fatal(err)
	}
	f.waitCascadeBlocked(t, "cascade-stored")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2 := f.harness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h2.Cancel(ctx, "cascade-stored", "stop everything"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	st, err := h2.Status(ctx, "cascade-stored")
	if err != nil || st.State != harness.StateCancelled {
		t.Fatalf("parent = %+v, %v; want CANCELLED", st, err)
	}
	states := f.childStates(t, h2)
	if len(states) != 2 {
		t.Fatalf("children = %v, want 2", states)
	}
	for id, s := range states {
		if s != harness.StateCancelled {
			t.Errorf("%s = %s, want CANCELLED", id, s)
		}
	}
	f.checkGolden(t, harness.Result{}, st.Err)
}

// lostChildFixture runs a parent until its child is created and the
// parent waits on it, closes the harness, and drops the child's streams, as
// a child harness that broke the child-harness rules would.
func lostChildFixture(t *testing.T, id string) *treeFixture {
	t.Helper()
	replyA, _ := held(script("a1", `return agent.complete(1)`)) // never released
	ready := make(chan struct{})
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const a = await agents.spawn({task: "#A# soon lost"});
try { await tools.ready({}); } catch {}
try { await a.result(); } catch (e) { text(e.code); }
return agent.complete({summary: "unreachable"});`)},
		"#A#": {replyA},
	})
	f.cfg.Catalog = newCatalog(t, gateTool("ready", ready))
	h := f.harness(t)
	if _, err := h.Start(context.Background(), rootRequest(id, "#P# lose a child", harness.ToolGrant{All: true})); err != nil {
		t.Fatal(err)
	}
	f.completer.waitStarted(t, "#A#")
	f.waitOp(t, id+"/t1", 2, "code.op.started.v1")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	kept := &listingJournal{Memory: journal.NewMemory()}
	for _, s := range f.journal.names() {
		if strings.HasPrefix(s, "c-") {
			continue
		}
		recs, err := f.journal.Range(context.Background(), s, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if _, err := kept.Append(context.Background(), s, r.Seq-1, r.Events); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.journal = kept
	f.cfg.Journal = kept
	return f
}

// A Cancel of a parent whose child was lost still ends CANCELLED, as every
// recorded cancel does, and reports the lost child's spawn as uncertain.
func TestCancelReportsLostChild(t *testing.T) {
	f := lostChildFixture(t, "lost-cancel")
	h := f.harness(t)
	if err := h.Cancel(context.Background(), "lost-cancel", "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	st, err := h.Status(context.Background(), "lost-cancel")
	if err != nil || st.State != harness.StateCancelled {
		t.Fatalf("Status = %+v, %v; want CANCELLED", st, err)
	}
	if !slices.ContainsFunc(st.UncertainOps, func(o harness.OpRef) bool {
		return o.ID == "lost-cancel/t1#1" && o.Kind == "agent.spawn"
	}) {
		t.Fatalf("uncertain = %+v, want the lost child's spawn", st.UncertainOps)
	}
}

// delegatingHarness runs children on another harness through calls that
// re-enter it, as a wrapper adding instrumentation would.
type delegatingHarness struct{ inner harness.Harness }

func (d delegatingHarness) Start(ctx context.Context, r harness.Request) (harness.Execution, error) {
	return d.inner.Start(ctx, r)
}
func (d delegatingHarness) Resume(ctx context.Context, id string) (harness.Execution, error) {
	return d.inner.Resume(ctx, id)
}
func (d delegatingHarness) Cancel(ctx context.Context, id, reason string) error {
	return d.inner.Cancel(ctx, id, reason)
}
func (d delegatingHarness) Status(ctx context.Context, id string) (harness.Status, error) {
	return d.inner.Status(ctx, id)
}

// A child harness that delegates back to the parent's harness is asked
// about a lost child while the tree is rebuilt; that must not deadlock.
func TestDelegatingChildHarnessLostChild(t *testing.T) {
	f := lostChildFixture(t, "lost-delegating")
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	// The child harness is set after New, so it can point at h itself.
	inproc.SetChildHarness(h, delegatingHarness{h})
	e, err := h.Resume(context.Background(), "lost-delegating")
	if err != nil {
		t.Fatal(err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeNeedsReconciliation)
}

// A parent resumed after its child's streams were lost (a child harness
// that broke the child-harness rules) does not respawn the child: it ends
// NEEDS_RECONCILIATION.
func TestLostChildNeedsReconciliation(t *testing.T) {
	f := lostChildFixture(t, "lost")
	h2 := f.harness(t)
	e, err := h2.Resume(context.Background(), "lost")
	if err != nil {
		t.Fatal(err)
	}
	result, err := wait(t, e)
	wantCode(t, err, harness.CodeNeedsReconciliation)
	st, sErr := h2.Status(context.Background(), "lost")
	if sErr != nil || st.State != harness.StateNeedsReconciliation {
		t.Fatalf("Status = %+v, %v; want NEEDS_RECONCILIATION", st, sErr)
	}
	if got := f.childStreams(); len(got) != 0 {
		t.Fatalf("the lost child was respawned: %q", got)
	}
	f.checkGolden(t, result, err)
}

// A spawn interrupted after its child was created reattaches that child
// on resume even if the host's delegation policy changed meanwhile: the
// child keeps the grant it was created with, and the retry neither fails
// nor creates another child.
func TestSpawnRetryReattachesAfterPolicyChange(t *testing.T) {
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `return agent.complete((await agents.dispatch({task: "#A# search", tools: ["search"]})).output)`)},
		"#A#": {script("a1", `return agent.complete({summary: (await tools.search({q: "a"})).hits[0]})`)},
	})
	f.cfg.Catalog = newCatalog(t, searchTool())
	// Crash right after the child's agent.created, before the spawn
	// settles: the next append to the parent's code stream fails.
	crashing := &crashAfterChild{listingJournal: f.journal}
	f.cfg.Journal = crashing
	h := f.harness(t)
	e, err := h.Start(context.Background(), rootRequest("policy", "#P# delegate", harness.ToolGrant{All: true}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wait(t, e); err == nil {
		t.Fatal("the parent finished despite the injected journal failure")
	}
	_ = h.Close()
	child := harness.ChildExecutionID("policy/t1#1")
	if len(f.childStreams()) == 0 {
		t.Fatal("the child was never created")
	}
	f.cfg.Journal = f.journal
	f.cfg.Children.Delegable = func(core.Tool) bool { return false }
	h2 := f.harness(t)
	e, err = h2.Resume(context.Background(), "policy")
	if err != nil {
		t.Fatal(err)
	}
	result, err := wait(t, e)
	if err != nil || string(result.Output) != `{"summary":"svc-a"}` {
		t.Fatalf("resumed = %s, %v; want the child's result", result.Output, err)
	}
	req, ok := (&store{mem: f.journal.Memory}).request(child)
	if !ok || !slices.Equal(req.Tools.Names, []string{"search"}) {
		t.Fatalf("child grant = %+v, want the original [search]", req.Tools)
	}
	sessions := 0
	for _, s := range f.childStreams() {
		if strings.HasSuffix(s, "/session") {
			sessions++
		}
	}
	if sessions != 1 {
		t.Fatalf("child sessions = %d, want 1", sessions)
	}
}

// crashAfterChild fails every append to the root's code streams once a
// child session exists, as a process stopping right after the child's
// creation would.
type crashAfterChild struct {
	*listingJournal
	mu      sync.Mutex
	crashed bool
}

func (j *crashAfterChild) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	j.mu.Lock()
	if !j.crashed && strings.HasPrefix(stream, "c-") && events[0].Kind == kindCreated {
		j.crashed = true
		j.mu.Unlock()
		return j.listingJournal.Append(ctx, stream, expected, events)
	}
	crashed := j.crashed
	j.mu.Unlock()
	if crashed {
		return journal.Record{}, errors.New("injected crash")
	}
	return j.listingJournal.Append(ctx, stream, expected, events)
}

// A parent whose children run on a foreign harness, with its own journal,
// restores their tree slots when it resumes: a child still running holds
// its slot, so a spawn over the cap is refused.
func TestForeignChildSlotsRestored(t *testing.T) {
	replyA, holdA := held(script("a1", `return agent.complete(1)`))
	defer close(holdA)
	ready := make(chan struct{})
	f := newTreeFixture(map[string][]reply{
		"#P#": {script("p1", `
const a = await agents.spawn({task: "#A# runs elsewhere"});
try { await tools.ready({}); } catch {}
let refused = "spawned";
try { await agents.spawn({task: "#B# over the cap"}); } catch (e) { refused = e.code; }
await a.cancel();
return agent.complete({summary: refused});`)},
		"#A#": {replyA},
	})
	foreignCfg := f.cfg
	foreignCfg.Journal = journal.NewMemory()
	foreignCfg.Children = nil
	foreign, err := inproc.New(foreignCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = foreign.Close() })
	f.cfg.Children = &inproc.ChildConfig{Harness: foreign}
	f.cfg.Catalog = newCatalog(t, gateTool("ready", ready))
	f.cfg.Budget = budget.NewTree(budget.Limits{MaxActiveChildrenPerParent: 1})
	h := f.harness(t)
	if _, err := h.Start(context.Background(), rootRequest("foreign", "#P# foreign child", harness.ToolGrant{All: true})); err != nil {
		t.Fatal(err)
	}
	f.completer.waitStarted(t, "#A#")
	f.waitOp(t, "foreign/t1", 2, "code.op.started.v1")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	// A fresh process: a new tree, the foreign harness still running A.
	f.cfg.Budget = budget.NewTree(budget.Limits{MaxActiveChildrenPerParent: 1})
	h2 := f.harness(t)
	e, err := h2.Resume(context.Background(), "foreign")
	if err != nil {
		t.Fatal(err)
	}
	result, err := wait(t, e)
	if err != nil || string(result.Output) != `{"summary":"TOO_MANY_CHILDREN"}` {
		t.Fatalf("resumed = %s, %v; want the over-cap spawn refused", result.Output, err)
	}
}
