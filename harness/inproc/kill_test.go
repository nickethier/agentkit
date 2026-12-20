package inproc_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/state"
)

// The process-kill end-to-end test (spec §8.2 "Process kill", P3 exit). The
// test binary re-executes itself as a worker process that runs execution
// killID on a file journal. The first worker writes a marker file when the
// journal reaches a named kill point and then blocks inside that append, so
// the parent SIGKILLs it exactly there. A second worker resumes the same
// journal to the end. Committed work must not repeat: no tool op runs
// twice, no op settled before the kill is invoked again, no committed model
// turn is requested again, and a Promise.race winner journaled before the
// kill is the winner the resumed script sees.
//
// Determinism: each worker's clock steps one second per reading from a fixed
// per-worker base, the seed is fixed, the completer answers by turn, and
// tools block until the parent creates their release file, so the journal
// at each kill point and after resume is the same on every run.

const (
	killID       = "kill-e2e"
	envKillDir   = "AGENTKIT_KILL_DIR"
	envKillPoint = "AGENTKIT_KILL_POINT"
	envKillPhase = "AGENTKIT_KILL_PHASE"
	killWorkerOn = "AGENTKIT_KILL_WORKER"
)

// Worker phases: the first worker starts the execution and is killed; the
// second resumes it.
const (
	phaseStart  = "start"
	phaseResume = "resume"
	// phaseChild resumes only the scenario's child, between start and
	// resume.
	phaseChild = "child"
)

// killTools are the tools every worker's catalog holds.
var killTools = []string{"a", "b", "c", "fast", "slow", "deploy", "lookup", "put"}

// killEffects are the effects kill tools declare; the rest declare none.
// Recovery runs these again after a kill, so each may log one invocation
// per attempt. put also returns only once every lower ordinal of its
// script has an outcome in the journal, so lookup and put, both retried
// and released on resume, settle in ordinal order rather than racing.
var killEffects = map[string]core.ToolEffects{
	"lookup": {ReadOnly: true},
	"put":    {Idempotent: true},
}

// killScenario is one kill point: the scripts the model returns per turn
// (the last repeats), and which tools the parent releases during the first
// worker, each once the listed tools have logged an invocation.
type killScenario struct {
	point   string
	turns   []string
	release map[string][]string
	// check asserts what the point proves, given the journal at the kill
	// and the resumed execution's result.
	check func(t *testing.T, before journalSnapshot, final killResult)
	// children enables agents.* and scripts each child by the route token
	// its task contains (see kill_children_test.go).
	children map[string][]string
	// childWait runs before a child's model call is answered, so the
	// scenario can order the children's work deterministically.
	childWait func(ctx context.Context, w childEnv, route string) error
	// child, when set, is resumed alone by a worker between the killed
	// worker and the one that resumes the root.
	child string
	// checkDir asserts what the point proves from the test directory.
	checkDir func(t *testing.T, dir string, before journalSnapshot, final killResult)
	// state gives the workers a killState provider over dir/kv and
	// dir/state.
	state bool
}

func killScenarios() []killScenario {
	return append(baseKillScenarios(), childKillScenarios()...)
}

