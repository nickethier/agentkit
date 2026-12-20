package codeexec_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// replaySeed seeds Math.random in every replay script.
var replaySeed = [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// clockFrom returns a clock that advances one second per reading from at.
func clockFrom(at time.Time) func() time.Time {
	return func() time.Time {
		at = at.Add(time.Second)
		return at
	}
}

// replayClockStart starts the clock of resumed runs after every record a
// live run stamps, so a resumed stream's stamps keep increasing.
var replayClockStart = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

// invocations records the binding calls a run makes, by tool name.
type invocations struct {
	mu    sync.Mutex
	names []string
}

func (iv *invocations) add(name string) {
	iv.mu.Lock()
	defer iv.mu.Unlock()
	iv.names = append(iv.names, name)
}

func (iv *invocations) list() []string {
	iv.mu.Lock()
	defer iv.mu.Unlock()
	return slices.Clone(iv.names)
}

// recorded wraps b so every invocation is recorded under name.
func recorded(b codeexec.Binding, name string, iv *invocations) codeexec.Binding {
	call := b.Call
	b.Call = func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
		iv.add(name)
		return call(ctx, args)
	}
	return b
}

// manifestScript is a journaled AgentMode script whose manifest describes
// the current build, as a session would record it.
func manifestScript(j journal.Journal, source string, clock func() time.Time, bindings ...codeexec.Binding) codeexec.Script {
	return codeexec.Script{
		Manifest: codeexec.NewManifest(testExecID, source, bindings, nil, codeexec.ManifestState{}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{}),
		Mode:     codeexec.AgentMode, Bindings: bindings,
		Journal: j, Stream: testStream, Clock: clock,
	}
}

// seeded returns a Memory journal holding records as the code stream.
func seeded(t *testing.T, records []journal.Record) *journal.Memory {
	t.Helper()
	j := journal.NewMemory()
	for i, r := range records {
		if _, err := j.Append(context.Background(), testStream, uint64(i), r.Events); err != nil {
			t.Fatalf("seed record %d: %v", i+1, err)
		}
	}
	return j
}

func streamOf(t *testing.T, j journal.Journal) []journal.Record {
	t.Helper()
	recs, err := j.Range(context.Background(), testStream, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// deliveredIn counts the outcomes records deliver to a script that is
// still running: every denied and settled event before the first terminal
// record. Each replay scenario logs one console line per delivery.
func deliveredIn(records []journal.Record) int {
	n := 0
	for _, r := range records {
		for _, e := range r.Events {
			switch e.Kind {
			case codeexec.KindOpDenied, codeexec.KindOpSettled:
				n++
			case codeexec.KindOpAbandoned, codeexec.KindCodeCompleted:
				return n
			}
		}
	}
	return n
}

// startedTargets returns the targets of the ops records start.
func startedTargets(t *testing.T, records []journal.Record) []string {
	t.Helper()
	var out []string
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind == codeexec.KindOpStarted {
				out = append(out, payloadOf[codeexec.OpStarted](t, e).Target)
			}
		}
	}
	return out
}

func consoleLines(r codeexec.Result) []string {
	if r.Console == "" {
		return nil
	}
	return strings.Split(r.Console, "\n")
}

// replayScenario is a script recorded live under one release order, then
// resumed from each of its record prefixes.
type replayScenario struct {
	name   string
	source string
	tools  []string
	// classify adds a gated classify binding.
	classify bool
	// live drives the live run once every op it starts is waiting.
	live func(g *gates, j *testJournal)
	// endsAt is the number of live records after which the script has
	// ended; 0 means every record but the last, code.completed.
	endsAt int
}

// logDelivery wraps each delivery in one console line, so the console is
// the delivery trace the script observed; a rejection logs its e.code and
// still rejects.
const logDelivery = `const log = (p) => p.then((x) => (console.log("got", x.tool), x), (e) => {
  console.log("rejected", e.code);
  throw e;
});
`

// secondStage awaits two parallel calls after the scenario's own pattern,
// so ops started after a prefix can settle in a different order.
const secondStage = `const late = await Promise.all([log(tools.d({})), log(tools.e({}))]);
`

