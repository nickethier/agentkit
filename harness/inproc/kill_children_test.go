package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// Process kills with subagents. Children run concurrently inside a worker,
// so each scenario orders their work through the journal: in the killed
// worker a child's appends wait until its parent waits on it (holdChild),
// and childWait orders model calls across children. The digest covers each
// stream on its own, so streams may interleave freely; only each stream's
// own content must repeat.

// Child IDs of the root's first three spawn ops.
var (
	killChildA = harness.ChildExecutionID(killID + "/t1#1")
	killChildB = harness.ChildExecutionID(killID + "/t1#2")
	killChildC = harness.ChildExecutionID(killID + "/t1#3")
)

// workerClock is the worker's clock. Executions in a tree read it
// concurrently, so a stepping clock would stamp their payloads differently
// on every run; a scenario with children uses the phase's start time
// throughout instead, which still moves forward across phases.
func workerClock(sc killScenario, clock *stepClock) func() time.Time {
	if sc.children == nil {
		return clock.Now
	}
	at := clock.Now()
	return func() time.Time { return at }
}

// childEnv is what a worker's child hooks can see.
type childEnv struct {
	dir   string
	phase string
	j     journal.Journal
}

func killScenarioFor(point string) (killScenario, bool) {
	for _, sc := range killScenarios() {
		if sc.point == point {
			return sc, true
		}
	}
	return killScenario{}, false
}

// routeIn returns the route token of children that the model call's first
// message, which frames the task, contains.
func routeIn(children map[string][]string, p core.CompleteParams) string {
	if len(p.Messages) == 0 || len(p.Messages[0].Content) == 0 {
		return ""
	}
	tb, ok := p.Messages[0].Content[0].(*core.TextBlock)
	if !ok {
		return ""
	}
	for route := range children {
		if strings.Contains(tb.Text, route) {
			return route
		}
	}
	return ""
}

// poll calls cond every 2ms until it holds or ctx ends.
func poll(ctx context.Context, cond func() bool) error {
	for !cond() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
	return nil
}

func streamEvents(j journal.Journal, stream string) []journal.Event {
	recs, _ := j.Range(context.Background(), stream, 0, 0)
	var out []journal.Event
	for _, r := range recs {
		out = append(out, r.Events...)
	}
	return out
}

