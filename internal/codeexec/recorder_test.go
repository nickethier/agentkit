package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// The stream tests run inside synctest bubbles: synctest.Wait returns once
// the run loop and every binding goroutine are blocked, so each release
// below is fully recorded before the next, and settlements released while
// the loop is held in an append queue up in release order. Record contents
// and boundaries are therefore deterministic.

const (
	testStream = "case-42.coord/t3/code"
	testExecID = "case-42.coord/t3"
)

// stepClock returns a clock that advances one second per reading.
func stepClock() func() time.Time {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		at = at.Add(time.Second)
		return at
	}
}

// gates releases gated bindings by name.
type gates struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

func (g *gates) ch(name string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]chan struct{}{}
	}
	c, ok := g.m[name]
	if !ok {
		c = make(chan struct{})
		g.m[name] = c
	}
	return c
}

// release lets every call gated on name return, then waits until the run
// has recorded and applied what that caused.
func (g *gates) release(names ...string) {
	for _, name := range names {
		close(g.ch(name))
		synctest.Wait()
	}
}

// gatedTool is a tool binding that returns its name and operation ID once
// its gate opens. A stubborn tool ignores cancellation.
func gatedTool(g *gates, name string, stubborn bool) codeexec.Binding {
	return codeexec.Binding{
		Path: "tools." + name, Kind: "tool", Target: name,
		Call: func(ctx context.Context, _ json.RawMessage) (codeexec.Outcome, error) {
			done := ctx.Done()
			if stubborn {
				done = nil
			}
			select {
			case <-g.ch(name):
			case <-done:
				return codeexec.Outcome{}, ctx.Err()
			}
			return codeexec.Outcome{Text: fmt.Sprintf(`{"tool":%q,"op":%q}`, name, codeexec.OperationID(ctx))}, nil
		},
	}
}

// gatedDecider answers once the "classify" gate opens, or fails when its
// call is cancelled.
func gatedDecider(g *gates) core.Decider {
	return deciderFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		select {
		case <-g.ch("classify"):
			return noulResult(in), nil
		case <-ctx.Done():
			return core.DecisionResult{}, ctx.Err()
		}
	})
}

// ledger admits classify calls against a budget tree and counts finishes.
type ledger struct {
	tree *budget.Tree
	mu   sync.Mutex
	// admits and finishes count admissions and Finish calls; finished
	// counts Finish calls per admission.
	admits, finishes int
	finished         map[int]int
}

func newLedger() *ledger {
	return &ledger{tree: budget.NewTree(budget.Limits{TokenQuota: 1000}), finished: map[int]int{}}
}

func (l *ledger) admit(ctx context.Context, _ core.DecisionInput) (codeexec.Admission, error) {
	res, err := l.tree.Admit(ctx, testExecID, 10)
	if err != nil {
		return codeexec.Admission{}, err
	}
	l.mu.Lock()
	l.admits++
	n := l.admits
	l.mu.Unlock()
	return codeexec.Admission{Reservation: res.Units(), Finish: func(c budget.Charge) {
		l.mu.Lock()
		l.finishes++
		l.finished[n]++
		l.mu.Unlock()
		res.Finish(c)
	}}, nil
}

// check requires every admission finished exactly once and nothing left
// reserved, and returns the units charged.
func (l *ledger) check(t *testing.T) int64 {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.admits == 0 || l.finishes != l.admits {
		t.Fatalf("admissions = %d, finishes = %d", l.admits, l.finishes)
	}
	for n, c := range l.finished {
		if c != 1 {
			t.Fatalf("admission %d finished %d times", n, c)
		}
	}
	total, _ := l.tree.Total()
	charged, _ := l.tree.Usage(testExecID)
	if total != charged {
		t.Fatalf("tree total = %d, charged = %d: units still reserved", total, charged)
	}
	return charged
}

