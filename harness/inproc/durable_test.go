package inproc_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/codemode"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// journalLedger recomputes an execution's ledger from its journal alone, as
// spec §3.5 defines it: every admitted model attempt and every admitted
// script op attempt counts one call, charged its recorded charge, or its
// reservation when no event charged it.
func journalLedger(t *testing.T, j journal.Journal, id string) (units int64, calls int) {
	t.Helper()
	ctx := context.Background()
	sessionRecs, err := j.Range(ctx, id+"/session", 0, 0)
	if err != nil {
		t.Fatalf("Range session: %v", err)
	}
	model := map[string]*[2]int64{} // op -> {reservation, charge or -1}
	var order []string
	var codeIDs []string
	for _, r := range sessionRecs {
		for _, e := range r.Events {
			switch e.Kind {
			case kindRequested:
				p := decode[inproc.ModelRequested](t, e)
				model[e.OperationID] = &[2]int64{p.Reservation, -1}
				order = append(order, e.OperationID)
				calls++
			case kindCommitted:
				if m := model[e.OperationID]; m != nil {
					m[1] = decode[inproc.ModelCommitted](t, e).Charge.Units
				}
			case kindCodeStarted:
				codeIDs = append(codeIDs, decode[inproc.CodeStarted](t, e).CodeExecutionID)
			}
		}
	}
	for _, op := range order {
		if m := model[op]; m[1] >= 0 {
			units += m[1]
		} else {
			units += m[0]
		}
	}
	for _, cid := range codeIDs {
		recs, err := j.Range(ctx, cid+"/code", 0, 0)
		if err != nil {
			t.Fatalf("Range code: %v", err)
		}
		type attempt struct {
			reservation int64
			charge      *int64
		}
		var finished []attempt
		current := map[int]*attempt{}
		chargeOf := func(ordinal int, c *int64) {
			if a := current[ordinal]; a != nil && a.charge == nil && c != nil {
				a.charge = c
			}
		}
		for _, r := range recs {
			for _, e := range r.Events {
				switch e.Kind {
				case codeexec.KindOpStarted:
					p := decode[codeexec.OpStarted](t, e)
					if a := current[p.Ordinal]; a != nil {
						finished = append(finished, *a)
						delete(current, p.Ordinal)
					}
					if p.Reservation != nil {
						calls++
						current[p.Ordinal] = &attempt{reservation: *p.Reservation}
					}
				case codeexec.KindOpSettled:
					p := decode[codeexec.OpSettled](t, e)
					chargeOf(p.Ordinal, p.Charge)
				case codeexec.KindOpAbandoned:
					p := decode[codeexec.OpAbandoned](t, e)
					chargeOf(p.Ordinal, p.Charge)
				case codeexec.KindCodeCancelled:
					for _, c := range decode[codeexec.CodeCancelled](t, e).Charges {
						chargeOf(c.Ordinal, &c.Charge)
					}
				}
			}
		}
		for _, a := range current {
			finished = append(finished, *a)
		}
		for _, a := range finished {
			if a.charge != nil {
				units += *a.charge
			} else {
				units += a.reservation
			}
		}
	}
	return units, calls
}

