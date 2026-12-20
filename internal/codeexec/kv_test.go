package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
	"github.com/nickethier/agentkit/state"
)

// kvScope is the scope every kv test opens.
const kvScope = "session-1"

func newKV(t *testing.T) state.KV {
	t.Helper()
	kv, err := state.NewMemory().KV(context.Background(), kvScope)
	if err != nil {
		t.Fatal(err)
	}
	return kv
}

func kvHead(t *testing.T, kv state.KV) uint64 {
	t.Helper()
	rev, err := kv.Head(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func kvMap(t *testing.T, kv state.KV) map[string]json.RawMessage {
	t.Helper()
	m, err := kv.At(context.Background(), kvHead(t, kv))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// kvScript is an unjournaled AgentMode script over kv, based at its head.
func kvScript(t *testing.T, kv state.KV, source string, bindings ...codeexec.Binding) codeexec.Script {
	t.Helper()
	st := codeexec.ManifestState{KV: true, Revision: kvHead(t, kv)}
	return codeexec.Script{
		Manifest: codeexec.NewManifest(testExecID, source, bindings, nil, st, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{}),
		Mode:     codeexec.AgentMode, Bindings: bindings, KV: kv,
	}
}

// kvStep is one script of TestKVSemantics and how it left the scope.
type kvStep struct {
	Source    string
	OK        bool
	Error     string `json:",omitempty"`
	Return    json.RawMessage
	HeadAfter uint64
	MapAfter  map[string]json.RawMessage
}

// TestKVSemantics runs scripts in sequence against one scope: writes are
// committed only when a script succeeds, a script reads its own writes,
// refused stores carry e.code, load returns fresh copies, and a commit that
// loses the race to a concurrent writer fails the script with KV_CONFLICT.
func TestKVSemantics(t *testing.T) {
	kv := newKV(t)
	sources := []string{
		`store("a", 1); store("b", {x: [1, 2]}); return load("a")`,
		`store("a", 2); store("b", undefined); return [load("a"), load("b") === undefined]`,
		`store("c", 1); throw new Error("x")`,
		`const v = load("a"); v;
const codes = [];
for (const key of ["", "a\u0001", "a\u0085", "k".repeat(1025), "\ud800", 7]) {
  try { store(key, 1); codes.push("stored"); } catch (e) { codes.push(e.code); }
}
store("k".repeat(1024), 1);
store("k".repeat(1024), undefined);
return codes`,
		`try { store("big", "x".repeat(262143)); } catch (e) { return e.code }`,
		`let i = 0;
try { for (;; i++) store("t" + i, "x".repeat(250000)); } catch (e) { throw new Error(i + " stored, then " + e.code + ": " + e.message) }`,
		`let i = 0;
try { for (;; i++) store("k" + i, i); } catch (e) { throw new Error(i + " stored, then " + e.code + ": " + e.message) }`,
		`const o = load("missing"); return o === undefined`,
		`store("o", {n: 1}); const x = load("o"); x.n = 2; return [load("o"), load("o") === load("o")]`,
	}
	// The transport codec encodes about 1 MiB/s, much less under -race, and
	// the total-limit step stores over 1 MiB.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var steps []kvStep
	run := func(s codeexec.Script) {
		r, err := codeexec.Execute(ctx, s)
		if err != nil {
			t.Fatalf("%s: %v", s.Manifest.Source, err)
		}
		steps = append(steps, kvStep{Source: s.Manifest.Source, OK: r.OK, Error: r.Error, Return: r.Return, HeadAfter: kvHead(t, kv), MapAfter: kvMap(t, kv)})
	}
	for _, src := range sources {
		run(kvScript(t, kv, src))
	}

	// A commit lands between the manifest and the run, so the script's base
	// is stale.
	stale := kvScript(t, kv, `store("y", 1); return load("y")`)
	if _, err := kv.Commit(context.Background(), stale.Manifest.StateRevision, state.Commit{ID: "other", Set: map[string]json.RawMessage{"z": json.RawMessage(`1`)}}); err != nil {
		t.Fatal(err)
	}
	run(stale)

	want := []struct {
		ok   bool
		head uint64
	}{{true, 1}, {true, 2}, {false, 2}, {true, 2}, {true, 2}, {false, 2}, {false, 2}, {true, 2}, {true, 3}, {false, 4}}
	for i, w := range want {
		if steps[i].OK != w.ok || steps[i].HeadAfter != w.head {
			t.Errorf("step %d: ok %v head %d, want ok %v head %d (%s)", i+1, steps[i].OK, steps[i].HeadAfter, w.ok, w.head, steps[i].Error)
		}
	}
	if last := steps[len(steps)-1]; !strings.HasPrefix(last.Error, "KV_CONFLICT") {
		t.Errorf("stale script error = %q, want KV_CONFLICT", last.Error)
	}
	checkJSONGolden(t, "state", "kv_semantics", steps)
}

// slowTool is a read-only binding that returns only when its call ends.
func slowTool() codeexec.Binding {
	return codeexec.Binding{
		Path: "tools.slow", Kind: "tool", Target: "slow", Effects: codeexec.Effects{ReadOnly: true},
		Call: func(ctx context.Context, _ json.RawMessage) (codeexec.Outcome, error) {
			<-ctx.Done()
			return codeexec.Outcome{}, ctx.Err()
		},
	}
}

// kvCrash is one case of TestKVReplayCommitBeforeCompleted.
type kvCrash struct {
	Source         string
	CrashedRecords []journal.Record
	HeadAfterCrash uint64
	Records        []journal.Record
	Result         codeexec.Result
	HeadAfter      uint64
	MapAfter       map[string]json.RawMessage
}

func hasEvent(records []journal.Record, kind string) bool {
	for _, r := range records {
		if slices.ContainsFunc(r.Events, func(e journal.Event) bool { return e.Kind == kind }) {
			return true
		}
	}
	return false
}

// TestKVReplayCommitBeforeCompleted crashes a durable script on the append
// of its code.completed record, after its kv commit: the resumed run sees
// the state at its base revision again, retries an identical commit and
// ends with the result the first run would have had.
func TestKVReplayCommitBeforeCompleted(t *testing.T) {
	cases := []struct {
		source   string
		bindings []codeexec.Binding
	}{
		{`store("n", (load("n") ?? 0) + 1); await tools.echo({}); return load("n")`, []codeexec.Binding{immediateTool("echo")}},
		{`const p = tools.slow({}); store("n", (load("n") ?? 0) + 1); await tools.echo({}); return load("n")`, []codeexec.Binding{slowTool(), immediateTool("echo")}},
	}
	var golden []kvCrash
	for _, tc := range cases {
		script := func(kv state.KV, j journal.Journal, clock func() time.Time) codeexec.Script {
			s := manifestScript(j, tc.source, clock, tc.bindings...)
			s.Manifest = codeexec.NewManifest(testExecID, tc.source, tc.bindings, nil, codeexec.ManifestState{KV: true}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{})
			s.KV = kv
			return s
		}
		// A clean run counts the appends up to the one carrying code.completed.
		clean := newTestJournal()
		if r, err := codeexec.Execute(executeContext(t), script(newKV(t), clean, stepClock())); err != nil || !r.OK {
			t.Fatalf("clean run: %+v, %v", r, err)
		}
		records := clean.records(t)
		if !hasEvent(records[len(records)-1:], codeexec.KindCodeCompleted) {
			t.Fatalf("clean run's last record lacks code.completed")
		}

		kv := newKV(t)
		inner := journal.NewMemory()
		crashing := &journaltest.Crashing{Inner: inner, At: len(records), Before: true}
		if _, err := codeexec.Execute(executeContext(t), script(kv, crashing, stepClock())); !errors.Is(err, journaltest.ErrCrashed) {
			t.Fatalf("crashed run err = %v, want %v", err, journaltest.ErrCrashed)
		}
		crashed := streamOf(t, inner)
		if hasEvent(crashed, codeexec.KindCodeCompleted) {
			t.Fatal("crashed stream holds code.completed")
		}
		g := kvCrash{Source: tc.source, CrashedRecords: crashed, HeadAfterCrash: kvHead(t, kv)}
		if g.HeadAfterCrash != 1 {
			t.Fatalf("head after crash = %d, want 1", g.HeadAfterCrash)
		}

		r, err := codeexec.Execute(executeContext(t), script(kv, inner, clockFrom(replayClockStart)))
		if err != nil {
			t.Fatal(err)
		}
		g.Records, g.Result, g.HeadAfter, g.MapAfter = streamOf(t, inner), r, kvHead(t, kv), kvMap(t, kv)
		if !r.OK || string(r.Return) != "1" || g.HeadAfter != 1 {
			t.Fatalf("resumed: return %s head %d (%+v)", r.Return, g.HeadAfter, r)
		}
		if !hasEvent(g.Records[len(g.Records)-1:], codeexec.KindCodeCompleted) {
			t.Fatal("resumed stream does not end with code.completed")
		}
		golden = append(golden, g)
	}
	checkJSONGolden(t, "replay", "kv_commit_before_completed", golden)
}

// wallTime matches the run time formatResult reports.
var wallTime = regexp.MustCompile(`^Script (completed|failed) in [^\n]*`)

// TestKVToolModeAcrossCalls carries a value from one codemode tool call to
// the next; a failing call leaves the state as it was.
func TestKVToolModeAcrossCalls(t *testing.T) {
	kv := newKV(t)
	cm, err := codeexec.New(nil, codeexec.Options{KV: kv})
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		Code     string
		Output   string
		Error    string `json:",omitempty"`
		MapAfter map[string]json.RawMessage
	}
	var calls []call
	for _, code := range []string{
		`store("cursor", "p2"); return "ok"`,
		`return load("cursor")`,
		`store("cursor", "p3"); throw new Error("boom")`,
	} {
		in, _ := json.Marshal(map[string]string{"code": code})
		out, err := cm.Execute(executeContext(t), in)
		c := call{Code: code, Output: wallTime.ReplaceAllString(out, "Script $1 in <wall>")}
		if err != nil {
			c.Error = wallTime.ReplaceAllString(err.Error(), "Script $1 in <wall>")
		}
		c.MapAfter = kvMap(t, kv)
		calls = append(calls, c)
	}
	if !strings.HasSuffix(calls[1].Output, "\np2") {
		t.Errorf("second call output = %q, want p2", calls[1].Output)
	}
	if got := string(calls[2].MapAfter["cursor"]); got != `"p2"` {
		t.Errorf("cursor after the failing call = %s, want \"p2\"", got)
	}
	checkJSONGolden(t, "tool", "kv_across_calls", calls)
}

// staleHeadKV reports revision 0 as its head, so every codemode tool call
// starts from the base a concurrent call had before the other committed.
type staleHeadKV struct{ state.KV }

func (staleHeadKV) Head(context.Context) (uint64, error) { return 0, nil }

// TestKVToolModeConcurrentConflict: two codemode tool calls that start at the
// same revision and buffer the same change cannot both commit; the second
// fails with KV_CONFLICT instead of being taken as a retry of the first.
func TestKVToolModeConcurrentConflict(t *testing.T) {
	kv := newKV(t)
	cm, err := codeexec.New(nil, codeexec.Options{KV: staleHeadKV{kv}})
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]string{"code": `store("n", (load("n") ?? 0) + 1); return load("n")`})
	if _, err := cm.Execute(executeContext(t), in); err != nil {
		t.Fatalf("first call: %v", err)
	}
	out, err := cm.Execute(executeContext(t), in)
	if err == nil {
		t.Fatalf("second call succeeded with %q, want KV_CONFLICT", out)
	}
	if _, msg, _ := strings.Cut(err.Error(), "\nScript error: "); !strings.HasPrefix(msg, "KV_CONFLICT") {
		t.Errorf("second call error = %q, want a script error starting KV_CONFLICT", err)
	}
	if head, m := kvHead(t, kv), kvMap(t, kv); head != 1 || len(m) != 1 || string(m["n"]) != "1" {
		t.Errorf("scope = %v at head %d, want {n:1} at head 1", m, head)
	}
}