// testJournal wraps a Memory journal, recording every append attempt and
// optionally holding or failing appends.
type testJournal struct {
	*journal.Memory
	mu       sync.Mutex
	attempts [][]byte
	// hold, when set, selects appends to hold: each one sends on entered
	// and waits on resume before reaching the journal.
	hold    func([]journal.Event) bool
	entered chan struct{}
	resume  chan struct{}
	// lostReply is the 1-based attempt that is written but reported as
	// failed; failFrom is the first attempt that fails without writing.
	lostReply, failFrom int
}

var errJournal = errors.New("injected journal failure")

func newTestJournal() *testJournal {
	return &testJournal{Memory: journal.NewMemory(), entered: make(chan struct{}), resume: make(chan struct{})}
}

func (j *testJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	b, err := journal.Encode(journal.Record{Stream: stream, Seq: expected + 1, Events: events})
	if err != nil {
		return journal.Record{}, err
	}
	j.mu.Lock()
	j.attempts = append(j.attempts, b)
	n := len(j.attempts)
	j.mu.Unlock()
	if j.hold != nil && j.hold(events) {
		j.entered <- struct{}{}
		<-j.resume
	}
	switch {
	case n == j.lostReply:
		if _, err := j.Memory.Append(ctx, stream, expected, events); err != nil {
			return journal.Record{}, err
		}
		return journal.Record{}, errJournal
	case j.failFrom > 0 && n >= j.failFrom:
		return journal.Record{}, errJournal
	}
	return j.Memory.Append(ctx, stream, expected, events)
}

func (j *testJournal) records(t *testing.T) []journal.Record {
	t.Helper()
	recs, err := j.Range(context.Background(), testStream, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func (j *testJournal) attemptCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.attempts)
}

// holding returns a hold predicate matching events of kind.
func holding(kind string) func([]journal.Event) bool {
	return func(events []journal.Event) bool {
		return slices.ContainsFunc(events, func(e journal.Event) bool { return e.Kind == kind })
	}
}

func durableScript(j journal.Journal, source string, bindings ...codeexec.Binding) codeexec.Script {
	return codeexec.Script{
		Manifest: codeexec.Manifest{Source: source, CodeExecutionID: testExecID},
		Mode:     codeexec.AgentMode, Bindings: bindings,
		Journal: j, Stream: testStream, Clock: stepClock(),
	}
}

type outcome struct {
	r   codeexec.Result
	err error
}

// start runs s in the background.
func start(s codeexec.Script) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		r, err := codeexec.Execute(context.Background(), s)
		done <- outcome{r, err}
	}()
	return done
}

// streamGolden is a golden artifact: the code stream and how Execute ended.
type streamGolden struct {
	Records []journal.Record
	Result  codeexec.Result
	Error   string `json:",omitempty"`
}

func checkStreamGolden(t *testing.T, name string, j *testJournal, out outcome) {
	t.Helper()
	g := streamGolden{Records: j.records(t), Result: out.r}
	if out.err != nil {
		g.Error = out.err.Error()
	}
	checkJSONGolden(t, "stream", name, g)
}

// events flattens records into (kind, op) pairs.
func eventKinds(recs []journal.Record) [][]string {
	out := make([][]string, len(recs))
	for i, r := range recs {
		for _, e := range r.Events {
			out[i] = append(out[i], e.Kind+" "+e.OperationID)
		}
	}
	return out
}

func payloadOf[T any](t *testing.T, e journal.Event) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(e.Payload, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestStreamRaceAndAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		var bindings []codeexec.Binding
		for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
			bindings = append(bindings, gatedTool(&g, name, false))
		}
		done := start(durableScript(j, `
const first = await Promise.race([tools.a({}), tools.b({}), tools.c({})]);
const all = await Promise.all([tools.d({n: 1}), tools.e({}).then((x) => tools.f({after: x.tool}))]);
return agent.complete({first: first.tool, all: all.map((x) => x.op)});`, bindings...))
		synctest.Wait()
		g.release("b", "a", "c", "d", "e", "f")
		out := <-done
		if out.err != nil || !out.r.OK || string(out.r.Completion) != `{"first":"b","all":["case-42.coord/t3#4","case-42.coord/t3#6"]}` {
			t.Fatalf("outcome = %+v", out)
		}
		checkStreamGolden(t, "race_and_all", j, out)
	})
}