func baseKillScenarios() []killScenario {
	sequential := `const a = await tools.a({q: "1"}); const b = await tools.b({q: a.q + "2"}); return agent.complete({a: a.q, b: b.q})`
	return []killScenario{
		{
			point: "after_op_started",
			turns: []string{`let a; try { a = (await tools.a({q: "1"})).q } catch (e) { a = e.code } const b = await tools.b({q: "2"}); return agent.complete({a, b: b.q})`},
		},
		{
			point:   "after_op_settled",
			turns:   []string{sequential},
			release: map[string][]string{"a": nil},
		},
		{
			point: "between_model_commit_and_code_start",
			turns: []string{sequential},
		},
		{
			point: "mid_promise_all",
			turns: []string{`const rs = await Promise.allSettled([tools.a({q: "1"}), tools.b({q: "2"})]); const c = await tools.c({q: "3"}); return agent.complete({all: rs.map(r => r.status === "fulfilled" ? r.value.q : r.reason.code), c: c.q})`},
		},
		{
			point: "during_cancel_grace",
			turns: []string{`return await tools.deploy({q: "d"})`},
		},
		{
			point: "tool_effects",
			// a settles once the other three are running, so the kill lands
			// with each of them invoked and unsettled.
			turns:   []string{`const rs = await Promise.allSettled([tools.lookup({q: "l"}), tools.put({q: "p"}), tools.c({q: "c"}), tools.a({q: "a"})]); return agent.complete(rs.map(r => r.status === "fulfilled" ? (r.value.op ?? r.value.q) : r.reason.code))`},
			release: map[string][]string{"a": {"lookup", "put", "c"}},
			check: func(t *testing.T, _ journalSnapshot, final killResult) {
				if want := `["l","` + killID + `/t1#2","OPERATION_INTERRUPTED","a"]`; final.Status != string(harness.StateCompleted) || final.Output != want {
					t.Fatalf("resumed = %s %s, want COMPLETED %s", final.Status, final.Output, want)
				}
			},
		},
		{
			point:   "race_winner",
			turns:   []string{`const pf = tools.fast({q: "f"}), ps = tools.slow({q: "s"}); const w = await Promise.race([pf, ps]); let loser; try { loser = (await ps).q } catch (e) { loser = e.code } return agent.complete({winner: w.q, loser})`},
			release: map[string][]string{"fast": {"slow"}},
			check: func(t *testing.T, before journalSnapshot, final killResult) {
				winner := before.firstSettledValue(t)
				var out struct {
					Winner string `json:"winner"`
				}
				if err := json.Unmarshal([]byte(final.Output), &out); err != nil {
					t.Fatalf("output %s: %v", final.Output, err)
				}
				var w struct {
					Q string `json:"q"`
				}
				if err := json.Unmarshal(winner, &w); err != nil {
					t.Fatalf("winner value %s: %v", winner, err)
				}
				if out.Winner != w.Q {
					t.Fatalf("race winner after resume = %q, journaled before the kill = %q", out.Winner, w.Q)
				}
			},
		},
		{
			// The kill falls between turn 1's kv commit and its
			// code.completed, so the resumed script retries the commit.
			point: "state_after_kv_commit",
			turns: []string{stateTurn1, stateTurn2},
			state: true,
			check: wantStateOutput,
		},
		{
			// The kill falls after blob.write stored its bytes and before
			// the op settled, so the resumed script writes them again.
			point: "state_after_blob_put",
			turns: []string{stateTurn1, stateTurn2},
			state: true,
			check: wantStateOutput,
		},
	}
}

func wantStateOutput(t *testing.T, _ journalSnapshot, final killResult) {
	if final.Status != string(harness.StateCompleted) || final.Output != stateOutput {
		t.Fatalf("resumed = %s %s, want COMPLETED %s", final.Status, final.Output, stateOutput)
	}
}

// killPointBlobPut is the kill point that falls after the first Blobs.Put
// returns rather than after a journal append.
const killPointBlobPut = "state_after_blob_put"

// killStatePoint reports whether the named kill point's workers have state.
func killStatePoint(point string) bool {
	return slices.ContainsFunc(killScenarios(), func(sc killScenario) bool { return sc.point == point && sc.state })
}

// killPointMatches reports whether a successful append of events to stream
// is the named kill point.
func killPointMatches(point, stream string, events []journal.Event) bool {
	count := func(kind string) int {
		n := 0
		for _, e := range events {
			if e.Kind == kind {
				n++
			}
		}
		return n
	}
	code := strings.HasSuffix(stream, "/code")
	switch point {
	case "after_op_started":
		return code && count(codeexec.KindOpStarted) > 0
	case "after_op_settled", "race_winner":
		return code && count(codeexec.KindOpSettled) > 0
	case "between_model_commit_and_code_start":
		return !code && count(kindCommitted) > 0 && count(kindCodeStarted) == 0
	case "mid_promise_all":
		return code && count(codeexec.KindOpStarted) >= 2 && count(codeexec.KindOpSettled) == 0
	case "tool_effects":
		return code && count(codeexec.KindOpSettled) > 0
	case "during_cancel_grace":
		return !code && count(kindCancelRequested) > 0
	case "state_after_kv_commit":
		return count(state.KindKVCommitted) > 0
	}
	return childKillPointMatches(point, stream, events)
}

// TestMain runs a kill worker when the test binary is re-executed as one.
func TestMain(m *testing.M) {
	if os.Getenv(killWorkerOn) == "1" {
		os.Exit(runKillWorker())
	}
	os.Exit(m.Run())
}