var replayScenarios = []replayScenario{
	{
		name: "race",
		source: logDelivery + `const ps = [tools.a({}), tools.b({}), tools.c({})].map(log);
const first = await Promise.race(ps);
console.log("first", first.tool);
await Promise.all(ps);
` + secondStage + `return agent.complete({first: first.tool, late: late.map((x) => x.tool)});`,
		tools: []string{"a", "b", "c", "d", "e"},
		live:  func(g *gates, _ *testJournal) { g.release("b", "a", "c", "d", "e") },
	},
	{
		name: "all",
		source: logDelivery + `const all = await Promise.all([tools.a({n: 1}), tools.b({n: 2}), tools.c({n: 3})].map(log));
` + secondStage + `return agent.complete({all: all.map((x) => x.tool), late: late.map((x) => x.tool)});`,
		tools: []string{"a", "b", "c", "d", "e"},
		live:  func(g *gates, _ *testJournal) { g.release("c", "a", "b", "d", "e") },
	},
	{
		name: "chain",
		source: logDelivery + `const last = await log(tools.a({})).then((r) => log(tools.b({after: r.tool}))).then((r) => log(tools.c({after: r.tool})));
` + secondStage + `return agent.complete({last: last.tool, late: late.map((x) => x.tool)});`,
		tools: []string{"a", "b", "c", "d", "e"},
		live:  func(g *gates, _ *testJournal) { g.release("a", "b", "c", "d", "e") },
	},
	{
		// [start a, start b, start g] [settle g] [settle a, settle b]
		// [start c]: a's continuation calls c, first checked at the fourth
		// record. g's settlement is held while a and b return, so both
		// settle in one record.
		name: "batched",
		source: logDelivery + `const pa = log(tools.a({})).then(() => log(tools.c({})));
const pb = log(tools.b({}));
await log(tools.g({}));
const ab = await Promise.all([pa, pb]);
` + secondStage + `return agent.complete({ab: ab.map((x) => x.tool), late: late.map((x) => x.tool)});`,
		tools: []string{"a", "b", "c", "d", "e", "g"},
		live: func(g *gates, j *testJournal) {
			j.hold = func(events []journal.Event) bool {
				return events[0].Kind == codeexec.KindOpSettled && events[0].OperationID == testExecID+"#3"
			}
			close(g.ch("g"))
			<-j.entered
			g.release("a", "b")
			j.resume <- struct{}{}
			synctest.Wait()
			j.hold = nil
			g.release("c", "d", "e")
		},
	},
	{
		// [start x(classify), start b, start c] [settle c] [abandon x]
		// [settle b, completed]: the script ends with c's settlement, and
		// every proper prefix leaves an op pending.
		name: "terminal",
		source: logDelivery + noulQuestion + `classify(q);
tools.b({});
await log(tools.c({}));
return agent.complete(1);`,
		tools:    []string{"b", "c"},
		classify: true,
		endsAt:   2,
		live: func(g *gates, _ *testJournal) {
			g.release("c")
			g.release("b")
		},
	},
}

// bindings returns the scenario's bindings over g, recording invocations
// in iv.
func (sc replayScenario) bindings(g *gates, iv *invocations) []codeexec.Binding {
	var out []codeexec.Binding
	for _, name := range sc.tools {
		out = append(out, recorded(gatedTool(g, name, false), name, iv))
	}
	if sc.classify {
		out = append(out, recorded(codeexec.ClassifyBinding(gatedDecider(g), nil), "classify", iv))
	}
	return out
}

// resume executes the scenario on a fresh journal seeded with prefix. Of
// the calls waiting at each point, the one with the greatest name is
// released first, an order different from every live run's.
func (sc replayScenario) resume(t *testing.T, prefix []journal.Record) (outcome, []journal.Record, []string) {
	var g gates
	var iv invocations
	j := seeded(t, prefix)
	done := start(manifestScript(j, sc.source, clockFrom(replayClockStart), sc.bindings(&g, &iv)...))
	synctest.Wait()
	released := map[string]bool{}
	for {
		select {
		case out := <-done:
			return out, streamOf(t, j), iv.list()
		default:
		}
		var waiting []string
		for _, name := range iv.list() {
			if !released[name] {
				waiting = append(waiting, name)
			}
		}
		if len(waiting) == 0 {
			return <-done, streamOf(t, j), iv.list()
		}
		name := slices.Max(waiting)
		released[name] = true
		g.release(name)
	}
}