func TestStreamBatchingSameResult(t *testing.T) {
	const source = `
const all = Promise.all([tools.a({}), tools.b({}), tools.c({})]);
await tools.g({});
return agent.complete((await all).map((x) => x.tool));`
	run := func(t *testing.T, batched bool) (outcome, []journal.Record) {
		var g gates
		j := newTestJournal()
		if batched {
			// Hold the record that settles g while a, b and c return.
			j.hold = func(events []journal.Event) bool {
				return events[0].Kind == codeexec.KindOpSettled && events[0].OperationID == testExecID+"#4"
			}
		}
		var bindings []codeexec.Binding
		for _, name := range []string{"a", "b", "c", "g"} {
			bindings = append(bindings, gatedTool(&g, name, false))
		}
		done := start(durableScript(j, source, bindings...))
		synctest.Wait()
		if batched {
			close(g.ch("g"))
			<-j.entered
			g.release("a", "b", "c")
			j.resume <- struct{}{}
			synctest.Wait()
		} else {
			g.release("g", "a", "b", "c")
		}
		out := <-done
		if out.err != nil || !out.r.OK || string(out.r.Completion) != `["a","b","c"]` {
			t.Fatalf("outcome = %+v", out)
		}
		name := "one_at_a_time"
		if batched {
			name = "batched"
		}
		checkStreamGolden(t, name, j, out)
		return out, j.records(t)
	}
	var single, batched outcome
	var singleRecs, batchedRecs []journal.Record
	synctest.Test(t, func(t *testing.T) { single, singleRecs = run(t, false) })
	synctest.Test(t, func(t *testing.T) { batched, batchedRecs = run(t, true) })
	if !reflect.DeepEqual(single.r, batched.r) {
		t.Fatalf("results differ:\n%+v\n%+v", single.r, batched.r)
	}
	if len(singleRecs) == len(batchedRecs) {
		t.Fatalf("both runs wrote %d records; batching should write fewer", len(singleRecs))
	}
}

// TestStreamRecordShapes walks every golden stream: within a record,
// started and denied events precede settled ones, and no op settles in the
// record that starts it.
func TestStreamRecordShapes(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "stream", "*.golden.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no golden streams (run with -update): %v", err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var g streamGolden
		if err := json.Unmarshal(data, &g); err != nil {
			t.Fatal(err)
		}
		for _, r := range g.Records {
			started := map[string]bool{}
			settling := false
			for _, e := range r.Events {
				switch e.Kind {
				case codeexec.KindOpStarted, codeexec.KindOpDenied:
					if settling {
						t.Errorf("%s record %d: %s after a settled event", path, r.Seq, e.Kind)
					}
					started[e.OperationID] = true
				case codeexec.KindOpSettled:
					settling = true
					if started[e.OperationID] {
						t.Errorf("%s record %d: %s settles in the record that starts it", path, r.Seq, e.OperationID)
					}
				}
			}
		}
	}
}

func TestStreamTerminalSameRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		l := newLedger()
		// Hold the record that settles g while a and then the
		// classification return, so both settle in one record, a first.
		j.hold = func(events []journal.Event) bool {
			return events[0].Kind == codeexec.KindOpSettled && events[0].OperationID == testExecID+"#3"
		}
		done := start(durableScript(j, noulQuestion+`
classify(q);
const a = tools.a({});
await tools.g({});
await a;
return agent.complete(1);`, gatedTool(&g, "a", false), gatedTool(&g, "g", false), codeexec.ClassifyBinding(gatedDecider(&g), l.admit)))
		synctest.Wait()
		close(g.ch("g"))
		<-j.entered
		g.release("a", "classify")
		j.resume <- struct{}{}
		out := <-done
		if out.err != nil || !out.r.OK {
			t.Fatalf("outcome = %+v", out)
		}
		recs := j.records(t)
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2", "code.op.started.v1 case-42.coord/t3#3"},
			{"code.op.settled.v1 case-42.coord/t3#3"},
			{"code.op.settled.v1 case-42.coord/t3#2", "code.op.settled.v1 case-42.coord/t3#1"},
			{"code.completed.v1 "},
		}
		if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
		// The binding reports no charge, so the settled classification keeps
		// its reservation.
		if charged := l.check(t); charged != 10 {
			t.Fatalf("charged = %d, want the classification's reservation", charged)
		}
		checkStreamGolden(t, "terminal_same_record", j, out)
	})
}