// killResult is how an execution ended, as a worker reports it.
type killResult struct {
	Status string `json:"status"`
	Output string `json:"output"`
}

// runKillWorker runs execution killID on the file journal under
// $AGENTKIT_KILL_DIR and prints its killResult. In the start phase it blocks
// forever once the journal reaches $AGENTKIT_KILL_POINT.
func runKillWorker() int {
	dir, point, phase := os.Getenv(envKillDir), os.Getenv(envKillPoint), os.Getenv(envKillPhase)
	res, err := killWorker(dir, point, phase)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kill worker:", err)
		return 2
	}
	if err := json.NewEncoder(os.Stdout).Encode(res); err != nil {
		fmt.Fprintln(os.Stderr, "kill worker:", err)
		return 2
	}
	return 0
}

func killWorker(dir, point, phase string) (killResult, error) {
	fj, err := journal.OpenFile(filepath.Join(dir, "journal"))
	if err != nil {
		return killResult{}, err
	}
	defer func() { _ = fj.Close() }()
	var turns []string
	data, err := os.ReadFile(filepath.Join(dir, "responses.json"))
	if err != nil {
		return killResult{}, err
	}
	if err := json.Unmarshal(data, &turns); err != nil {
		return killResult{}, err
	}

	// Each worker's clock starts a day after the previous one's, so time
	// moves forward across the restart.
	clock := &stepClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	var j journal.Journal = fj
	sc, _ := killScenarioFor(point)
	switch phase {
	case phaseResume:
		clock.now = clock.now.AddDate(0, 0, 1)
	case phaseChild:
		clock.now = clock.now.Add(12 * time.Hour)
	default:
		j = killPointJournal{inner: fj, point: point, marker: filepath.Join(dir, "point-"+point), holdChildren: sc.children != nil}
	}

	var h *inproc.Harness
	tools := make([]core.Tool, len(killTools))
	for i, name := range killTools {
		tools[i] = killTool(dir, name, fj, func() {
			go func() { _ = h.Cancel(context.Background(), killID, "operator stop") }()
		})
	}
	cat, err := newKillCatalog(tools)
	if err != nil {
		return killResult{}, err
	}
	env := childEnv{dir: dir, phase: phase, j: fj}
	var children *inproc.ChildConfig
	var wrapper *killChildHarness
	if sc.children != nil {
		wrapper = &killChildHarness{env: env}
		children = &inproc.ChildConfig{Harness: wrapper}
	}
	var provider state.Provider
	if killStatePoint(point) {
		ks, closeState, err := openKillState(dir, point, phase)
		if err != nil {
			return killResult{}, err
		}
		defer closeState()
		provider = ks
	}
	h, err = inproc.New(inproc.Config{
		Children:    children,
		Completer:   killCompleter{dir: dir, turns: turns, sc: sc, env: env},
		Model:       "test-model",
		Journal:     j,
		Accounting:  budget.ConservativeOpenAI{FixedOverhead: 1},
		Catalog:     cat,
		CancelGrace: time.Hour,
		Clock:       workerClock(sc, clock),
		Seed:        func() [16]byte { return [16]byte{3} },
		State:       provider,
	})
	if err != nil {
		return killResult{}, err
	}
	defer func() { _ = h.Close() }()
	if wrapper != nil {
		wrapper.h = h
	}

	ctx := context.Background()
	var e harness.Execution
	switch phase {
	case phaseChild:
		e, err = h.Resume(ctx, sc.child)
	case phaseResume:
		e, err = h.Resume(ctx, killID)
	default:
		req := request(killID, harness.Limits{MaxTurns: 4, MaxCorrections: 3})
		req.Tools = harness.ToolGrant{All: true}
		e, err = h.Start(ctx, req)
	}
	if err != nil {
		return killResult{}, err
	}
	result, err := e.Wait(ctx)
	if phase == phaseChild {
		if err != nil {
			return killResult{}, fmt.Errorf("child: %w", err)
		}
		return killResult{Status: string(harness.StateCompleted), Output: string(result.Output)}, nil
	}
	var ae *harness.ExecutionError
	switch {
	case err == nil:
		return killResult{Status: string(harness.StateCompleted), Output: string(result.Output)}, nil
	case errors.As(err, &ae) && ae.Code == harness.CodeCancelled:
		st, sErr := h.Status(ctx, killID)
		if sErr != nil {
			return killResult{}, sErr
		}
		ids := []string{}
		for _, op := range st.UncertainOps {
			ids = append(ids, op.ID)
		}
		return killResult{Status: string(harness.StateCancelled), Output: "uncertain " + strings.Join(ids, ",")}, nil
	case errors.As(err, &ae):
		return killResult{Status: string(harness.StateFailed), Output: string(ae.Code)}, nil
	default:
		return killResult{}, err
	}
}