// codeEvents returns the events of a code stream, in order.
func codeEvents(t *testing.T, j journal.Journal, codeExecutionID string) []journal.Event {
	t.Helper()
	recs, err := j.Range(context.Background(), codeExecutionID+"/code", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	var out []journal.Event
	for _, r := range recs {
		out = append(out, r.Events...)
	}
	return out
}

// eventKinds joins the kinds of events.
func eventKinds(events []journal.Event) string {
	ks := make([]string, len(events))
	for i, e := range events {
		ks[i] = e.Kind
	}
	return strings.Join(ks, ",")
}

// closeWhen closes h once ready is signalled, as a crash would stop the
// process, and waits for e to report ErrClosed.
func closeWhen(t *testing.T, h *inproc.Harness, e harness.Execution, what string, ready <-chan struct{}) {
	t.Helper()
	waitFor(t, what, ready)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := wait(t, e); err == nil {
		t.Fatal("execution finished despite Close")
	}
}

// TestRestoreFromJournal restarts a harness in the same process, sharing
// one budget tree, while its script waits on a tool after a classify call
// settled. The resumed execution's ledger must equal the figures rebuilt
// from the journal: the classify charge is kept, and nothing is counted
// twice.
func TestRestoreFromJournal(t *testing.T) {
	deploy := newBlockingTool(t)
	code := `const r = await classify({state: "s", questions: {review: {type: "noul", instructions: "Review?"}}});
let d;
try { d = await tools.deploy({}); } catch (e) { d = e.code; }
return agent.complete({review: r.answers.review.noul, deploy: d});`
	f := newFixture(newCompleter(script("call_1", code)))
	f.cfg.Catalog = newCatalog(t, deploy.tool())
	decider := &countingDecider{}
	f.cfg.Decider = decider
	f.cfg.Accounting = fixedDecisionEstimate{Accounting: f.cfg.Accounting, units: 5000}
	tree := budget.NewTree(budget.Limits{})
	f.cfg.Budget = tree
	id := "restore-ledger"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}

	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeWhen(t, h, e, "the deploy call", deploy.started)
	before, beforeCalls := tree.Usage(id)

	e, err = f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"review":1,"deploy":"OPERATION_INTERRUPTED"}` {
		t.Fatalf("output = %s, want the interrupted deploy reported", result.Output)
	}
	if n := decider.calls.Load(); n != 1 {
		t.Fatalf("decider calls = %d, want 1: a settled classify is replayed, not re-run", n)
	}
	wantUnits, wantCalls := journalLedger(t, f.journal, id)
	charged, calls := tree.Usage(id)
	if charged != wantUnits || calls != wantCalls {
		t.Fatalf("tree usage after resume = (%d, %d), journal ledger = (%d, %d); before the restart (%d, %d)", charged, calls, wantUnits, wantCalls, before, beforeCalls)
	}
	// One model call and one classify call, the classify charged its
	// reported 22 tokens.
	if wantCalls != 2 || charged != before {
		t.Fatalf("ledger = (%d, %d), want 2 calls and the pre-restart charge %d", charged, calls, before)
	}
	if units, _ := tree.Total(); units != charged {
		t.Fatalf("tree total %d != charged %d: a reservation was never finished", units, charged)
	}
}

// TestCatalogChangedOnResume resumes a script under a different catalog. The
// turn's code stream cannot be replayed, so the turn becomes a script_error
// with fixed feedback, the interrupted tool is not run again, and the next
// turn's script runs on the current catalog.
func TestCatalogChangedOnResume(t *testing.T) {
	deploy := newBlockingTool(t)
	var deploys atomic.Int32
	deployTool := deploy.tool()
	inner := deployTool.fn
	deployTool.fn = func(ctx context.Context, args json.RawMessage) (string, error) {
		deploys.Add(1)
		return inner(ctx, args)
	}
	f := newFixture(newCompleter(
		script("call_1", `return await tools.deploy({})`),
		script("call_2", `return agent.complete(await tools.search({q: "z"}))`),
	))
	f.cfg.Catalog = newCatalog(t, deployTool)
	id := "catalog-changed"
	req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 2})
	req.Tools = harness.ToolGrant{All: true}

	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeWhen(t, h, e, "the deploy call", deploy.started)

	f.cfg.Catalog = newCatalog(t, deployTool, searchTool())
	e, err = f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"hits":["svc-z"]}` {
		t.Fatalf("output = %s", result.Output)
	}
	if n := deploys.Load(); n != 1 {
		t.Fatalf("deploy invocations = %d, want 1", n)
	}
	ts := turns(t, f, id)
	if len(ts) != 1 {
		t.Fatalf("committed turns = %d, want 1", len(ts))
	}
	if ts[0].Kind != "script_error" || !ts[0].IsError || ts[0].Feedback != "tools changed during a restart; some calls may already have run" {
		t.Fatalf("turn 1 = %+v, want the replay-incompatible script_error", ts[0])
	}
	started := f.events(t, id, kindCodeStarted)
	first, second := decode[inproc.CodeStarted](t, started[0]), decode[inproc.CodeStarted](t, started[1])
	if first.CatalogHash == second.CatalogHash {
		t.Fatal("turn 2 recorded the old catalog hash")
	}
	if got := eventKinds(codeEvents(t, f.journal, first.CodeExecutionID)); got != codeexec.KindOpStarted {
		t.Fatalf("turn 1 code stream = %s, want only the interrupted start", got)
	}
	checkGolden(t, f, id, result, err)
}