// TestReplayEveryPrefix records each scenario live, then resumes it from
// every record prefix that leaves no op pending, under a different release
// order; see checkEveryPrefix.
func TestReplayEveryPrefix(t *testing.T) { checkEveryPrefix(t, false) }

// TestReplayEveryPrefixWithPending resumes each scenario from every record
// prefix that leaves an op pending, which recovery handles at the frontier;
// see checkEveryPrefix.
func TestReplayEveryPrefixWithPending(t *testing.T) { checkEveryPrefix(t, true) }

// pendingOp is an op started in a prefix and not settled or abandoned there.
type pendingOp struct {
	ordinal int
	kind    string
	target  string
}

// pendingIn returns the ops pending at the end of records, by operation ID.
func pendingIn(t *testing.T, records []journal.Record) map[string]pendingOp {
	t.Helper()
	pending := map[string]pendingOp{}
	for _, r := range records {
		for _, e := range r.Events {
			switch e.Kind {
			case codeexec.KindOpStarted:
				p := payloadOf[codeexec.OpStarted](t, e)
				pending[e.OperationID] = pendingOp{ordinal: p.Ordinal, kind: p.Kind, target: p.Target}
			case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
				delete(pending, e.OperationID)
			}
		}
	}
	return pending
}

// settledTargets returns the targets of the ops records settle.
func settledTargets(t *testing.T, records []journal.Record) []string {
	t.Helper()
	targets := map[string]string{}
	var out []string
	for _, r := range records {
		for _, e := range r.Events {
			switch e.Kind {
			case codeexec.KindOpStarted:
				targets[e.OperationID] = payloadOf[codeexec.OpStarted](t, e).Target
			case codeexec.KindOpSettled:
				out = append(out, targets[e.OperationID])
			}
		}
	}
	return out
}

// opEvent returns the payload of the first event of kind for opID in
// records, and whether there is one.
func opEvent[T any](t *testing.T, records []journal.Record, kind, opID string) (T, bool) {
	t.Helper()
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind == kind && e.OperationID == opID {
				return payloadOf[T](t, e), true
			}
		}
	}
	var zero T
	return zero, false
}