// TestKVNotInstalledWithoutStore: without a KV a script has no store or load.
func TestKVNotInstalledWithoutStore(t *testing.T) {
	for _, mode := range []codeexec.Mode{codeexec.ToolMode, codeexec.AgentMode} {
		r := execute(t, executeContext(t), codeexec.Script{
			Manifest: codeexec.Manifest{Source: `if (typeof store !== "undefined" || typeof load !== "undefined") throw new Error("installed")`},
			Mode:     mode,
		})
		if !r.OK {
			t.Errorf("mode %d: %s", mode, r.Error)
		}
	}
}

// TestKVHostFunctionsHidden: the host functions behind store and load are
// not reachable from the script, and store and load cannot be replaced.
func TestKVHostFunctionsHidden(t *testing.T) {
	for _, mode := range []codeexec.Mode{codeexec.ToolMode, codeexec.AgentMode} {
		s := kvScript(t, newKV(t), `if (typeof __kvStore !== "undefined" || typeof __kvLoad !== "undefined") throw new Error("visible");
globalThis.store = 1;
if (typeof store !== "function") throw new Error("replaced")`)
		s.Mode = mode
		r := execute(t, executeContext(t), s)
		if !r.OK {
			t.Errorf("mode %d: %s", mode, r.Error)
		}
	}
}