// TestToolEffectsChangedOnResume resumes a script whose undeclared deploy
// call was running when the process stopped, under a catalog in which deploy
// now declares itself read-only. The effects the turn started with are
// pinned in its manifest, so the call is not retried under the new claim:
// the turn becomes the replay-incompatible script_error, deploy runs once,
// and the next turn runs under the current effects.
func TestToolEffectsChangedOnResume(t *testing.T) {
	deploy := newBlockingTool(t)
	var deploys atomic.Int32
	deployTool := deploy.tool()
	inner := deployTool.fn
	deployTool.fn = func(ctx context.Context, args json.RawMessage) (string, error) {
		deploys.Add(1)
		return inner(ctx, args)
	}
	f := newFixture(newCompleter(
		script("call_1", `return await tools.deploy({})`),
		script("call_2", `return agent.complete("next turn")`),
	))
	f.cfg.Catalog = newCatalog(t, deployTool)
	id := "effects-changed"
	req := request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 2})
	req.Tools = harness.ToolGrant{All: true}

	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeWhen(t, h, e, "the deploy call", deploy.started)

	f.cfg.Catalog = newCatalog(t, core.WithEffects(deployTool, core.ToolEffects{ReadOnly: true}))
	e, err = f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `"next turn"` {
		t.Fatalf("output = %s", result.Output)
	}
	if n := deploys.Load(); n != 1 {
		t.Fatalf("deploy invocations = %d, want 1", n)
	}
	ts := turns(t, f, id)
	if len(ts) != 1 || ts[0].Kind != "script_error" || ts[0].Feedback != "tools changed during a restart; some calls may already have run" {
		t.Fatalf("turns = %+v, want the replay-incompatible script_error", ts)
	}
	started := f.events(t, id, kindCodeStarted)
	first := decode[inproc.CodeStarted](t, started[0])
	if got := eventKinds(codeEvents(t, f.journal, first.CodeExecutionID)); got != codeexec.KindOpStarted {
		t.Fatalf("turn 1 code stream = %s, want only the interrupted start", got)
	}
	checkGolden(t, f, id, result, err)
}

// blockingDecider blocks every decision until released, ignoring its
// context, so a classify call stays unsettled through a cancel.
type blockingDecider struct {
	started chan struct{}
	release chan struct{}
}

func (d *blockingDecider) Decide(context.Context, core.DecisionInput) (core.DecisionResult, error) {
	d.started <- struct{}{}
	<-d.release
	return core.DecisionResult{}, context.Canceled
}

// TestCancelCrashRecoveryNoVM resumes and cancels executions whose cancel
// was journaled while a script ran, but whose code stream a crash left
// open. Neither path runs the script: the open stream gets code.cancelled
// listing every started op without an outcome, with the classify call's
// reservation as its charge, and agent.cancelled reports those ops.
func TestCancelCrashRecoveryNoVM(t *testing.T) {
	deploy := newBlockingTool(t)
	decider := &blockingDecider{started: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(decider.release) })
	code := `const d = tools.deploy({});
const c = classify({state: "s", questions: {review: {type: "noul", instructions: "Review?"}}});
return await Promise.all([d, c]);`
	live := newFixture(newCompleter(script("call_1", code)))
	live.cfg.Catalog = newCatalog(t, deploy.tool())
	live.cfg.Decider = decider
	live.cfg.Accounting = fixedDecisionEstimate{Accounting: live.cfg.Accounting, units: 5000}
	live.cfg.CancelGrace = time.Millisecond
	id := "cancel-no-vm"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}
	h := live.harness(t)
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the deploy call", deploy.started)
	waitFor(t, "the classify call", decider.started)
	if err := h.Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := wait(t, e); err == nil {
		t.Fatal("cancelled execution succeeded")
	}
	liveCancelled := decode[inproc.Cancelled](t, live.events(t, id, kindCancelled)[0])
	codeID := id + "/t1"

	// crashed rebuilds the journal a crash just before code.cancelled
	// would have left: the session through cancel_requested and the code
	// stream without its last record.
	crashed := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(newCompleter())
		f.cfg.Catalog = live.cfg.Catalog
		f.cfg.Decider = &countingDecider{}
		f.cfg.Accounting = live.cfg.Accounting
		copySession(t, live.journal, f.journal, id, kindCancelRequested)
		recs, err := live.journal.Range(context.Background(), codeID+"/code", 0, 0)
		if err != nil || len(recs) < 2 {
			t.Fatalf("live code stream = %d records, %v", len(recs), err)
		}
		if last := recs[len(recs)-1].Events; last[len(last)-1].Kind != codeexec.KindCodeCancelled {
			t.Fatalf("live code stream ends with %s", last[len(last)-1].Kind)
		}
		for _, r := range recs[:len(recs)-1] {
			if _, err := f.journal.Append(context.Background(), codeID+"/code", r.Seq-1, r.Events); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		return f
	}
	check := func(t *testing.T, f *fixture, err error) {
		t.Helper()
		wantCode(t, err, harness.CodeCancelled)
		events := codeEvents(t, f.journal, codeID)
		last := events[len(events)-1]
		if last.Kind != codeexec.KindCodeCancelled {
			t.Fatalf("code stream = %s, want it closed by code.cancelled without replay", eventKinds(events))
		}
		for _, ev := range events {
			if ev.Kind == codeexec.KindRecovery {
				t.Fatalf("code stream = %s: the script was replayed", eventKinds(events))
			}
		}
		cc := decode[codeexec.CodeCancelled](t, last)
		if len(cc.Unsettled) != 2 || cc.Unsettled[0].Target != "deploy" || cc.Unsettled[1].Kind != "classify" ||
			len(cc.Charges) != 1 || cc.Charges[0] != (codeexec.OpCharge{Ordinal: 2, Charge: 5000}) {
			t.Fatalf("code.cancelled = %+v, want deploy and classify unsettled, classify charged its reservation", cc)
		}
		got := decode[inproc.Cancelled](t, f.events(t, id, kindCancelled)[0])
		if len(got.UncertainOps) != 2 || got.UncertainOps[0] != liveCancelled.UncertainOps[0] || got.UncertainOps[1] != liveCancelled.UncertainOps[1] {
			t.Fatalf("uncertain ops = %+v, live run reported %+v", got.UncertainOps, liveCancelled.UncertainOps)
		}
		if n := len(f.completer.Requests()); n != 0 {
			t.Fatalf("model requests = %d, want 0", n)
		}
		st, stErr := f.harness(t).Status(context.Background(), id)
		if stErr != nil || st.State != harness.StateCancelled || len(st.UncertainOps) != 2 {
			t.Fatalf("Status = %+v, %v; want CANCELLED with two uncertain ops", st, stErr)
		}
	}

	t.Run("resume", func(t *testing.T) {
		f := crashed(t)
		e, err := f.harness(t).Resume(context.Background(), id)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		_, err = wait(t, e)
		check(t, f, err)
	})

	t.Run("cancel_without_owner", func(t *testing.T) {
		f := crashed(t)
		if err := f.harness(t).Cancel(context.Background(), id, "again"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		e, err := f.harness(t).Resume(context.Background(), id)
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		_, err = wait(t, e)
		check(t, f, err)
	})
}