// checkEveryPrefix records each scenario live, then resumes it from every
// record prefix P that leaves an op pending (withPending) or none, under a
// different release order. (a) The script observes P's deliveries exactly
// as live. (b) No tool started in P runs again; a classify call pending in
// P is retried once if P ends with the script running and the retry is
// launched, and abandoned, never retried, if the script had ended. (c) A
// tool call pending in P settles OPERATION_INTERRUPTED, which the script
// observes while running and which is reported in PendingAtEnd once it
// has ended. (d) A race whose winner settled in P is won by the same call.
// (e) Resuming the same prefix twice writes identical streams.
func checkEveryPrefix(t *testing.T, withPending bool) {
	for _, sc := range replayScenarios {
		t.Run(sc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var g gates
				var iv invocations
				j := newTestJournal()
				done := start(manifestScript(j, sc.source, stepClock(), sc.bindings(&g, &iv)...))
				synctest.Wait()
				sc.live(&g, j)
				live := <-done
				if live.err != nil {
					t.Fatalf("live run: %v", live.err)
				}
				records := j.records(t)
				liveTrace := consoleLines(live.r)
				var liveC struct{ First string }
				_ = json.Unmarshal(live.r.Completion, &liveC)
				endsAt := cmp.Or(sc.endsAt, len(records)-1)
				resumed := 0
				for k := 1; k < len(records); k++ {
					prefix := records[:k]
					pending := pendingIn(t, prefix)
					if (len(pending) > 0) != withPending {
						continue
					}
					resumed++
					ended := k >= endsAt
					first, stream, invoked := sc.resume(t, prefix)
					if first.err != nil {
						t.Fatalf("prefix %d: %v", k, first.err)
					}
					// (a) P's deliveries reach the script as they did live.
					n := deliveredIn(prefix)
					if got := consoleLines(first.r); len(got) < n || !slices.Equal(got[:n], liveTrace[:n]) {
						t.Fatalf("prefix %d: trace %q, live %q (first %d)", k, got, liveTrace, n)
					}
					// (b) No tool started in P is invoked again.
					for _, target := range startedTargets(t, prefix) {
						if target != "classify" && slices.Contains(invoked, target) {
							t.Fatalf("prefix %d: %s started in the prefix was invoked again (%q)", k, target, invoked)
						}
					}
					if len(pending) > 0 {
						rec, ok := opEvent[codeexec.Recovery](t, stream[k:k+1], codeexec.KindRecovery, "")
						if !ok || len(rec.Ops) != len(pending) {
							t.Fatalf("prefix %d: record %d is %q, want a recovery record for %d ops", k, k+1, eventKinds(stream[k:k+1]), len(pending))
						}
					}
					interrupted := false
					for opID, p := range pending {
						sum := first.r.Ops[p.ordinal-1]
						if p.kind == "classify" {
							retried, isRetry := opEvent[codeexec.OpStarted](t, stream[k:k+1], codeexec.KindOpStarted, opID)
							abandoned, _ := opEvent[codeexec.OpAbandoned](t, stream[k:], codeexec.KindOpAbandoned, opID)
							calls := 0
							for _, name := range invoked {
								if name == "classify" {
									calls++
								}
							}
							switch {
							case ended:
								if isRetry || calls != 0 || abandoned.Reason != codeexec.AbandonScriptEnded {
									t.Fatalf("prefix %d: classify after the script ended: retried %v, %d calls, abandoned %q", k, isRetry, calls, abandoned.Reason)
								}
							case !isRetry || retried.Attempt != 2:
								t.Fatalf("prefix %d: classify not retried with attempt 2: %+v", k, retried)
							case abandoned.Reason == codeexec.AbandonNotLaunched:
								// The recovery record ended the script before the
								// retry could launch.
								if calls != 0 {
									t.Fatalf("prefix %d: classify abandoned as not launched but invoked %d times", k, calls)
								}
							case calls != 1:
								t.Fatalf("prefix %d: classify retried %d times, want once", k, calls)
							}
							continue
						}
						// (c) A tool call pending in P is interrupted.
						if sum.Status != "settled_error" || sum.ErrorCode != "OPERATION_INTERRUPTED" {
							t.Fatalf("prefix %d: %s ended %s %s, want OPERATION_INTERRUPTED", k, p.target, sum.Status, sum.ErrorCode)
						}
						if ended && !slices.Contains(first.r.PendingAtEnd, sum) {
							t.Fatalf("prefix %d: %s missing from PendingAtEnd %+v", k, p.target, first.r.PendingAtEnd)
						}
						interrupted = interrupted || !ended
					}
					if interrupted && !slices.Contains(consoleLines(first.r), "rejected OPERATION_INTERRUPTED") {
						t.Fatalf("prefix %d: the script did not observe OPERATION_INTERRUPTED: %q", k, consoleLines(first.r))
					}
					// (d) A race whose winner settled in P has the same winner.
					if sc.name == "race" && slices.Contains(settledTargets(t, prefix), liveC.First) {
						if !slices.Contains(consoleLines(first.r), "first "+liveC.First) {
							t.Fatalf("prefix %d: race winner not %q: %q", k, liveC.First, consoleLines(first.r))
						}
					}
					if !reflect.DeepEqual(stream[:k], prefix) {
						t.Fatalf("prefix %d: resuming rewrote the prefix", k)
					}
					// (e) Resuming the same prefix again writes the same stream.
					second, again, _ := sc.resume(t, prefix)
					a, _ := json.Marshal(stream)
					b, _ := json.Marshal(again)
					if second.err != nil || string(a) != string(b) || !reflect.DeepEqual(first.r, second.r) {
						t.Fatalf("prefix %d: second resume differs:\n%s\n%s", k, a, b)
					}
					checkJSONGolden(t, "replay/"+sc.name, fmt.Sprintf("prefix_%d", k), streamGolden{Records: stream, Result: first.r})
				}
				if resumed == 0 && (withPending || sc.name != "terminal") {
					t.Fatal("no prefix to resume")
				}
			})
		})
	}
}