// killPointJournal publishes the kill-point marker once an append that is
// the point has succeeded, then blocks that append forever, so nothing after
// the point happens before the parent kills the process.
type killPointJournal struct {
	inner  journal.Journal
	point  string
	marker string
	// holdChildren holds each child's appends until its parent's result()
	// op on it has started (see holdChild).
	holdChildren bool
}

func (j killPointJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	if j.holdChildren {
		if err := holdChild(ctx, j.inner, stream, events); err != nil {
			return journal.Record{}, err
		}
	}
	rec, err := j.inner.Append(ctx, stream, expected, events)
	if err != nil || !killPointMatches(j.point, stream, events) {
		return rec, err
	}
	blockAtKillPoint(j.marker)
	panic("unreachable")
}

// blockAtKillPoint publishes marker and blocks forever, so nothing after
// the kill point happens before the parent kills the process.
func blockAtKillPoint(marker string) {
	if err := publishMarker(marker); err != nil {
		fmt.Fprintln(os.Stderr, "kill worker: marker:", err)
		os.Exit(2)
	}
	// A sleeping goroutine keeps the runtime from reporting a deadlock
	// should every other goroutine block too.
	for {
		time.Sleep(time.Hour)
	}
}

// killState is a kill worker's state provider: the KV of each scope is a
// stream of the kv journal, and blobs are a state.File store.
type killState struct {
	kv    journal.Journal
	files *state.File
	// putMarker, when set, makes the first Blobs.Put that returns publish
	// it and block forever.
	putMarker string
}

// openKillState opens dir/kv and dir/state. In the start phase the kv
// journal is the kill point's, and for killPointBlobPut so are the blobs.
func openKillState(dir, point, phase string) (killState, func(), error) {
	kvj, err := journal.OpenFile(filepath.Join(dir, "kv"))
	if err != nil {
		return killState{}, nil, err
	}
	files, err := state.OpenFile(filepath.Join(dir, "state"))
	if err != nil {
		_ = kvj.Close()
		return killState{}, nil, err
	}
	closeAll := func() {
		_ = files.Close()
		_ = kvj.Close()
	}
	ks := killState{kv: kvj, files: files}
	if phase == phaseStart {
		marker := filepath.Join(dir, "point-"+point)
		ks.kv = killPointJournal{inner: kvj, point: point, marker: marker}
		if point == killPointBlobPut {
			ks.putMarker = marker
		}
	}
	return ks, closeAll, nil
}

func (s killState) KV(_ context.Context, scope string) (state.KV, error) {
	return state.NewKV(s.kv, kvStream(scope))
}

func (s killState) Blobs(ctx context.Context, scope string) (state.Blobs, error) {
	b, err := s.files.Blobs(ctx, scope)
	if err != nil || s.putMarker == "" {
		return b, err
	}
	return killPointBlobs{Blobs: b, marker: s.putMarker}, nil
}

func (s killState) Grant(ctx context.Context, to, id string) error {
	return s.files.Grant(ctx, to, id)
}

// killPointBlobs blocks at the kill point once a Put has stored its bytes.
type killPointBlobs struct {
	state.Blobs
	marker string
}

func (b killPointBlobs) Put(ctx context.Context, data []byte) (state.Ref, error) {
	ref, err := b.Blobs.Put(ctx, data)
	if err != nil {
		return ref, err
	}
	blockAtKillPoint(b.marker)
	panic("unreachable")
}

func (j killPointJournal) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	return j.inner.Range(ctx, stream, after, limit)
}