func TestStreamDenialEndsScript(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		a := gatedTool(&g, "a", false)
		var finishes []budget.Charge
		a.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
			return codeexec.Admission{Reservation: 5, Finish: func(c budget.Charge) { finishes = append(finishes, c) }}, nil
		}
		deny := func(context.Context, core.DecisionInput) (codeexec.Admission, error) {
			return codeexec.Admission{}, budget.ErrExceeded
		}
		s := durableScript(j, noulQuestion+`
tools.a({});
try { await classify(q); } catch (e) { return agent.complete(e.code); }`, a, codeexec.ClassifyBinding(gatedDecider(&g), deny))
		s.Manifest.Deadline = time.Now().Add(time.Hour)
		began := time.Now()
		out := <-start(s)
		// Time only advances here while every goroutine waits on a timer,
		// so any wait for the deadline would show.
		if elapsed := time.Since(began); elapsed >= time.Second {
			t.Fatalf("Execute took %v", elapsed)
		}
		if out.err != nil || out.r.OK || len(out.r.PendingAtEnd) != 1 || out.r.PendingAtEnd[0].Status != "dropped" {
			t.Fatalf("outcome = %+v", out)
		}
		if want := []budget.Charge{{Units: 0, Complete: true}}; !slices.Equal(finishes, want) {
			t.Fatalf("a's admission finished with %v, want %v", finishes, want)
		}
		recs := j.records(t)
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.denied.v1 case-42.coord/t3#2"},
			{"code.op.abandoned.v1 case-42.coord/t3#1", "code.completed.v1 "},
		}
		if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
		ab := payloadOf[codeexec.OpAbandoned](t, recs[1].Events[0])
		if ab.Reason != codeexec.AbandonNotLaunched || ab.Charge == nil || *ab.Charge != 0 {
			t.Fatalf("abandoned = %+v", ab)
		}
		checkStreamGolden(t, "denial_ends_script", j, out)
	})
}

func TestStreamDenialNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newTestJournal()
		tool := toolBindings(t, constTool("t", nil, `"ok"`))[0]
		tool.Admit = func(_ context.Context, args json.RawMessage) (codeexec.Admission, error) {
			if string(args) == `{"i":0}` {
				return codeexec.Admission{}, budget.ErrExceeded
			}
			return codeexec.Admission{}, nil
		}
		s := durableScript(j, `
const calls = [];
for (let i = 0; i < 17; i++) calls.push(tools.t({i}).catch((e) => e.code));
return agent.complete(await Promise.all(calls));`, tool)
		s.Manifest.Limits.MaxConcurrent = 16
		out := <-start(s)
		if out.err != nil || !out.r.OK {
			t.Fatalf("outcome = %+v", out)
		}
		first := eventKinds(j.records(t))[0]
		want := []string{"code.op.denied.v1 case-42.coord/t3#1"}
		for i := 2; i <= 17; i++ {
			want = append(want, fmt.Sprintf("code.op.started.v1 case-42.coord/t3#%d", i))
		}
		if !reflect.DeepEqual(first, want) {
			t.Fatalf("first record = %q, want %q", first, want)
		}
	})
}