// forbiddenBindings fails the test if any binding is admitted or invoked.
func forbiddenBindings(t *testing.T, names ...string) []codeexec.Binding {
	var out []codeexec.Binding
	for _, name := range names {
		out = append(out, codeexec.Binding{
			Path: "tools." + name, Kind: "tool", Target: name,
			Admit: func(context.Context, json.RawMessage) (codeexec.Admission, error) {
				t.Errorf("%s admitted on a closed stream", name)
				return codeexec.Admission{}, errors.New("forbidden")
			},
			Call: func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
				t.Errorf("%s invoked on a closed stream", name)
				return codeexec.Outcome{}, errors.New("forbidden")
			},
		})
	}
	return out
}

// TestReplayFastPaths executes closed streams again: a completed stream
// returns its Result and a cancelled one its *CancelledError, without
// running the script (its first statement would invoke a forbidden
// binding) or invoking anything.
func TestReplayFastPaths(t *testing.T) {
	t.Run("completed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			const source = `const a = await tools.a({}); console.log("got", a.tool); return agent.complete(a);`
			done := start(manifestScript(j, source, stepClock(), gatedTool(&g, "a", false)))
			synctest.Wait()
			g.release("a")
			live := <-done
			if live.err != nil || !live.r.OK {
				t.Fatalf("live = %+v", live)
			}
			again := <-start(manifestScript(j, source, clockFrom(replayClockStart), forbiddenBindings(t, "a")...))
			if again.err != nil || !reflect.DeepEqual(again.r, live.r) {
				t.Fatalf("completed stream returned %+v, want %+v", again, live)
			}
		})
	})
	t.Run("cancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var g gates
			j := newTestJournal()
			cancel := make(chan codeexec.CancelRequest, 1)
			const source = `await Promise.all([tools.a({}), tools.w({})]); return agent.complete(1);`
			s := manifestScript(j, source, stepClock(), gatedTool(&g, "a", false), gatedTool(&g, "w", true))
			s.Cancel = cancel
			done := start(s)
			synctest.Wait()
			g.release("a")
			cancel <- codeexec.CancelRequest{GraceDeadline: time.Now().Add(100 * time.Millisecond)}
			live := <-done
			var liveErr *codeexec.CancelledError
			if !errors.As(live.err, &liveErr) || len(liveErr.Unsettled) != 1 {
				t.Fatalf("live = %+v", live)
			}
			again := <-start(manifestScript(j, source, clockFrom(replayClockStart), forbiddenBindings(t, "a", "w")...))
			var ce *codeexec.CancelledError
			if !errors.As(again.err, &ce) || !reflect.DeepEqual(ce.Unsettled, liveErr.Unsettled) {
				t.Fatalf("cancelled stream returned %v, want %v", again.err, live.err)
			}
			g.release("w")
		})
	})
}

// divergenceSource is the script the divergence and swap tests replay:
// one call, then two in parallel.
const divergenceSource = logDelivery + `const a = await log(tools.a({n: 1}));
const [b, c] = await Promise.all([log(tools.b({})), log(tools.c({}))]);
return agent.complete([a.tool, b.tool, c.tool]);`

// immediateTool returns at once what gatedTool returns once released.
func immediateTool(name string) codeexec.Binding {
	return codeexec.Binding{
		Path: "tools." + name, Kind: "tool", Target: name,
		Call: func(ctx context.Context, _ json.RawMessage) (codeexec.Outcome, error) {
			return codeexec.Outcome{Text: fmt.Sprintf(`{"tool":%q,"op":%q}`, name, codeexec.OperationID(ctx))}, nil
		},
	}
}

func immediateTools(names ...string) []codeexec.Binding {
	var out []codeexec.Binding
	for _, name := range names {
		out = append(out, immediateTool(name))
	}
	return out
}

// divergenceStream records divergenceSource live, releasing a, b and c one
// at a time: [start 1] [settle 1] [start 2, start 3] [settle 2]
// [settle 3] [completed].
func divergenceStream(t *testing.T) []journal.Record {
	t.Helper()
	var records []journal.Record
	synctest.Test(t, func(t *testing.T) {
		var g gates
		j := newTestJournal()
		done := start(manifestScript(j, divergenceSource, stepClock(),
			gatedTool(&g, "a", false), gatedTool(&g, "b", false), gatedTool(&g, "c", false)))
		synctest.Wait()
		g.release("a", "b", "c")
		if out := <-done; out.err != nil || !out.r.OK {
			t.Fatalf("live = %+v", out)
		}
		records = j.records(t)
	})
	want := [][]string{
		{"code.op.started.v1 case-42.coord/t3#1"},
		{"code.op.settled.v1 case-42.coord/t3#1"},
		{"code.op.started.v1 case-42.coord/t3#2", "code.op.started.v1 case-42.coord/t3#3"},
		{"code.op.settled.v1 case-42.coord/t3#2"},
		{"code.op.settled.v1 case-42.coord/t3#3"},
		{"code.completed.v1 "},
	}
	if got := eventKinds(records); !reflect.DeepEqual(got, want) {
		t.Fatalf("stream = %q, want %q", got, want)
	}
	return records
}