// writeSynced writes data to path opened with flag and fsyncs it.
func writeSynced(path string, data []byte, flag int) error {
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// publishMarker makes path appear atomically and durably: it syncs an empty
// temporary file, renames it to path and syncs the directory. The parent
// waits for path only, so it never kills the worker mid-publication.
func publishMarker(path string) error {
	tmp := path + ".tmp"
	if err := writeSynced(tmp, nil, os.O_CREATE|os.O_EXCL|os.O_WRONLY); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}

// killTool logs each invocation as "<op id> <tool>" to dir/tools.log, in a
// single append so a reader sees the whole line or none of it, and
// then, ignoring its context, waits for dir/release-<tool> before returning
// {"q": q}. The deploy tool asks for cancellation once it has logged. A tool
// in killEffects declares those effects; an idempotent one also returns the
// operation ID it ran under, its idempotency key, and returns only once
// every lower ordinal of its script has an outcome in j.
func killTool(dir, name string, j journal.Journal, cancel func()) core.Tool {
	effects, declared := killEffects[name]
	t := funcTool{name: name, description: "Kill test tool " + name + ".", fn: func(ctx context.Context, args json.RawMessage) (string, error) {
		line := codeexec.OperationID(ctx) + " " + name + "\n"
		if err := writeSynced(filepath.Join(dir, "tools.log"), []byte(line), os.O_CREATE|os.O_APPEND|os.O_WRONLY); err != nil {
			return "", err
		}
		if name == "deploy" {
			cancel()
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, "release-"+name)); err == nil {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if effects.Idempotent {
			for !lowerOrdinalsSettledIn(j, codeexec.OperationID(ctx)) {
				time.Sleep(2 * time.Millisecond)
			}
		}
		var in struct {
			Q  string `json:"q"`
			Op string `json:"op,omitempty"`
		}
		_ = json.Unmarshal(args, &in)
		if effects.Idempotent {
			in.Op = codeexec.OperationID(ctx)
		}
		out, err := json.Marshal(in)
		return string(out), err
	}}
	if !declared {
		return t
	}
	return core.WithEffects(t, effects)
}

// lowerOrdinalsSettledIn reports whether every op of opID's script with a
// lower ordinal that has started also has an outcome in j.
func lowerOrdinalsSettledIn(j journal.Journal, opID string) bool {
	i := strings.LastIndexByte(opID, '#')
	n, _ := strconv.Atoi(opID[i+1:])
	recs, err := j.Range(context.Background(), opID[:i]+"/code", 0, 0)
	if err != nil {
		return false
	}
	open := map[int]bool{}
	for _, r := range recs {
		for _, e := range r.Events {
			switch e.Kind {
			case codeexec.KindOpStarted:
				open[ordinalOf(e)] = true
			case codeexec.KindOpSettled, codeexec.KindOpAbandoned:
				delete(open, ordinalOf(e))
			}
		}
	}
	for o := range open {
		if o < n {
			return false
		}
	}
	return true
}

func newKillCatalog(tools []core.Tool) (*catalog.Catalog, error) {
	return catalog.New([]catalog.Group{{Name: "kill", Description: "Kill test tools.", Tools: tools}})
}

// killCompleter answers each turn with that turn's script, whatever the
// attempt, and logs "turn <n>" to dir/model.log for every call.
type killCompleter struct {
	dir   string
	turns []string
	sc    killScenario
	env   childEnv
}

func (c killCompleter) Stream(ctx context.Context, p core.CompleteParams) (*core.StreamIter, error) {
	turn := 1
	for _, m := range p.Messages {
		if m.Role == core.RoleAssistant {
			turn++
		}
	}
	turns, line := c.turns, fmt.Sprintf("turn %d\n", turn)
	if route := routeIn(c.sc.children, p); route != "" {
		// Child calls are logged apart from the root's turns.
		turns, line = c.sc.children[route], fmt.Sprintf("child %s %s turn %d\n", route, c.env.phase, turn)
		if err := writeSynced(filepath.Join(c.dir, "model.log"), []byte(line), os.O_CREATE|os.O_APPEND|os.O_WRONLY); err != nil {
			return nil, err
		}
		if c.sc.childWait != nil {
			if err := c.sc.childWait(ctx, c.env, route); err != nil {
				return nil, err
			}
		}
	} else if err := writeSynced(filepath.Join(c.dir, "model.log"), []byte(line), os.O_CREATE|os.O_APPEND|os.O_WRONLY); err != nil {
		return nil, err
	}
	input, err := json.Marshal(map[string]string{"code": turns[min(turn, len(turns))-1]})
	if err != nil {
		return nil, err
	}
	resp := core.CompleteResponse{
		Content:    []core.ContentBlock{&core.ToolCallBlock{ID: fmt.Sprintf("call_%d", turn), Name: "codemode", Input: input}},
		StopReason: "tool_use",
		Usage:      core.Usage{InputTokens: 10, OutputTokens: 3},
	}
	return core.NewStreamIter(nil, resp, nil), nil
}

// toolCall is one tools.log line.
type toolCall struct{ op, tool string }

func readToolCalls(t *testing.T, dir string) []toolCall {
	t.Helper()
	var out []toolCall
	for _, line := range readLines(t, filepath.Join(dir, "tools.log")) {
		op, tool, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("malformed tools.log line %q", line)
		}
		out = append(out, toolCall{op, tool})
	}
	return out
}

