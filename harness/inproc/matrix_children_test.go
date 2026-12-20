package inproc_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
)

// Children in the crash matrix. Executions in a tree run concurrently, but
// the matrix crashes at the k-th append across every stream, so the global
// append order must be the same on every run. A child's appends therefore
// wait until its parent is blocked waiting on it (a result() or cancel()
// binding is in Wait) and every earlier sibling in the scenario's
// childOrder has been delivered to the parent; a child absent from
// childOrder never proceeds until a Cancel reaches it. While a child runs,
// its parent appends nothing, so exactly one execution appends at a time.
// The appends that create or cancel a child are made by its parent and are
// never held.

// waitTracker is the child harness of a matrix run: the inproc harness,
// with every Wait made by a parent binding counted in waiting.
type waitTracker struct {
	p *matrixPath
	h *inproc.Harness
}

func (w *waitTracker) Start(ctx context.Context, req harness.Request) (harness.Execution, error) {
	e, err := w.h.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return trackedExecution{e, w.p}, nil
}

func (w *waitTracker) Resume(ctx context.Context, id string) (harness.Execution, error) {
	e, err := w.h.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return trackedExecution{e, w.p}, nil
}

// Cancel first waits until a child outside childOrder with a live owner is
// parked at the gate, so a Cancel always reaches it at the same point
// instead of racing its owner's first steps. A child in childOrder is
// driven by its script, and one already released (a Cancel reached it
// before) is past the gate; neither needs a wait.
func (w *waitTracker) Cancel(ctx context.Context, id, reason string) error {
	p := w.p
	err := p.store.await(ctx, func() bool {
		p.mu.Lock()
		parked := p.parked[id] > 0
		p.mu.Unlock()
		if parked || p.ordered(id) || p.childReleased(id) {
			return true
		}
		st, err := w.h.Status(ctx, id)
		return err != nil || st.State != harness.StateRunning
	})
	if err != nil {
		return err
	}
	return w.h.Cancel(ctx, id, reason)
}

func (w *waitTracker) Status(ctx context.Context, id string) (harness.Status, error) {
	return w.h.Status(ctx, id)
}

type trackedExecution struct {
	harness.Execution
	p *matrixPath
}

// Wait counts a wait made by a parent binding, whose context carries the
// binding's operation ID; watchers and reaping carry none. Several ops of
// one script waiting on the same child wake together when it ends, so a
// binding's wait returns only once every lower-ordinal op of its script on
// that child has an outcome, fixing the order their outcomes are journaled.
func (e trackedExecution) Wait(ctx context.Context) (harness.Result, error) {
	op := codeexec.OperationID(ctx)
	if op == "" {
		return e.Execution.Wait(ctx)
	}
	e.p.addWaiting(e.ID(), 1)
	res, err := e.Execution.Wait(ctx)
	e.p.addWaiting(e.ID(), -1)
	if aErr := e.p.store.await(ctx, func() bool { return e.p.store.lowerChildOpsSettled(op, e.ID()) }); aErr != nil {
		return harness.Result{}, aErr
	}
	return res, err
}

// lowerChildOpsSettled reports whether every op of opID's script with a
// lower ordinal that started on child has an outcome.
func (s *store) lowerChildOpsSettled(opID, child string) bool {
	i := strings.LastIndexByte(opID, '#')
	n := ordinalOf(journal.Event{OperationID: opID})
	open := map[int]bool{}
	for _, e := range s.events(opID[:i] + "/code") {
		switch e.Kind {
		case codeexec.KindOpStarted:
			var st struct {
				Args struct {
					ID string `json:"id"`
				} `json:"args"`
			}
			if json.Unmarshal(e.Payload, &st) == nil && st.Args.ID == child {
				open[ordinalOf(e)] = true
			}
		case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
			delete(open, ordinalOf(e))
		}
	}
	for o := range open {
		if o < n {
			return false
		}
	}
	return true
}

func (p *matrixPath) addWaiting(id string, n int) {
	p.mu.Lock()
	p.waiting[id] += n
	p.mu.Unlock()
	p.store.notify()
}

func (p *matrixPath) markCancelled(id string) {
	p.mu.Lock()
	p.cancelled[id] = true
	p.mu.Unlock()
	p.store.notify()
}

// notify wakes every await without an append.
func (s *store) notify() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

// routeOf returns the scenario route token task contains, or "".
func (p *matrixPath) routeOf(task string) string {
	for route := range p.sc.children {
		if strings.Contains(task, route) {
			return route
		}
	}
	return ""
}