// cloneRecords deep-copies records so a case can edit them.
func cloneRecords(records []journal.Record) []journal.Record {
	out := make([]journal.Record, len(records))
	for i, r := range records {
		r.Events = slices.Clone(r.Events)
		out[i] = r
	}
	return out
}

// edited returns e with its payload decoded, changed by edit and encoded.
func edited(t *testing.T, e journal.Event, edit func(map[string]any)) journal.Event {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatal(err)
	}
	edit(p)
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	e.Payload = b
	return e
}

func event(t *testing.T, kind, opID string, at time.Time, payload any) journal.Event {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Event{Kind: kind, OperationID: opID, At: at, Payload: b}
}

// TestReplayDivergence edits a recorded stream into histories the script
// cannot produce; each is refused at the record that departs from it. A
// stream ending in code.completed is returned without replay, so the edited
// streams end before it, as an interrupted run's would.
func TestReplayDivergence(t *testing.T) {
	base := divergenceStream(t)
	at := base[len(base)-1].Events[0].At
	cases := []struct {
		name   string
		edit   func(r []journal.Record) []journal.Record
		record uint64
	}{
		{"changed args hash", func(r []journal.Record) []journal.Record {
			r[0].Events[0] = edited(t, r[0].Events[0], func(p map[string]any) { p["argsHash"] = "sha256:00" })
			return r[:5]
		}, 1},
		{"start set differs from dequeue set", func(r []journal.Record) []journal.Record {
			r[2].Events = r[2].Events[:1]
			return r[:5]
		}, 3},
		{"settled for an op started in the same record", func(r []journal.Record) []journal.Record {
			r[2].Events = append(r[2].Events, r[3].Events[0])
			return slices.Delete(r[:5], 3, 4)
		}, 3},
		{"settled for an op not pending", func(r []journal.Record) []journal.Record {
			r[3].Events = append(r[3].Events, r[1].Events[0])
			return r[:5]
		}, 4},
		{"start after the script ended", func(r []journal.Record) []journal.Record {
			r[5] = journal.Record{Events: []journal.Event{event(t, codeexec.KindOpStarted, testExecID+"#4", at, codeexec.OpStarted{
				Ordinal: 4, Kind: "tool", Target: "a", ArgsHash: "sha256:00", Attempt: 1,
			})}}
			return r
		}, 6},
		{"terminal record contradicts the latch", func(r []journal.Record) []journal.Record {
			r[5] = journal.Record{Events: []journal.Event{event(t, codeexec.KindOpAbandoned, testExecID+"#3", at, codeexec.OpAbandoned{
				Ordinal: 3, Reason: codeexec.AbandonScriptEnded,
			})}}
			return r
		}, 6},
		{"different final result", func(r []journal.Record) []journal.Record {
			r[5].Events[0] = edited(t, r[5].Events[0], func(p map[string]any) { p["console"] = "something else" })
			// A trailing record keeps the completed-stream fast path from
			// returning the edited result unchecked.
			return append(r, journal.Record{Events: r[0].Events})
		}, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := seeded(t, tc.edit(cloneRecords(base)))
			_, err := codeexec.Execute(executeContext(t), manifestScript(j, divergenceSource, clockFrom(replayClockStart), immediateTools("a", "b", "c")...))
			var re *codeexec.ReplayError
			if !errors.As(err, &re) || re.Code != codeexec.ReplayDiverged || re.Record != tc.record || re.Detail == "" {
				t.Fatalf("err = %v, want %s at record %d", err, codeexec.ReplayDiverged, tc.record)
			}
		})
	}
}