// readLines returns the newline-terminated lines of path. A worker may be
// mid-write while the parent reads, so an empty file has no lines and a
// trailing line without its newline is not yet written.
func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	end := strings.LastIndexByte(string(data), '\n')
	if end < 0 {
		return nil
	}
	return strings.Split(string(data[:end]), "\n")
}

// checkLogReaderSelf confirms that the log reader treats files a worker is
// still writing as holding only their complete lines.
func checkLogReaderSelf(t *testing.T) {
	t.Helper()
	for _, c := range []struct {
		name, data string
		want       []toolCall
	}{
		{"empty", "", nil},
		{"partial", "op-1 a", nil},
		{"complete then partial", "op-1 a\nop-2 b", []toolCall{{"op-1", "a"}}},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tools.log"), []byte(c.data), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := readToolCalls(t, dir); !slices.Equal(got, c.want) {
			t.Fatalf("log reader self-check %s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// journalSnapshot is every stream of a file journal, by stream name.
type journalSnapshot map[string][]journal.Record

func readJournal(t *testing.T, dir string) journalSnapshot {
	t.Helper()
	return readJournalAt(t, filepath.Join(dir, "journal"))
}

// readJournalAt reads the file journal at root.
func readJournalAt(t *testing.T, root string) journalSnapshot {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	fj, err := journal.OpenFile(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fj.Close() }()
	snap := journalSnapshot{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".log")
		if !ok {
			continue
		}
		stream, err := url.PathUnescape(name)
		if err != nil || strings.Contains(stream, "~") {
			t.Fatalf("unexpected journal file %q", e.Name())
		}
		recs, err := fj.Range(context.Background(), stream, 0, 0)
		if err != nil {
			t.Fatalf("Range %s: %v", stream, err)
		}
		snap[stream] = recs
	}
	return snap
}

// digest hashes every record of every stream, streams in name order, with
// each event's time replaced by the zero time.
func (s journalSnapshot) digest(t *testing.T) string {
	t.Helper()
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(s)) {
		for _, r := range s[name] {
			r.Events = slices.Clone(r.Events)
			for i := range r.Events {
				r.Events[i].At = time.Time{}
			}
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			h.Write(data)
			h.Write([]byte{'\n'})
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func (s journalSnapshot) events(stream string) []journal.Event {
	var out []journal.Event
	for _, r := range s[stream] {
		out = append(out, r.Events...)
	}
	return out
}

// wantKilledAt requires the journal to end at the kill point: the last
// record of some stream is the point, and the execution is not terminal.
func (s journalSnapshot) wantKilledAt(t *testing.T, point string) {
	t.Helper()
	at := false
	for name, recs := range s {
		if last := recs[len(recs)-1]; killPointMatches(point, name, last.Events) {
			at = true
		}
	}
	if point == killPointBlobPut {
		// The kill falls inside blob.write's call, so its start is the last
		// record of turn 1's code.
		recs := s[killID+"/t1/code"]
		at = len(recs) > 0 && slices.ContainsFunc(recs[len(recs)-1].Events, func(e journal.Event) bool {
			return e.Kind == codeexec.KindOpStarted && decode[codeexec.OpStarted](t, e).Kind == "blob.write"
		})
	}
	if !at {
		t.Fatalf("no stream ends at kill point %s", point)
	}
	for _, e := range s.events(killID + "/session") {
		if e.Kind == kindCompleted || e.Kind == kindFailed || e.Kind == kindCancelled {
			t.Fatalf("execution reached %s before the kill", e.Kind)
		}
	}
}

// settledOps lists the operations with a code.op.settled event.
func (s journalSnapshot) settledOps() map[string]bool {
	out := map[string]bool{}
	for name := range s {
		if !strings.HasSuffix(name, "/code") {
			continue
		}
		for _, e := range s.events(name) {
			if e.Kind == codeexec.KindOpSettled {
				out[e.OperationID] = true
			}
		}
	}
	return out
}

// committedTurns lists the turns whose model call has a committed response.
func (s journalSnapshot) committedTurns(t *testing.T) map[int]bool {
	t.Helper()
	out := map[int]bool{}
	turn := 0
	for _, e := range s.events(killID + "/session") {
		switch e.Kind {
		case kindRequested:
			turn = decode[inproc.ModelRequested](t, e).Turn
		case kindCommitted:
			out[turn] = true
		}
	}
	return out
}

// firstSettledValue returns the value of turn 1's first settled op.
func (s journalSnapshot) firstSettledValue(t *testing.T) json.RawMessage {
	t.Helper()
	for _, e := range s.events(killID + "/t1/code") {
		if e.Kind == codeexec.KindOpSettled {
			settled := decode[codeexec.OpSettled](t, e)
			if !settled.OK {
				t.Fatalf("first settled op %s failed: %+v", e.OperationID, settled.Error)
			}
			return settled.Value
		}
	}
	t.Fatal("no op settled in turn 1")
	return nil
}

// killGolden is the artifact of one kill point.
type killGolden struct {
	Status        string   `json:"status"`
	Output        string   `json:"output"`
	ToolsLog      []string `json:"toolsLog"`
	JournalDigest string   `json:"journalDigest"`
	// KV and Blobs are the execution scope's final kv and readable blobs,
	// for a point with state.
	KV    *kvArtifact `json:"kv,omitempty"`
	Blobs []string    `json:"blobs,omitempty"`
}

// TestProcessKill kills a worker process at each kill point and resumes the
// execution in a fresh process on the same file journal.
func TestProcessKill(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" || runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("process-kill test needs a unix file journal and SIGKILL")
	}
	if testing.Short() {
		t.Skip("spawns worker processes")
	}
	checkLogReaderSelf(t)
	for _, sc := range killScenarios() {
		t.Run(sc.point, func(t *testing.T) {
			t.Parallel()
			runKillScenario(t, sc)
		})
	}
}

func runKillScenario(t *testing.T, sc killScenario) {
	dir := t.TempDir()
	responses, err := json.Marshal(sc.turns)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "responses.json"), responses, 0o644); err != nil {
		t.Fatal(err)
	}

	first := killWorkerCommand(t, dir, sc.point, phaseStart)
	var stderr bytes.Buffer
	first.Stderr = &stderr
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- first.Wait() }()
	waitForKillPoint(t, dir, sc, exited, &stderr)
	if err := first.Process.Kill(); err != nil {
		t.Fatalf("kill worker: %v", err)
	}
	<-exited //nolint:errcheck // process was intentionally killed

	before := readJournal(t, dir)
	if sc.state {
		maps.Copy(before, readJournalAt(t, filepath.Join(dir, "kv")))
	}
	before.wantKilledAt(t, sc.point)
	callsBefore := len(readToolCalls(t, dir))
	turnsBefore := len(readLines(t, filepath.Join(dir, "model.log")))
	for _, name := range killTools {
		release(t, dir, name)
	}
	if sc.child != "" {
		childWorker := killWorkerCommand(t, dir, sc.point, phaseChild)
		stderr.Reset()
		childWorker.Stderr = &stderr
		if out, err := childWorker.Output(); err != nil {
			t.Fatalf("child worker: %v\n%s\n%s", err, out, stderr.String())
		}
	}

	second := killWorkerCommand(t, dir, sc.point, phaseResume)
	stderr.Reset()
	second.Stderr = &stderr
	out, err := second.Output()
	if err != nil {
		t.Fatalf("resume worker: %v\n%s", err, stderr.String())
	}
	var final killResult
	if err := json.Unmarshal(out, &final); err != nil {
		t.Fatalf("resume worker output %q: %v", out, err)
	}

	calls := readToolCalls(t, dir)
	seen := map[string]int{}
	for _, c := range calls {
		seen[c.op]++
		fx := killEffects[c.tool]
		// Recovery retries a read-only or idempotent op once per restart,
		// under the same operation ID; every other op runs at most once.
		if limit := 1 + btoi(fx.ReadOnly || fx.Idempotent); seen[c.op] > limit {
			t.Errorf("tool op %s (%s) invoked %d times", c.op, c.tool, seen[c.op])
		}
	}
	resumed := calls[callsBefore:]
	settled := before.settledOps()
	for _, c := range resumed {
		if settled[c.op] {
			t.Errorf("resumed worker re-invoked %s (%s), settled before the kill", c.op, c.tool)
		}
	}
	committed := before.committedTurns(t)
	for _, line := range readLines(t, filepath.Join(dir, "model.log"))[turnsBefore:] {
		if strings.HasPrefix(line, "child ") {
			continue
		}
		turn, err := strconv.Atoi(strings.TrimPrefix(line, "turn "))
		if err != nil {
			t.Fatalf("malformed model.log line %q", line)
		}
		if committed[turn] {
			t.Errorf("resumed worker requested turn %d again, committed before the kill", turn)
		}
	}
	if sc.check != nil {
		sc.check(t, before, final)
	}
	if sc.checkDir != nil {
		sc.checkDir(t, dir, before, final)
	}

	lines := []string{}
	for _, c := range calls {
		lines = append(lines, c.op+" "+c.tool)
	}
	slices.Sort(lines)
	g := killGolden{
		Status:        final.Status,
		Output:        final.Output,
		ToolsLog:      lines,
		JournalDigest: readJournal(t, dir).digest(t),
	}
	if sc.state {
		g.KV, g.Blobs = killStateAfter(t, dir)
	}
	checkKillGolden(t, sc.point, g)
}