// TestStateDescription pins the AgentMode contract with kv and blobs
// enabled.
func TestStateDescription(t *testing.T) {
	blobs, err := state.NewMemory().Blobs(context.Background(), kvScope)
	if err != nil {
		t.Fatal(err)
	}
	d, err := codeexec.Description(nil, codeexec.Options{KV: newKV(t), Blobs: blobs}, codeexec.AgentMode)
	if err != nil {
		t.Fatal(err)
	}
	checkJSONGolden(t, "agentmode", "state_description", d)
}

// TestStateLimitsOption: Options.StateLimits tightens the limits the
// description states and the codemode tool enforces, and may not loosen
// them.
func TestStateLimitsOption(t *testing.T) {
	blobs, err := state.NewMemory().Blobs(context.Background(), kvScope)
	if err != nil {
		t.Fatal(err)
	}
	opts := codeexec.Options{KV: newKV(t), Blobs: blobs, StateLimits: codeexec.StateLimits{KVValueBytes: 1 << 10, KVTotalBytes: 4 << 10, KVKeys: 50, BlobWriteBytes: 64 << 10, BlobReadBytes: 1000}}
	d, err := codeexec.Description(nil, opts, codeexec.AgentMode)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"one value at most 1 KiB of JSON, all values together at most 4 KiB, 50 keys.",
		"A blob write is at most 64 KiB; a read or chunk at most 1,000 bytes.",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("description lacks %q:\n%s", want, d)
		}
	}
	cm, err := codeexec.New(nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]string{"code": `const codes = [];
try { store("k", "v".repeat(1100)); codes.push("stored"); } catch (e) { codes.push(e.code); }
const r = await blob.write("b".repeat(1001));
try { await blob.read(r.id); codes.push("read"); } catch (e) { codes.push(e.code); }
return codes.join(",")`})
	out, err := cm.Execute(executeContext(t), in)
	if err != nil || !strings.HasSuffix(out, "\nKV_LIMIT_EXCEEDED,BLOB_TOO_LARGE") {
		t.Fatalf("output = %q, %v", out, err)
	}
	if _, err := codeexec.New(nil, codeexec.Options{StateLimits: codeexec.StateLimits{KVKeys: 20000}}); err == nil {
		t.Fatal("New accepted state limits above the defaults")
	}
}