// TestReplayIncompatible refuses a stream whose manifest records another
// host API, engine or catalog.
func TestReplayIncompatible(t *testing.T) {
	base := divergenceStream(t)
	prefix := base[:2]
	cases := []struct {
		name string
		edit func(s *codeexec.Script)
	}{
		{"host API version", func(s *codeexec.Script) { s.Manifest.HostAPIVersion = "cm-0" }},
		{"QuickJS version", func(s *codeexec.Script) { s.Manifest.QuickJSVersion = "v0.0.0-other" }},
		{"catalog hash", func(s *codeexec.Script) {
			s.Bindings = append(s.Bindings, immediateTool("extra"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var iv invocations
			var bindings []codeexec.Binding
			for _, b := range immediateTools("a", "b", "c") {
				bindings = append(bindings, recorded(b, b.Target, &iv))
			}
			s := manifestScript(seeded(t, prefix), divergenceSource, clockFrom(replayClockStart), bindings...)
			tc.edit(&s)
			_, err := codeexec.Execute(executeContext(t), s)
			var re *codeexec.ReplayError
			if !errors.As(err, &re) || re.Code != codeexec.ReplayIncompatible {
				t.Fatalf("err = %v, want %s", err, codeexec.ReplayIncompatible)
			}
			if got := iv.list(); len(got) != 0 {
				t.Fatalf("invoked %q", got)
			}
		})
	}
}

// TestReplayValidSwap replays a history in which b and c settled together
// in either order: both are valid, and the script observes each order.
func TestReplayValidSwap(t *testing.T) {
	base := divergenceStream(t)
	for _, tc := range []struct {
		name  string
		order []int
		trace []string
	}{
		{"recorded order", []int{3, 4}, []string{"got a", "got b", "got c"}},
		{"swapped", []int{4, 3}, []string{"got a", "got c", "got b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := cloneRecords(base[:3])
			merged := journal.Record{}
			for _, i := range tc.order {
				merged.Events = append(merged.Events, base[i].Events...)
			}
			records = append(records, merged)
			j := seeded(t, records)
			r, err := codeexec.Execute(executeContext(t), manifestScript(j, divergenceSource, clockFrom(replayClockStart), immediateTools("a", "b", "c")...))
			if err != nil || !r.OK || string(r.Completion) != `["a","b","c"]` {
				t.Fatalf("result = %+v, %v", r, err)
			}
			if got := consoleLines(r); !slices.Equal(got, tc.trace) {
				t.Fatalf("trace = %q, want %q", got, tc.trace)
			}
			if kinds := eventKinds(streamOf(t, j)); len(kinds) != 5 || kinds[4][0] != codeexec.KindCodeCompleted+" " {
				t.Fatalf("stream = %q", kinds)
			}
		})
	}
}

// deadlineSource is the script the deadline replay tests resume: two
// calls in sequence, each delivery logged.
const deadlineSource = logDelivery + `await log(tools.a({}));
await log(tools.b({}));
return agent.complete(1);`

// TestReplayIgnoresWallClock resumes a no-pending prefix of deadlineSource
// under its unchanged manifest. Replaying the prefix never consults wall
// time; the manifest deadline applies once the run continues live, which
// includes the continuation of the prefix's last outcome: the live run
// never provably finished it, so past the deadline it does not run.
func TestReplayIgnoresWallClock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
	}{
		{"deadline passed", 2 * time.Minute},
		{"deadline ahead", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deadline := time.Now().Add(time.Minute)
				live := newTestJournal()
				s := manifestScript(live, deadlineSource, stepClock(), immediateTools("a", "b")...)
				s.Manifest.Deadline = deadline
				if out := <-start(s); out.err != nil || !out.r.OK {
					t.Fatalf("live = %+v", out)
				}
				prefix := live.records(t)[:2]
				time.Sleep(tc.elapsed)

				var iv invocations
				var bindings []codeexec.Binding
				for _, b := range immediateTools("a", "b") {
					bindings = append(bindings, recorded(b, b.Target, &iv))
				}
				j := seeded(t, prefix)
				resumed := manifestScript(j, deadlineSource, clockFrom(replayClockStart), bindings...)
				resumed.Manifest.Deadline = deadline
				out := <-start(resumed)
				if out.err != nil {
					t.Fatalf("resume: %v", out.err)
				}
				kinds := eventKinds(streamOf(t, j))
				if tc.elapsed == 0 {
					if got := consoleLines(out.r); len(got) == 0 || got[0] != "got a" {
						t.Fatalf("trace = %q, want the prefix's delivery first", got)
					}
					if !out.r.OK || string(out.r.Completion) != "1" || !slices.Equal(iv.list(), []string{"b"}) {
						t.Fatalf("result = %+v, invoked %q", out.r, iv.list())
					}
					return
				}
				if out.r.OK || out.r.Error != "script timed out" {
					t.Fatalf("result = %+v, want a deadline expiry", out.r)
				}
				if got := consoleLines(out.r); len(got) != 0 {
					t.Fatalf("trace = %q, want the unfinished continuation not run past the deadline", got)
				}
				if got := iv.list(); len(got) != 0 {
					t.Fatalf("invoked %q after the deadline", got)
				}
				want := append(eventKinds(prefix), []string{codeexec.KindCodeCompleted + " "})
				if !reflect.DeepEqual(kinds, want) {
					t.Fatalf("stream = %q, want %q", kinds, want)
				}
			})
		})
	}
}