// killStateAfter returns the execution scope's kv and the blobs it names
// that the scope can read, requiring the counter to show each turn's
// commit applied once.
func killStateAfter(t *testing.T, dir string) (*kvArtifact, []string) {
	t.Helper()
	ks, closeState, err := openKillState(dir, "", phaseResume)
	if err != nil {
		t.Fatal(err)
	}
	defer closeState()
	kv := kvAt(t, ks, killID)
	if kv.Head != 2 || string(kv.Map["count"]) != "2" {
		t.Fatalf("kv = head %d %s, want head 2 with count 2", kv.Head, kv.Map)
	}
	var ref string
	if err := json.Unmarshal(kv.Map["ref"], &ref); err != nil {
		t.Fatalf("kv ref %s: %v", kv.Map["ref"], err)
	}
	return kv, readableBlobs(t, ks, killID, ref)
}

// killWorkerCommand re-executes the test binary as a kill worker.
func killWorkerCommand(t *testing.T, dir, point, phase string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), killWorkerOn+"=1", envKillDir+"="+dir, envKillPoint+"="+point, envKillPhase+"="+phase)
	return cmd
}

// waitForKillPoint releases the first worker's tools as the scenario
// directs and returns once the worker has written the kill-point marker.
func waitForKillPoint(t *testing.T, dir string, sc killScenario, exited <-chan error, stderr *bytes.Buffer) {
	t.Helper()
	marker := filepath.Join(dir, "point-"+sc.point)
	released := map[string]bool{}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		logged := map[string]bool{}
		for _, c := range readToolCalls(t, dir) {
			logged[c.tool] = true
		}
		for tool, after := range sc.release {
			if !released[tool] && !slices.ContainsFunc(after, func(a string) bool { return !logged[a] }) {
				release(t, dir, tool)
				released[tool] = true
			}
		}
		select {
		case err := <-exited:
			t.Fatalf("worker exited before kill point %s: %v\n%s", sc.point, err, stderr.String())
		case <-time.After(2 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker never reached kill point %s", sc.point)
		}
	}
}

func release(t *testing.T, dir, tool string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "release-"+tool), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// checkKillGolden compares g with testdata/kill/<point>.golden.json.
func checkKillGolden(t *testing.T, point string, g killGolden) {
	t.Helper()
	got, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "kill", point+".golden.json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("kill point %s differs from %s (run with -update to accept):\n%s", point, path, got)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