// TestKVValueLimitIsCanonical measures a value by its canonical JSON, not
// by the transport encoding: a newline costs 2 canonical bytes but 6 in
// transport.
func TestKVValueLimitIsCanonical(t *testing.T) {
	kv := newKV(t)
	r := execute(t, largeValueContext(t), kvScript(t, kv, `store("nl", "\n".repeat(50000)); return load("nl").length`))
	if !r.OK || string(r.Return) != "50000" || kvHead(t, kv) != 1 {
		t.Fatalf("under the canonical limit: %+v, head %d", r, kvHead(t, kv))
	}
	r = execute(t, largeValueContext(t), kvScript(t, kv, `try { store("nl", "\n".repeat(131072)); return "stored" } catch (e) { return e.code }`))
	if !r.OK || string(r.Return) != `"KV_LIMIT_EXCEEDED"` {
		t.Fatalf("over the canonical limit: %+v", r)
	}
}

// TestManifestStateRevisionWithoutKV: a manifest based on a kv revision
// cannot run without the KV.
func TestManifestStateRevisionWithoutKV(t *testing.T) {
	_, err := codeexec.Execute(executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `return 1`, StateRevision: 3},
		Mode:     codeexec.AgentMode,
	})
	if err == nil {
		t.Fatal("Execute accepted a StateRevision without a KV")
	}
}