// deniedTool is a binding whose admission always fails.
func deniedTool(name string) codeexec.Binding {
	b := immediateTool(name)
	b.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		return codeexec.Admission{}, errors.New("denied")
	}
	return b
}

// TestReplayRequiresSameRecordCompletion drops code.completed from the
// terminal record that leaves no launched op unresolved: the live run
// always writes completion in that record, so the edited history
// diverges there.
func TestReplayRequiresSameRecordCompletion(t *testing.T) {
	cases := []struct {
		name     string
		source   string
		bindings func(g *gates) []codeexec.Binding
		release  []string
		want     [][]string
	}{
		{
			name:   "cleanup empties the terminal wait",
			source: `await Promise.all([tools.a({}), tools.b({})]); return agent.complete(1);`,
			bindings: func(g *gates) []codeexec.Binding {
				return []codeexec.Binding{gatedTool(g, "a", false), deniedTool("b")}
			},
			want: [][]string{
				{"code.op.started.v1 case-42.coord/t3#1", "code.op.denied.v1 case-42.coord/t3#2"},
				{"code.op.abandoned.v1 case-42.coord/t3#1", "code.completed.v1 "},
			},
		},
		{
			name:   "final settlement empties the terminal wait",
			source: `tools.a({}); await tools.fast({}); return agent.complete(1);`,
			bindings: func(g *gates) []codeexec.Binding {
				return []codeexec.Binding{gatedTool(g, "a", false), immediateTool("fast")}
			},
			release: []string{"a"},
			want: [][]string{
				{"code.op.started.v1 case-42.coord/t3#1", "code.op.started.v1 case-42.coord/t3#2"},
				{"code.op.settled.v1 case-42.coord/t3#2"},
				{"code.op.settled.v1 case-42.coord/t3#1", "code.completed.v1 "},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var records []journal.Record
			synctest.Test(t, func(t *testing.T) {
				var g gates
				live := newTestJournal()
				done := start(manifestScript(live, tc.source, stepClock(), tc.bindings(&g)...))
				synctest.Wait()
				g.release(tc.release...)
				if out := <-done; out.err != nil {
					t.Fatalf("live = %+v", out)
				}
				records = live.records(t)
			})
			if got := eventKinds(records); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("stream = %q, want %q", got, tc.want)
			}
			edited := cloneRecords(records)
			last := &edited[len(edited)-1]
			last.Events = last.Events[:len(last.Events)-1]
			var iv invocations
			var bindings []codeexec.Binding
			for _, b := range tc.bindings(&gates{}) {
				bindings = append(bindings, recorded(b, b.Target, &iv))
			}
			_, err := codeexec.Execute(executeContext(t), manifestScript(seeded(t, edited), tc.source, clockFrom(replayClockStart), bindings...))
			var re *codeexec.ReplayError
			if !errors.As(err, &re) || re.Code != codeexec.ReplayDiverged || re.Record != uint64(len(edited)) {
				t.Fatalf("err = %v, want %s at record %d", err, codeexec.ReplayDiverged, len(edited))
			}
			if got := iv.list(); len(got) != 0 {
				t.Fatalf("invoked %q", got)
			}
		})
	}
}