func TestStreamCancelBoundary(t *testing.T) {
	t.Run("first terminal record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			l := newLedger()
			j.hold = holding(codeexec.KindOpAbandoned)
			cancel := make(chan codeexec.CancelRequest, 1)
			s := durableScript(j, noulQuestion+`
classify(q);
tools.w({});
await tools.quick({});
return agent.complete(1);`, gatedTool(&g, "w", true), gatedTool(&g, "quick", false), codeexec.ClassifyBinding(gatedDecider(&g), l.admit))
			s.Cancel = cancel
			done := start(s)
			synctest.Wait()
			close(g.ch("quick"))
			<-j.entered
			cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(100 * time.Millisecond)}
			j.resume <- struct{}{}
			out := <-done
			var ce *codeexec.CancelledError
			if !errors.As(out.err, &ce) || len(ce.Unsettled) != 1 || ce.Unsettled[0].Target != "w" {
				t.Fatalf("outcome = %+v", out)
			}
			g.release("w")
			recs := j.records(t)
			want := [][]string{
				{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2", "code.op.started.v1 case-42.coord/t3#3"},
				{"code.op.settled.v1 case-42.coord/t3#3"},
				{"code.op.abandoned.v1 case-42.coord/t3#1"},
				{"code.cancelled.v1 "},
			}
			if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
				t.Fatalf("stream = %q, want %q", got, want)
			}
			c := payloadOf[codeexec.CodeCancelled](t, recs[3].Events[0])
			if len(c.Unsettled) != 1 || c.Unsettled[0].Ordinal != 2 || len(c.Charges) != 0 {
				t.Fatalf("cancelled = %+v", c)
			}
			if charged := l.check(t); charged != 10 {
				t.Fatalf("charged = %d, want the abandoned classification's reservation", charged)
			}
			checkStreamGolden(t, "cancel_first_terminal_record", j, out)
		})
	})
	t.Run("normal record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			var zCalls int
			z := gatedTool(&g, "z", false)
			call := z.Call
			z.Call = func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
				zCalls++
				return call(ctx, args)
			}
			n := gatedTool(&g, "n", false)
			var nFinishes []budget.Charge
			n.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
				return codeexec.Admission{Reservation: 4, Finish: func(c budget.Charge) { nFinishes = append(nFinishes, c) }}, nil
			}
			// The record that settles g is held while x returns; the next
			// record, [start n, settle x], is held while the cancel arrives.
			holds := 0
			j.hold = func(events []journal.Event) bool {
				if events[len(events)-1].Kind != codeexec.KindOpSettled {
					return false
				}
				holds++
				return holds <= 2
			}
			cancel := make(chan codeexec.CancelRequest, 1)
			s := durableScript(j, `
const x = tools.x({});
const y = tools.y({});
await tools.g({});
tools.n({});
await x;
await tools.z({});
return agent.complete(1);`, gatedTool(&g, "x", false), gatedTool(&g, "y", true), gatedTool(&g, "g", false), n, z)
			s.Cancel = cancel
			done := start(s)
			synctest.Wait()
			close(g.ch("g"))
			<-j.entered
			g.release("x")
			j.resume <- struct{}{}
			<-j.entered
			cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(100 * time.Millisecond)}
			j.resume <- struct{}{}
			out := <-done
			var ce *codeexec.CancelledError
			if !errors.As(out.err, &ce) || len(ce.Unsettled) != 1 || ce.Unsettled[0].Target != "y" {
				t.Fatalf("outcome = %+v", out)
			}
			// y returns late: nothing more is written.
			before := j.attemptCount()
			g.release("y")
			if j.attemptCount() != before {
				t.Fatal("a late return was journaled after code.cancelled")
			}
			recs := j.records(t)
			want := [][]string{
				{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2", "code.op.started.v1 case-42.coord/t3#3"},
				{"code.op.settled.v1 case-42.coord/t3#3"},
				{"code.op.started.v1 case-42.coord/t3#4", "code.op.settled.v1 case-42.coord/t3#1"},
				{"code.op.abandoned.v1 case-42.coord/t3#4"},
				{"code.cancelled.v1 "},
			}
			if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
				t.Fatalf("stream = %q, want %q", got, want)
			}
			if zCalls != 0 {
				t.Fatal("x's outcome reached the script after the cancel")
			}
			if want := []budget.Charge{{Units: 0, Complete: true}}; !slices.Equal(nFinishes, want) {
				t.Fatalf("n's admission finished with %v, want %v", nFinishes, want)
			}
			checkStreamGolden(t, "cancel_normal_record", j, out)
		})
	})
}