// TestReplayDivergedFailsExecution resumes a script whose code stream this
// build cannot have produced. Divergence under an unchanged build is a
// determinism bug, so the execution fails rather than hiding it, and the
// tool is not run again.
func TestReplayDivergedFailsExecution(t *testing.T) {
	deploy := newBlockingTool(t)
	var deploys atomic.Int32
	deployTool := deploy.tool()
	inner := deployTool.fn
	deployTool.fn = func(ctx context.Context, args json.RawMessage) (string, error) {
		deploys.Add(1)
		return inner(ctx, args)
	}
	live := newFixture(newCompleter(script("call_1", `return await tools.deploy({q: "v1"})`)))
	live.cfg.Catalog = newCatalog(t, deployTool)
	id := "replay-diverged"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}
	h, err := inproc.New(live.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeWhen(t, h, e, "the deploy call", deploy.started)

	// The journaled start records different arguments than the script
	// passes.
	resumed := newFixture(newCompleter())
	resumed.cfg.Catalog = live.cfg.Catalog
	copySession(t, live.journal, resumed.journal, id, kindCodeStarted)
	events := codeEvents(t, live.journal, id+"/t1")
	if len(events) != 1 || events[0].Kind != codeexec.KindOpStarted {
		t.Fatalf("live code stream = %s", eventKinds(events))
	}
	started := decode[codeexec.OpStarted](t, events[0])
	started.ArgsHash = "sha256:" + strings.Repeat("0", 64)
	events[0].Payload, _ = json.Marshal(started)
	if _, err := resumed.journal.Append(context.Background(), id+"/t1/code", 0, events); err != nil {
		t.Fatalf("Append: %v", err)
	}
	e, err = resumed.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeReplayDiverged)
	if n := deploys.Load(); n != 1 {
		t.Fatalf("deploy invocations = %d, want 1", n)
	}
}

// TestNewRejectsInvalidRuntimeLimits refuses a host configuration whose
// script limits codemode would reject, before any execution is admitted
// and pins them in a manifest.
func TestNewRejectsInvalidRuntimeLimits(t *testing.T) {
	f := newFixture(newCompleter())
	f.cfg.Runtime = codemode.RuntimeLimits{MaxConcurrent: -1}
	if _, err := inproc.New(f.cfg); err == nil {
		t.Fatal("New accepted negative runtime limits")
	}
}