// routeOfParams is the route of the execution a model call is for, read
// from its first message, which frames the task.
func (p *matrixPath) routeOfParams(params core.CompleteParams) string {
	if len(params.Messages) == 0 || len(params.Messages[0].Content) == 0 {
		return ""
	}
	tb, ok := params.Messages[0].Content[0].(*core.TextBlock)
	if !ok {
		return ""
	}
	return p.routeOf(tb.Text)
}

// gateChild holds an append to a child's streams until the child is
// released; see the comment at the top of this file.
func (p *matrixPath) gateChild(ctx context.Context, stream string, events []journal.Event) error {
	if !strings.HasPrefix(stream, "c-") {
		return nil
	}
	for _, e := range events {
		switch e.Kind {
		case kindCreated, kindCancelRequested, kindCancelled, codeexec.KindCodeCancelled:
			return nil
		}
	}
	id, _, _ := strings.Cut(stream, "/")
	if p.childReleased(id) {
		return nil
	}
	p.mu.Lock()
	p.parked[id]++
	p.mu.Unlock()
	p.store.notify()
	defer func() {
		p.mu.Lock()
		p.parked[id]--
		p.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	crashed := p.crashed
	go func() {
		select {
		case <-crashed:
			cancel()
		case <-ctx.Done():
		}
	}()
	if err := p.store.await(ctx, func() bool { return p.childReleased(id) }); err != nil {
		if p.isCrashed() {
			return journaltest.ErrCrashed
		}
		return err
	}
	return nil
}

// childReleased reports whether child id may append.
func (p *matrixPath) childReleased(id string) bool {
	p.mu.Lock()
	cancelled, waiting := p.cancelled[id], p.waiting[id]
	p.mu.Unlock()
	if cancelled || p.store.has(id+"/session", kindCancelRequested) {
		return true
	}
	if waiting == 0 {
		return false
	}
	req, ok := p.store.request(id)
	if !ok {
		return false
	}
	order := slices.Index(p.sc.childOrder, p.routeOf(req.Task))
	if order < 0 {
		return false
	}
	for _, sib := range p.store.children() {
		if sib == id {
			continue
		}
		sr, ok := p.store.request(sib)
		if !ok || sr.ParentExecutionID != req.ParentExecutionID {
			continue
		}
		if i := slices.Index(p.sc.childOrder, p.routeOf(sr.Task)); i >= 0 && i < order && !p.store.delivered(req.ParentExecutionID, sib) {
			return false
		}
	}
	return true
}

// ordered reports whether child id's route is in childOrder.
func (p *matrixPath) ordered(id string) bool {
	req, ok := p.store.request(id)
	return ok && slices.Contains(p.sc.childOrder, p.routeOf(req.Task))
}

// children lists every child execution in the store.
func (s *store) children() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, name := range s.streams {
		if id, ok := strings.CutSuffix(name, "/session"); ok && strings.HasPrefix(id, "c-") {
			out = append(out, id)
		}
	}
	return out
}

// executions lists the root and every child in the store.
func (s *store) executions() []string {
	return append([]string{matrixID}, s.children()...)
}

func (s *store) has(stream, kind string) bool {
	return slices.ContainsFunc(s.events(stream), func(e journal.Event) bool { return e.Kind == kind })
}

// request returns the request execution id was created with.
func (s *store) request(id string) (harness.Request, bool) {
	events := s.events(id + "/session")
	if len(events) == 0 || events[0].Kind != kindCreated {
		return harness.Request{}, false
	}
	var created inproc.SessionCreated
	var req harness.Request
	if json.Unmarshal(events[0].Payload, &created) != nil || json.Unmarshal(created.Request, &req) != nil {
		return harness.Request{}, false
	}
	return req, true
}

// delivered reports whether parent's scripts have been delivered child's
// outcome by a result() or cancel() op.
func (s *store) delivered(parent, child string) bool {
	for _, name := range s.codeStreams() {
		if !strings.HasPrefix(name, parent+"/") {
			continue
		}
		ops := map[string]bool{}
		for _, e := range s.events(name) {
			switch e.Kind {
			case codeexec.KindOpStarted:
				var st struct {
					Kind string `json:"kind"`
					Args struct {
						ID string `json:"id"`
					} `json:"args"`
				}
				if json.Unmarshal(e.Payload, &st) == nil && (st.Kind == codeexec.KindAgentResult || st.Kind == codeexec.KindAgentCancel) && st.Args.ID == child {
					ops[e.OperationID] = true
				}
			case codeexec.KindOpSettled:
				if ops[e.OperationID] {
					return true
				}
			}
		}
	}
	return false
}