func TestStreamAppendRetryThenFail(t *testing.T) {
	t.Run("retry succeeds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			j.lostReply = 2
			l := newLedger()
			done := start(durableScript(j, noulQuestion+`
const c = await classify(q);
return agent.complete(Object.keys(c.answers));`, codeexec.ClassifyBinding(gatedDecider(&g), l.admit)))
			synctest.Wait()
			g.release("classify")
			out := <-done
			if out.err != nil || !out.r.OK {
				t.Fatalf("outcome = %+v", out)
			}
			if string(j.attempts[1]) != string(j.attempts[2]) {
				t.Fatalf("retry differs:\n%s\n%s", j.attempts[1], j.attempts[2])
			}
			recs := j.records(t)
			if len(recs) != 3 || len(j.attempts) != 4 {
				t.Fatalf("records = %d, attempts = %d", len(recs), len(j.attempts))
			}
			settled := payloadOf[codeexec.OpSettled](t, recs[1].Events[0])
			if charged := l.check(t); settled.Charge == nil || *settled.Charge != charged {
				t.Fatalf("journaled charge %v, ledger charged %d", settled.Charge, charged)
			}
		})
	})
	t.Run("append keeps failing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			j.failFrom = 2
			l := newLedger()
			done := start(durableScript(j, noulQuestion+`
classify(q);
await tools.a({});
await classify(q);
return agent.complete(1);`, gatedTool(&g, "a", false), codeexec.ClassifyBinding(gatedDecider(&g), l.admit)))
			synctest.Wait()
			g.release("a")
			out := <-done
			if !errors.Is(out.err, errJournal) {
				t.Fatalf("err = %v, want the journal error", out.err)
			}
			if len(j.attempts) != 3 || len(j.records(t)) != 1 {
				t.Fatalf("attempts = %d, records = %d", len(j.attempts), len(j.records(t)))
			}
			if charged := l.check(t); charged != 10 {
				t.Fatalf("charged = %d, want the in-flight classification's reservation", charged)
			}
			g.release("classify")
			if len(j.attempts) != 3 {
				t.Fatal("appended after Execute returned")
			}
			if charged := l.check(t); charged != 10 {
				t.Fatalf("a late return changed the charge to %d", charged)
			}
		})
	})
}

func TestStreamCtxInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		l := newLedger()
		ctx, stop := context.WithCancel(context.Background())
		s := durableScript(j, noulQuestion+`await classify(q); return agent.complete(1);`, codeexec.ClassifyBinding(deciderFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
			<-g.ch("classify")
			return core.DecisionResult{}, errors.New("late")
		}), l.admit))
		done := make(chan error, 1)
		go func() {
			_, err := codeexec.Execute(ctx, s)
			done <- err
		}()
		synctest.Wait()
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		before := j.attemptCount()
		g.release("classify")
		if j.attemptCount() != before || before != 1 {
			t.Fatalf("attempts = %d then %d", before, j.attemptCount())
		}
		if charged := l.check(t); charged != 10 {
			t.Fatalf("charged = %d, want the reservation", charged)
		}
	})
}