// TestInvalidPinnedManifestFails resumes an execution whose journaled
// manifest pins runtime limits codemode rejects. Every attempt would fail
// the same way, so the execution fails with INTERNAL_ERROR instead of
// staying INTERRUPTED, even under a corrected host configuration.
func TestInvalidPinnedManifestFails(t *testing.T) {
	live := newFixture(newCompleter(script("call_1", `return agent.complete("done")`)))
	id := "invalid-manifest"
	if _, err := runToEnd(t, live, request(id, harness.Limits{MaxTurns: 3})); err != nil {
		t.Fatalf("live run: %v", err)
	}

	// The journal a crash right after agent.code.started leaves, with the
	// manifest pinning a negative concurrency limit.
	f := newFixture(newCompleter())
	recs, err := live.journal.Range(context.Background(), id+"/session", 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	pinned := false
	for _, r := range recs {
		events := slices.Clone(r.Events)
		for i, e := range events {
			if e.Kind == kindCodeStarted {
				cs := decode[inproc.CodeStarted](t, e)
				cs.Limits.MaxConcurrent = -1
				events[i].Payload, _ = json.Marshal(cs)
				events = events[:i+1]
				pinned = true
				break
			}
		}
		if _, err := f.journal.Append(context.Background(), id+"/session", r.Seq-1, events); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if pinned {
			break
		}
	}
	if !pinned {
		t.Fatal("live run journaled no agent.code.started")
	}

	e, err := f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeInternal)
	st, err := f.harness(t).Status(context.Background(), id)
	if err != nil || st.State != harness.StateFailed {
		t.Fatalf("Status = %+v, %v; want FAILED", st, err)
	}
}

// TestOwnerlessCancelRestoresLedger interrupts a script holding a model
// charge and a classify charge, then cancels it from a fresh harness on a
// fresh shared tree, as after a process restart. Neither the ownerless
// Cancel nor a later Resume of the now terminal execution runs anything,
// yet both must leave the tree holding the charges rebuilt from the
// journal, so they still constrain admissions on that tree.
func TestOwnerlessCancelRestoresLedger(t *testing.T) {
	deploy := newBlockingTool(t)
	code := `const r = await classify({state: "s", questions: {review: {type: "noul", instructions: "Review?"}}});
return agent.complete({review: r.answers.review.noul, deploy: await tools.deploy({})});`
	f := newFixture(newCompleter(script("call_1", code)))
	f.cfg.Catalog = newCatalog(t, deploy.tool())
	f.cfg.Decider = &countingDecider{}
	f.cfg.Accounting = fixedDecisionEstimate{Accounting: f.cfg.Accounting, units: 5000}
	f.cfg.Budget = budget.NewTree(budget.Limits{})
	id := "ownerless-cancel-ledger"
	req := request(id, harness.Limits{MaxTurns: 5})
	req.Tools = harness.ToolGrant{All: true}

	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e, err := h.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	closeWhen(t, h, e, "the deploy call", deploy.started)
	beforeUnits, beforeCalls := f.cfg.Budget.Usage(id)
	if beforeCalls != 2 {
		t.Fatalf("interrupted ledger = (%d, %d), want a model call and a classify call", beforeUnits, beforeCalls)
	}

	wantLedger := func(t *testing.T, tree *budget.Tree, when string) {
		t.Helper()
		units, calls := journalLedger(t, f.journal, id)
		charged, treeCalls := tree.Usage(id)
		if charged != units || treeCalls != calls {
			t.Fatalf("%s: tree = (%d, %d), journal ledger = (%d, %d)", when, charged, treeCalls, units, calls)
		}
		if charged < beforeUnits || treeCalls != beforeCalls {
			t.Fatalf("%s: tree = (%d, %d), lost charges held before the restart (%d, %d)", when, charged, treeCalls, beforeUnits, beforeCalls)
		}
	}

	f.cfg.Budget = budget.NewTree(budget.Limits{})
	if err := f.harness(t).Cancel(context.Background(), id, "stop"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	wantLedger(t, f.cfg.Budget, "after ownerless Cancel")

	f.cfg.Budget = budget.NewTree(budget.Limits{})
	e, err = f.harness(t).Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	wantCode(t, err, harness.CodeCancelled)
	wantLedger(t, f.cfg.Budget, "after Resume of the cancelled execution")
}