// childRequestIn returns the request child id was created with.
func childRequestIn(j journal.Journal, id string) (harness.Request, bool) {
	events := streamEvents(j, id+"/session")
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

// childOps returns, from the parent's turn-1 code stream, whether an
// agent.result or agent.cancel op on child has started and whether one has
// settled.
func childOps(j journal.Journal, parent, child string) (started, settled bool) {
	ops := map[string]bool{}
	for _, e := range streamEvents(j, parent+"/t1/code") {
		switch e.Kind {
		case codeexec.KindOpStarted:
			var st struct {
				Kind string `json:"kind"`
				Args struct {
					ID string `json:"id"`
				} `json:"args"`
			}
			if json.Unmarshal(e.Payload, &st) == nil && (st.Kind == codeexec.KindAgentResult || st.Kind == codeexec.KindAgentCancel) && st.Args.ID == child {
				ops[e.OperationID], started = true, true
			}
		case codeexec.KindOpSettled:
			if ops[e.OperationID] {
				settled = true
			}
		}
	}
	return started, settled
}

// holdChild holds an append to a child's streams, other than the one that
// creates it, until its parent has started a result() or cancel() op on
// it, so the parent's stream at the kill does not depend on scheduling.
func holdChild(ctx context.Context, j journal.Journal, stream string, events []journal.Event) error {
	if !strings.HasPrefix(stream, "c-") || events[0].Kind == kindCreated {
		return nil
	}
	id, _, _ := strings.Cut(stream, "/")
	return poll(ctx, func() bool {
		req, ok := childRequestIn(j, id)
		if !ok {
			return false
		}
		started, _ := childOps(j, req.ParentExecutionID, id)
		return started
	})
}

// killChildHarness is a worker's child harness. Its Cancel waits until a
// child blocked in its model call has reached the call in this worker, so
// a Cancel never races a resumed child's first steps.
type killChildHarness struct {
	env childEnv
	h   *inproc.Harness
}

func (k *killChildHarness) Start(ctx context.Context, req harness.Request) (harness.Execution, error) {
	e, err := k.h.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return orderedExecution{e, k.env.j}, nil
}

func (k *killChildHarness) Resume(ctx context.Context, id string) (harness.Execution, error) {
	e, err := k.h.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return orderedExecution{e, k.env.j}, nil
}

// orderedExecution returns a parent binding's Wait only once every
// lower-ordinal op of the binding's script on the same child has an
// outcome: ops waiting on one child wake together when it ends, and this
// fixes the order their outcomes are journaled.
type orderedExecution struct {
	harness.Execution
	j journal.Journal
}

func (e orderedExecution) Wait(ctx context.Context) (harness.Result, error) {
	res, err := e.Execution.Wait(ctx)
	op := codeexec.OperationID(ctx)
	if op == "" {
		return res, err
	}
	i := strings.LastIndexByte(op, '#')
	n := ordinalOf(journal.Event{OperationID: op})
	if pErr := poll(ctx, func() bool {
		open := map[int]bool{}
		for _, ev := range streamEvents(e.j, op[:i]+"/code") {
			switch ev.Kind {
			case codeexec.KindOpStarted:
				var st struct {
					Args struct {
						ID string `json:"id"`
					} `json:"args"`
				}
				if json.Unmarshal(ev.Payload, &st) == nil && st.Args.ID == e.ID() {
					open[ordinalOf(ev)] = true
				}
			case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
				delete(open, ordinalOf(ev))
			}
		}
		for o := range open {
			if o < n {
				return false
			}
		}
		return true
	}); pErr != nil {
		return harness.Result{}, pErr
	}
	return res, err
}

func (k *killChildHarness) Status(ctx context.Context, id string) (harness.Status, error) {
	return k.h.Status(ctx, id)
}

func (k *killChildHarness) Cancel(ctx context.Context, id, reason string) error {
	if err := poll(ctx, func() bool {
		if _, err := os.Stat(parkedMarker(k.env, id)); err == nil {
			return true
		}
		st, err := k.h.Status(ctx, id)
		return err != nil || st.State != harness.StateRunning
	}); err != nil {
		return err
	}
	return k.h.Cancel(ctx, id, reason)
}

// parkedMarker names the file a child blocked in its model call creates in
// this worker phase.
func parkedMarker(env childEnv, id string) string {
	return filepath.Join(env.dir, "parked-"+id+"-"+env.phase)
}

// park blocks a child's model call until ctx ends, after marking it parked.
func park(ctx context.Context, env childEnv, id string) error {
	if err := writeSynced(parkedMarker(env, id), nil, os.O_CREATE|os.O_WRONLY); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func childKillPointMatches(point, stream string, events []journal.Event) bool {
	has := func(kind string, ordinal int) bool {
		for _, e := range events {
			if e.Kind == kind && (ordinal == 0 || ordinalOf(e) == ordinal) {
				return true
			}
		}
		return false
	}
	switch point {
	case "children_mid_promise_all":
		return stream == killChildC+"/t1/code" && has(codeexec.KindOpStarted, 0)
	case "children_race_winner":
		// The winner b's result() is op #4.
		return stream == killID+"/t1/code" && has(codeexec.KindOpSettled, 4)
	case "child_completed_while_parent_down":
		return stream == killChildA+"/session" && has(kindRequested, 0)
	}
	return false
}

// childModelCalls returns model.log's child lines.
func childModelCalls(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, line := range readLines(t, filepath.Join(dir, "model.log")) {
		if strings.HasPrefix(line, "child ") {
			out = append(out, line)
		}
	}
	return out
}

func childSessions(s journalSnapshot) []string {
	var out []string
	for name := range s {
		if id, ok := strings.CutSuffix(name, "/session"); ok && strings.HasPrefix(id, "c-") {
			out = append(out, id)
		}
	}
	return out
}

func countEvents(events []journal.Event, match func(journal.Event) bool) int {
	n := 0
	for _, e := range events {
		if match(e) {
			n++
		}
	}
	return n
}

func childKillScenarios() []killScenario {
	return []killScenario{
		{
			// A completed and was delivered, B is in its model call, and C
			// has just started its tool when the worker dies.
			point: "children_mid_promise_all",
			turns: []string{`const hs = [];
for (const task of ["#A# done", "#B# thinking", "#C# acting"]) hs.push(await agents.spawn({task, tools: task.startsWith("#C#") ? ["c"] : []}));
const rs = await Promise.all(hs.map((h) => h.result()));
return agent.complete(rs.map((r) => r.output));`},
			children: map[string][]string{
				"#A#": {`return agent.complete("a");`},
				"#B#": {`return agent.complete("b");`},
				"#C#": {`try { return agent.complete((await tools.c({q: "c"})).q); } catch (e) { return agent.complete(e.code); }`},
			},
			childWait: func(ctx context.Context, w childEnv, route string) error {
				switch {
				case route == "#B#" && w.phase == phaseStart:
					return park(ctx, w, killChildB)
				case route == "#B#":
					// The reissued call answers once C's outcome reached the
					// root, fixing the root's delivery order.
					return poll(ctx, func() bool { _, done := childOps(w.j, killID, killChildC); return done })
				case route == "#C#":
					return poll(ctx, func() bool {
						_, aDone := childOps(w.j, killID, killChildA)
						bAsked := countEvents(streamEvents(w.j, killChildB+"/session"), func(e journal.Event) bool { return e.Kind == kindRequested }) > 0
						return aDone && bAsked
					})
				}
				return nil
			},
			checkDir: func(t *testing.T, dir string, before journalSnapshot, final killResult) {
				if want := `["a","b","OPERATION_INTERRUPTED"]`; final.Status != string(harness.StateCompleted) || final.Output != want {
					t.Fatalf("resumed = %s %s, want COMPLETED %s", final.Status, final.Output, want)
				}
				if _, done := childOps(journalOf(before), killID, killChildA); !done {
					t.Fatal("A's result was not delivered before the kill")
				}
				after := readJournal(t, dir)
				if n := len(childSessions(after)); n != 3 {
					t.Fatalf("child sessions = %d, want 3", n)
				}
				aCalls := 0
				for _, line := range childModelCalls(t, dir) {
					if strings.HasPrefix(line, "child #A# ") {
						aCalls++
					}
				}
				if aCalls != 1 {
					t.Fatalf("A answered %d model calls, want 1 (not rerun)", aCalls)
				}
				reissued := countEvents(after.events(killChildB+"/session"), func(e journal.Event) bool {
					return e.Kind == kindRequested && decode[inproc.ModelRequested](t, e).Reissue
				})
				if reissued != 1 {
					t.Fatalf("B reissued %d model calls, want 1", reissued)
				}
			},
		},
		{
			// The root's race was won by b and delivered; the worker dies
			// before it cancels the loser a.
			point: "children_race_winner",
			turns: []string{`const a = await agents.spawn({task: "#A# slow"});
const b = await agents.spawn({task: "#B# fast"});
const w = await Promise.race([a.result(), b.result()]);
await a.cancel("lost the race");
return agent.complete(w.output);`},
			children: map[string][]string{
				"#A#": {`return agent.complete("a");`},
				"#B#": {`return agent.complete("b");`},
			},
			childWait: func(ctx context.Context, w childEnv, route string) error {
				if route == "#A#" {
					return park(ctx, w, killChildA)
				}
				return nil
			},
			checkDir: func(t *testing.T, dir string, _ journalSnapshot, final killResult) {
				if final.Status != string(harness.StateCompleted) || final.Output != `"b"` {
					t.Fatalf("resumed = %s %s, want COMPLETED \"b\" (the winner journaled before the kill)", final.Status, final.Output)
				}
				after := readJournal(t, dir)
				if n := countEvents(after.events(killChildA+"/session"), func(e journal.Event) bool { return e.Kind == kindCancelRequested }); n != 1 {
					t.Fatalf("loser cancel requests = %d, want 1", n)
				}
			},
		},
		{
			// The worker dies while the child is in its model call; a
			// second worker runs only the child to completion; a third
			// resumes the root, which receives the stored result.
			point: "child_completed_while_parent_down",
			turns: []string{`const a = await agents.spawn({task: "#A# outlives the parent"}); return agent.complete((await a.result()).output);`},
			children: map[string][]string{
				"#A#": {`return agent.complete("a");`},
			},
			child: killChildA,
			childWait: func(ctx context.Context, w childEnv, route string) error {
				switch w.phase {
				case phaseStart:
					return park(ctx, w, killChildA)
				case phaseResume:
					return errors.New("the root's worker ran the finished child")
				}
				return nil
			},
			checkDir: func(t *testing.T, dir string, _ journalSnapshot, final killResult) {
				if final.Status != string(harness.StateCompleted) || final.Output != `"a"` {
					t.Fatalf("resumed = %s %s, want COMPLETED \"a\"", final.Status, final.Output)
				}
				for _, line := range childModelCalls(t, dir) {
					if strings.Contains(line, " "+phaseResume+" ") {
						t.Fatalf("the root's worker called the model for the child: %q", line)
					}
				}
			},
		},
	}
}

// journalOf serves a snapshot as a read-only journal.
func journalOf(s journalSnapshot) journal.Journal { return snapshotJournal(s) }

type snapshotJournal journalSnapshot

func (s snapshotJournal) Append(context.Context, string, uint64, []journal.Event) (journal.Record, error) {
	return journal.Record{}, errors.New("snapshot is read-only")
}

func (s snapshotJournal) Range(_ context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	var out []journal.Record
	for _, r := range s[stream] {
		if r.Seq > after && (limit <= 0 || len(out) < limit) {
			out = append(out, r)
		}
	}
	return out, nil
}