// checkChildren asserts the tree invariants on a path whose root is
// terminal: every child stream belongs to a spawn op that started, and
// every child is terminal.
func (p *matrixPath) checkChildren(name string) {
	t := p.t
	spawned := map[string]bool{}
	for _, stream := range p.store.codeStreams() {
		for _, e := range p.store.events(stream) {
			if e.Kind == codeexec.KindOpStarted && decode[codeexec.OpStarted](t, e).Kind == codeexec.KindAgentSpawn {
				spawned[harness.ChildExecutionID(e.OperationID)] = true
			}
		}
	}
	reader := newStatusReader(t, p)
	for _, id := range p.store.children() {
		if !spawned[id] {
			t.Errorf("%s %s: child %s has no spawn op", p.sc.name, name, id)
		}
		st, err := reader.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status(%s): %v", id, err)
		}
		if st.State == harness.StateRunning || st.State == harness.StateInterrupted {
			t.Errorf("%s %s: child %s is %s after its root ended", p.sc.name, name, id, st.State)
		}
	}
}

// childScenarios are the crash-matrix scenarios over subagents.
func childScenarios() []*scenario {
	tools := []matrixTool{{"a", toolOrdered}, {"b", toolOrdered}}
	return []*scenario{
		{
			name:       "16_dispatch_one_child",
			turns:      []string{`const r = await agents.dispatch({task: "#A# one", tools: ["a"]}); return agent.complete(r.output);`},
			children:   map[string][]string{"#A#": {`return agent.complete(await tools.a({q: "x"}));`}},
			childOrder: []string{"#A#"},
			tools:      tools,
		},
		{
			name: "17_promise_all_two_children",
			turns: []string{`const a = await agents.spawn({task: "#A# first", tools: ["a"]});
const b = await agents.spawn({task: "#B# second", tools: ["b"]});
const [ra, rb] = await Promise.all([a.result(), b.result()]);
return agent.complete([ra.output, rb.output]);`},
			children: map[string][]string{
				"#A#": {`return agent.complete(await tools.a({q: "a"}));`},
				"#B#": {`return agent.complete(await tools.b({q: "b"}));`},
			},
			childOrder: []string{"#A#", "#B#"},
			tools:      tools,
		},
		{
			name: "18_race_two_children_cancel_loser",
			turns: []string{`const a = await agents.spawn({task: "#A# slow"});
const b = await agents.spawn({task: "#B# fast", tools: ["b"]});
const w = await Promise.race([a.result(), b.result()]);
await a.cancel("lost the race");
return agent.complete(w.output);`},
			children: map[string][]string{
				"#A#": {`return agent.complete("a");`},
				"#B#": {`return agent.complete(await tools.b({q: "b"}));`},
			},
			childOrder: []string{"#B#"},
			tools:      tools,
		},
		{
			name: "19_children_pending_reaped",
			turns: []string{
				`await agents.spawn({task: "#A# forgotten"}); return "spawned";`,
				`return agent.complete("after");`,
			},
			children: map[string][]string{"#A#": {`return agent.complete("a");`}},
		},
		{
			name:       "20_parent_cancel_during_child",
			turns:      []string{`const r = await agents.dispatch({task: "#A# act", tools: ["c"]}); return agent.complete(r.output);`},
			children:   map[string][]string{"#A#": {`return agent.complete(await tools.c({q: "c"}));`}},
			childOrder: []string{"#A#"},
			tools:      []matrixTool{{"c", toolCancels}},
			grace:      20 * time.Millisecond,
		},
		{
			name:  "21_grandchild",
			turns: []string{`const r = await agents.dispatch({task: "#A# delegate", tools: ["a"]}); return agent.complete(r.output);`},
			children: map[string][]string{
				"#A#": {`const r = await agents.dispatch({task: "#G# search", tools: ["a"]}); return agent.complete(r.output);`},
				"#G#": {`return agent.complete(await tools.a({q: "g"}));`},
			},
			childOrder: []string{"#A#", "#G#"},
			tools:      tools,
		},
		{
			name: "22_spawn_denied_by_tree",
			turns: []string{`const a = await agents.spawn({task: "#A# holds the slot"});
let refused = "spawned";
try { await agents.spawn({task: "#B# over the cap"}); } catch (e) { refused = e.code; }
await a.cancel();
return agent.complete(refused);`},
			children:  map[string][]string{"#A#": {`return agent.complete("a");`}, "#B#": {`return agent.complete("b");`}},
			maxActive: 1,
		},
	}
}