func TestStreamRefusesHistoryAndToolMode(t *testing.T) {
	ctx := executeContext(t)
	j := journal.NewMemory()
	if _, err := j.Append(ctx, testStream, 0, []journal.Event{{Kind: codeexec.KindOpStarted, Payload: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	// The manifest records no host API version, so the history cannot be
	// replayed under this build.
	var re *codeexec.ReplayError
	if _, err := codeexec.Execute(ctx, durableScript(j, `return 1;`)); !errors.As(err, &re) || re.Code != codeexec.ReplayIncompatible {
		t.Fatalf("err = %v, want %s", err, codeexec.ReplayIncompatible)
	}
	s := durableScript(journal.NewMemory(), `return 1;`)
	s.Mode = codeexec.ToolMode
	if _, err := codeexec.Execute(ctx, s); err == nil {
		t.Fatal("a journaled ToolMode script ran")
	}
}

// TestStreamCancelIdleTerminal cancels a script that has ended while an
// effectful call it left behind is still running and nothing else arrives:
// the cancel is honoured at the idle TERMINAL boundary, so the stream ends
// with code.cancelled, never code.completed, with or without a deadline.
func TestStreamCancelIdleTerminal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline time.Duration
	}{{"no deadline", 0}, {"deadline", time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var g gates
				j := newTestJournal()
				cancel := make(chan codeexec.CancelRequest, 1)
				s := durableScript(j, `
tools.w({});
await tools.quick({});
return agent.complete(1);`, gatedTool(&g, "w", true), gatedTool(&g, "quick", false))
				s.Cancel = cancel
				if tc.deadline > 0 {
					s.Manifest.Deadline = time.Now().Add(tc.deadline)
				}
				done := start(s)
				synctest.Wait()
				g.release("quick")
				cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(100 * time.Millisecond)}
				out := <-done
				var ce *codeexec.CancelledError
				if !errors.As(out.err, &ce) || len(ce.Unsettled) != 1 || ce.Unsettled[0].Target != "w" {
					t.Fatalf("outcome = %+v", out)
				}
				recs := j.records(t)
				want := [][]string{
					{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
					{"code.op.settled.v1 case-42.coord/t3#2"},
					{"code.cancelled.v1 "},
				}
				if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
					t.Fatalf("stream = %q, want %q", got, want)
				}
				g.release("w")
				if got := len(j.records(t)); got != len(want) {
					t.Fatalf("records after w's late return = %d, want %d", got, len(want))
				}
			})
		})
	}
}

// TestStreamGraceExpiresDuringAppend holds a CANCELLING settlement append
// past the grace deadline while another call returns: once the held append
// commits, the late return is not recorded and code.cancelled lists that
// call as unsettled, with its reservation charged.
func TestStreamGraceExpiresDuringAppend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		held := false
		j.hold = func(events []journal.Event) bool {
			if held || !holding(codeexec.KindOpSettled)(events) {
				return false
			}
			held = true
			return true
		}
		b := gatedTool(&g, "b", true)
		var bFinishes []budget.Charge
		b.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
			return codeexec.Admission{Reservation: 7, Finish: func(c budget.Charge) { bFinishes = append(bFinishes, c) }}, nil
		}
		cancel := make(chan codeexec.CancelRequest, 1)
		s := durableScript(j, `
await Promise.all([tools.a({}), tools.b({})]);
return agent.complete(1);`, gatedTool(&g, "a", true), b)
		s.Cancel = cancel
		done := start(s)
		synctest.Wait()
		cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(100 * time.Millisecond)}
		synctest.Wait()
		close(g.ch("a"))
		<-j.entered
		time.Sleep(time.Second)
		g.release("b")
		j.resume <- struct{}{}
		out := <-done
		var ce *codeexec.CancelledError
		if !errors.As(out.err, &ce) || len(ce.Unsettled) != 1 || ce.Unsettled[0].Target != "b" {
			t.Fatalf("outcome = %+v", out)
		}
		recs := j.records(t)
		want := [][]string{
			{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
			{"code.op.settled.v1 case-42.coord/t3#1"},
			{"code.cancelled.v1 "},
		}
		if got := eventKinds(recs); !reflect.DeepEqual(got, want) {
			t.Fatalf("stream = %q, want %q", got, want)
		}
		c := payloadOf[codeexec.CodeCancelled](t, recs[2].Events[0])
		if len(c.Unsettled) != 1 || c.Unsettled[0].Ordinal != 2 || !reflect.DeepEqual(c.Charges, []codeexec.OpCharge{{Ordinal: 2, Charge: 7}}) {
			t.Fatalf("cancelled = %+v", c)
		}
		if want := []budget.Charge{{Units: 7}}; !slices.Equal(bFinishes, want) {
			t.Fatalf("b's admission finished with %v, want %v", bFinishes, want)
		}
	})
}

// TestStreamCompletedFastPath runs a script whose dropped classification
// appears only in Result.Ops, then executes the same completed stream
// again: the recorded Result is returned without invoking any binding.
func TestStreamCompletedFastPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		const source = noulQuestion + `
classify(q);
return agent.complete(1);`
		first := <-start(durableScript(j, source, codeexec.ClassifyBinding(gatedDecider(&g), nil)))
		if first.err != nil || !first.r.OK || len(first.r.Ops) != 1 || first.r.Ops[0].Status != "dropped" {
			t.Fatalf("live outcome = %+v", first)
		}
		forbidden := deciderFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
			t.Error("decider invoked on a completed stream")
			return core.DecisionResult{}, errors.New("forbidden")
		})
		admit := func(context.Context, core.DecisionInput) (codeexec.Admission, error) {
			t.Error("admission on a completed stream")
			return codeexec.Admission{}, errors.New("forbidden")
		}
		before := j.attemptCount()
		second := <-start(durableScript(j, source, codeexec.ClassifyBinding(forbidden, admit)))
		if second.err != nil || !reflect.DeepEqual(second.r, first.r) {
			t.Fatalf("completed stream returned %+v, want %+v", second, first)
		}
		if j.attemptCount() != before {
			t.Fatal("executing a completed stream appended to it")
		}
		checkStreamGolden(t, "completed_fast_path", j, second)
	})
}

// TestStreamCompletedFastPathTransportBytes checks that a completed stream
// returns the live run's Return and Completion bytes exactly, for values
// JSON encoding may escape when the stream is written: HTML-sensitive
// characters, the line and paragraph separators, and literal escape text.
func TestStreamCompletedFastPathTransportBytes(t *testing.T) {
	cases := map[string]string{
		"html":            `return agent.complete("<>&");`,
		"separators":      `return agent.complete("a\u2028b\u2029c");`,
		"literal escapes": `return agent.complete({"<k>": ["\\u003c", "\\\u2028", "\u0001&\""]});`,
	}
	for name, source := range cases {
		t.Run(name, func(t *testing.T) {
			j := journal.NewMemory()
			first, err := codeexec.Execute(t.Context(), durableScript(j, source))
			if err != nil || !first.OK || first.Completion == nil {
				t.Fatalf("live run = %+v, %v", first, err)
			}
			second, err := codeexec.Execute(t.Context(), durableScript(j, source))
			if err != nil || !reflect.DeepEqual(second, first) {
				t.Fatalf("completed stream returned %+v (%v), want %+v", second, err, first)
			}
		})
	}
}

// TestStreamStartBeforeInvoke checks that a binding is never invoked
// before its started event is durable: not while that append is held, and
// never when it keeps failing.
func TestStreamStartBeforeInvoke(t *testing.T) {
	counted := func(g *gates, calls *int) codeexec.Binding {
		b := gatedTool(g, "a", false)
		call := b.Call
		b.Call = func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
			*calls++
			return call(ctx, args)
		}
		return b
	}
	const source = `await tools.a({}); return agent.complete(1);`
	t.Run("held", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			var calls int
			j := newTestJournal()
			j.hold = holding(codeexec.KindOpStarted)
			done := start(durableScript(j, source, counted(&g, &calls)))
			<-j.entered
			synctest.Wait()
			if calls != 0 {
				t.Fatalf("binding invoked %d times while its start was being appended", calls)
			}
			j.resume <- struct{}{}
			synctest.Wait()
			if calls != 1 {
				t.Fatalf("binding invoked %d times after its start committed, want 1", calls)
			}
			g.release("a")
			if out := <-done; out.err != nil || !out.r.OK {
				t.Fatalf("outcome = %+v", out)
			}
		})
	})
	t.Run("failing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			var calls int
			j := newTestJournal()
			j.failFrom = 1
			out := <-start(durableScript(j, source, counted(&g, &calls)))
			if !errors.Is(out.err, errJournal) {
				t.Fatalf("err = %v, want the journal error", out.err)
			}
			if calls != 0 || j.attemptCount() != 2 {
				t.Fatalf("calls = %d, attempts = %d", calls, j.attemptCount())
			}
		})
	})
}
