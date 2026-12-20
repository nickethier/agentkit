package inproc_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
	"github.com/nickethier/agentkit/state"
)

// stateRule is the agent rule the system prompt carries when state is
// configured.
const stateRule = "Use store/load for small state you need in later turns, and blob.write for large data; keep a blob's id in store. store() writes from a script that fails are discarded."

// stateArtifact is the session state a golden records beside the journal.
type stateArtifact struct {
	KV              *kvArtifact    `json:"kv,omitempty"`
	Blobs           []string       `json:"blobs,omitempty"`
	CodeStreamBytes map[string]int `json:"codeStreamBytes,omitempty"`
}

type kvArtifact struct {
	Head uint64                     `json:"head"`
	Map  map[string]json.RawMessage `json:"map"`
}

// kvAt returns scope's KV head and the map at it.
func kvAt(t *testing.T, p state.Provider, scope string) *kvArtifact {
	t.Helper()
	ctx := context.Background()
	kv, err := p.KV(ctx, scope)
	if err != nil {
		t.Fatalf("KV: %v", err)
	}
	head, err := kv.Head(ctx)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	m, err := kv.At(ctx, head)
	if err != nil {
		t.Fatalf("At: %v", err)
	}
	return &kvArtifact{Head: head, Map: m}
}

// readableBlobs returns the ids that scope can read, in order.
func readableBlobs(t *testing.T, p state.Provider, scope string, ids ...string) []string {
	t.Helper()
	ctx := context.Background()
	b, err := p.Blobs(ctx, scope)
	if err != nil {
		t.Fatalf("Blobs: %v", err)
	}
	var out []string
	for _, id := range ids {
		switch _, err := b.Stat(ctx, id); {
		case err == nil:
			out = append(out, id)
		case !errors.Is(err, state.ErrNotFound):
			t.Fatalf("Stat %s: %v", id, err)
		}
	}
	return out
}

// codeStreamBytes is the total encoded size of a code stream's records.
func codeStreamBytes(t *testing.T, j journal.Journal, stream string) int {
	t.Helper()
	recs, err := j.Range(context.Background(), stream, 0, 0)
	if err != nil {
		t.Fatalf("Range %s: %v", stream, err)
	}
	n := 0
	for _, r := range recs {
		n += encodedSize(t, r)
	}
	return n
}

func encodedSize(t *testing.T, r journal.Record) int {
	t.Helper()
	data, err := journal.Encode(r)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return len(data)
}

func TestStateAcrossTurns(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `const r = await blob.write("draft text"); store("draft", r.id); store("turns", 1); return "saved"`),
		script("call_2", `const t = await blob.read(load("draft")); return agent.complete({text: t, turns: load("turns")})`),
	))
	p := state.NewMemory()
	f.cfg.State = p
	id := "state-across-turns"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `{"text":"draft text","turns":1}` {
		t.Fatalf("output = %s", result.Output)
	}
	kv := kvAt(t, p, id)
	var draft string
	if err := json.Unmarshal(kv.Map["draft"], &draft); err != nil || kv.Head != 1 || string(kv.Map["turns"]) != "1" {
		t.Fatalf("kv = head %d %s, want head 1 with draft and turns", kv.Head, kv.Map)
	}
	blobs := readableBlobs(t, p, id, draft)
	if len(blobs) != 1 {
		t.Fatalf("draft blob %s is not readable in the scope", draft)
	}
	checkStateGolden(t, f, id, result, err, stateArtifact{KV: kv, Blobs: blobs})
}

// TestBlobReadNotJournaled runs the same write-then-read script on a small
// and a large blob: neither the write's data nor the read's value is in
// the code stream, so its size does not grow with the blob.
func TestBlobReadNotJournaled(t *testing.T) {
	p := state.NewMemory()
	j := journal.NewMemory()
	sizes := map[string]int{}
	var large *fixture
	var largeID string
	var result harness.Result
	var err error
	for _, n := range []int{1 << 10, 512 << 10} {
		f := newFixture(newCompleter(script("call_1", fmt.Sprintf(
			`const s = "x".repeat(%d); const r = await blob.write(s); const t = await blob.read(r.id); return agent.complete(t.length)`, n))))
		f.journal = j
		f.cfg.Journal = j
		f.cfg.State = p
		id := fmt.Sprintf("blob-read-%d", n)
		result, err = runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5}))
		if err != nil {
			t.Fatalf("Wait %s: %v", id, err)
		}
		if string(result.Output) != fmt.Sprint(n) {
			t.Fatalf("%s output = %s, want %d", id, result.Output, n)
		}
		stream := id + "/t1/code"
		sizes[stream] = codeStreamBytes(t, j, stream)
		large, largeID = f, id
	}
	small, big := sizes["blob-read-1024/t1/code"], sizes["blob-read-524288/t1/code"]
	started := writeStartedSize(t, j, largeID+"/t1/code")
	if big >= 2*small+started {
		t.Fatalf("512 KiB code stream = %d bytes, 1 KiB = %d, write started record = %d: the stream grows with the blob", big, small, started)
	}
	checkStateGolden(t, large, largeID, result, err, stateArtifact{CodeStreamBytes: sizes})
}

// writeStartedSize is the encoded size of the record carrying the
// blob.write op's code.op.started.
func writeStartedSize(t *testing.T, j journal.Journal, stream string) int {
	t.Helper()
	recs, err := j.Range(context.Background(), stream, 0, 0)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	for _, r := range recs {
		for _, e := range r.Events {
			if e.Kind != codeexec.KindOpStarted {
				continue
			}
			st := decode[codeexec.OpStarted](t, e)
			if st.Kind != "blob.write" {
				continue
			}
			if len(st.Args) != 0 {
				t.Fatalf("blob.write started record carries args (%d bytes)", len(st.Args))
			}
			return encodedSize(t, r)
		}
	}
	t.Fatalf("%s has no blob.write op", stream)
	return 0
}

func TestKVDiscardedOnScriptError(t *testing.T) {
	f := newFixture(newCompleter(
		script("call_1", `store("x", 1); throw new Error("boom")`),
		script("call_2", `return agent.complete(load("x") ?? "absent")`),
	))
	p := state.NewMemory()
	f.cfg.State = p
	id := "kv-discarded"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(result.Output) != `"absent"` {
		t.Fatalf("output = %s, want \"absent\"", result.Output)
	}
	wantTurn(t, turns(t, f, id)[0], "script_error", true, "boom")
	kv := kvAt(t, p, id)
	if kv.Head != 0 || len(kv.Map) != 0 {
		t.Fatalf("kv = head %d %s, want the empty map at head 0", kv.Head, kv.Map)
	}
	checkStateGolden(t, f, id, result, err, stateArtifact{KV: kv})
}

func TestPromptCarriesStateContract(t *testing.T) {
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	f.cfg.State = state.NewMemory()
	id := "state-prompt"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	prompt := sent(t, f)[0].SystemPrompt
	for _, want := range []string{
		"State:\nstore(key, value)",
		"Blobs:\nblob.write",
		"globals do not persist between turns. " + stateRule + " Dates and times are UTC.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("system prompt lacks %q:\n%s", want, prompt)
		}
	}
	wantAgentModeContract(t, prompt)
	checkGolden(t, f, id, result, err)
}

// TestPromptOmitsStateWithoutProvider checks that an execution with no
// state.Provider is told nothing about store, load or blob.
func TestPromptOmitsStateWithoutProvider(t *testing.T) {
	f := newFixture(newCompleter(text("prose"), text("more prose")))
	_, err := runToEnd(t, f, request("no-state-prompt", harness.Limits{MaxTurns: 5, MaxCorrections: 1}))
	wantCode(t, err, harness.CodeCorrectionsExceeded)
	prompt := sent(t, f)[0].SystemPrompt
	for _, absent := range []string{"State:", "Blobs:", "store/load", "blob."} {
		if strings.Contains(prompt, absent) {
			t.Fatalf("system prompt carries %q without a state provider:\n%s", absent, prompt)
		}
	}
}

// flakyProvider fails its next KV open with fail, once.
type flakyProvider struct {
	state.Provider
	mu   sync.Mutex
	fail error
}

func (p *flakyProvider) KV(ctx context.Context, scope string) (state.KV, error) {
	p.mu.Lock()
	err := p.fail
	p.fail = nil
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return p.Provider.KV(ctx, scope)
}

func TestStateStoreUnavailableIsResumable(t *testing.T) {
	errUnavailable := errors.New("kv store unavailable")
	mem := state.NewMemory()
	f := newFixture(newCompleter(script("call_1", `store("k", 1); return agent.complete("done")`)))
	f.cfg.State = &flakyProvider{Provider: mem, fail: errUnavailable}
	id := "state-unavailable"
	h := f.harness(t)
	e, err := h.Start(context.Background(), request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, err = wait(t, e)
	var ae *harness.ExecutionError
	if !errors.Is(err, errUnavailable) || errors.As(err, &ae) {
		t.Fatalf("Wait = %v, want the store error, not an execution error", err)
	}
	st, err := h.Status(context.Background(), id)
	if err != nil || st.State != harness.StateInterrupted {
		t.Fatalf("Status = %+v, %v; want INTERRUPTED", st, err)
	}
	if n := len(f.completer.Requests()); n != 0 {
		t.Fatalf("model requests = %d, want none before the stores open", n)
	}
	e, err = h.Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	result, err := wait(t, e)
	if err != nil || string(result.Output) != `"done"` {
		t.Fatalf("resumed = %s, %v; want \"done\"", result.Output, err)
	}
	checkStateGolden(t, f, id, result, err, stateArtifact{KV: kvAt(t, mem, id)})

	t.Run("blob_missing_on_replay", func(t *testing.T) {
		testBlobMissingOnReplay(t)
	})
}

// testBlobMissingOnReplay crashes just after a blob.read settled, then
// resumes against a store that no longer holds the blob: the read cannot be
// resolved, which is the store's fault, so the execution stays INTERRUPTED.
func testBlobMissingOnReplay(t *testing.T) {
	const code = `const r = await blob.write("kept elsewhere"); const t = await blob.read(r.id); return agent.complete(t)`
	id := "blob-missing"
	req := request(id, harness.Limits{MaxTurns: 5})

	// A clean run finds the append that carries the read's settlement.
	clean := newFixture(newCompleter(script("call_1", code)))
	clean.cfg.State = state.NewMemory()
	counter := &appendLog{Journal: clean.journal}
	clean.cfg.Journal = counter
	if _, err := runToEnd(t, clean, req); err != nil {
		t.Fatalf("clean run: %v", err)
	}
	at := counter.find(t, func(stream string, events []journal.Event) bool {
		if stream != id+"/t1/code" {
			return false
		}
		for _, e := range events {
			if e.Kind == codeexec.KindOpSettled && decode[codeexec.OpSettled](t, e).Ordinal == 2 {
				return true
			}
		}
		return false
	})

	f := newFixture(newCompleter(script("call_1", code)))
	f.cfg.State = state.NewMemory()
	f.cfg.Journal = &journaltest.Crashing{Inner: f.journal, At: at}
	if _, err := runToEnd(t, f, req); err == nil {
		t.Fatal("crashed run succeeded")
	}

	resumed := newFixture(newCompleter())
	resumed.journal = f.journal
	resumed.cfg.Journal = f.journal
	resumed.cfg.State = state.NewMemory()
	h := resumed.harness(t)
	e, err := h.Resume(context.Background(), id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_, err = wait(t, e)
	var se *codeexec.StateError
	var ae *harness.ExecutionError
	if !errors.As(err, &se) || errors.As(err, &ae) {
		t.Fatalf("Wait = %v, want a *codeexec.StateError, not an execution error", err)
	}
	st, err := h.Status(context.Background(), id)
	if err != nil || st.State != harness.StateInterrupted {
		t.Fatalf("Status = %+v, %v; want INTERRUPTED", st, err)
	}
	if got := resumed.events(t, id, kindFailed); len(got) != 0 {
		t.Fatalf("session journaled %d agent.failed events, want none", len(got))
	}
}

// appendLog records the stream and events of every Append, in order.
type appendLog struct {
	journal.Journal
	mu      sync.Mutex
	appends []loggedAppend
}

type loggedAppend struct {
	stream string
	events []journal.Event
}

func (l *appendLog) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	l.mu.Lock()
	l.appends = append(l.appends, loggedAppend{stream, events})
	l.mu.Unlock()
	return l.Journal.Append(ctx, stream, expected, events)
}

// find returns the 1-based number of the first append match accepts.
func (l *appendLog) find(t *testing.T, match func(stream string, events []journal.Event) bool) int {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, a := range l.appends {
		if match(a.stream, a.events) {
			return i + 1
		}
	}
	t.Fatal("no append matched")
	return 0
}

// TestChildStateIsolated checks that a dispatched child opens its own state
// scope: it sees none of its parent's committed kv and cannot read its
// parent's blob, and its own store() lands in its scope, not the parent's.
// The parent commits its kv in turn 1, before dispatching in turn 2, so a
// child sharing the parent's scope would see it.
func TestChildStateIsolated(t *testing.T) {
	const secret = "parent secret"
	secretID := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(secret)))
	f := newFixture(newCompleter(
		script("p1", `const r = await blob.write("`+secret+`"); store("p", r.id); return r.id`),
		script("p2", `const res = await agents.dispatch({task: "probe", context: {id: load("p")}}); return agent.complete({child: res.output})`),
		script("c1", `let readErr = null;
try { await blob.read("`+secretID+`"); } catch (e) { readErr = e.code; }
store("c", 1);
return agent.complete({kvEmpty: load("p") === undefined, readErr, own: load("c")})`),
	))
	// Parent and child append concurrently; a fixed clock keeps the
	// journal deterministic.
	f.cfg.Clock = func() time.Time { return fixedTime }
	f.cfg.Children = &inproc.ChildConfig{}
	p := state.NewMemory()
	f.cfg.State = p
	id := "child-state"
	result, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5}))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if want := `{"child":{"kvEmpty":true,"readErr":"BLOB_NOT_FOUND","own":1}}`; string(result.Output) != want {
		t.Fatalf("output = %s, want %s", result.Output, want)
	}
	child := harness.ChildExecutionID(id + "/t2#1")
	if st, err := f.harness(t).Status(context.Background(), child); err != nil || st.State != harness.StateCompleted {
		t.Fatalf("child %s status = %+v, %v; want COMPLETED", child, st, err)
	}
	parentKV, childKV := kvAt(t, p, id), kvAt(t, p, child)
	if len(parentKV.Map) != 1 || string(parentKV.Map["p"]) != `"`+secretID+`"` {
		t.Fatalf("parent kv = %s, want only p = %s", parentKV.Map, secretID)
	}
	if len(childKV.Map) != 1 || string(childKV.Map["c"]) != "1" {
		t.Fatalf("child kv = %s, want only c = 1", childKV.Map)
	}
	parentBlobs, childBlobs := readableBlobs(t, p, id, secretID), readableBlobs(t, p, child, secretID)
	if len(parentBlobs) != 1 || len(childBlobs) != 0 {
		t.Fatalf("readable blobs: parent %v, child %v; want the secret in the parent's scope only", parentBlobs, childBlobs)
	}
	checkStateGolden(t, f, id, result, err, map[string]stateArtifact{
		"parent": {KV: parentKV, Blobs: parentBlobs},
		"child":  {KV: childKV, Blobs: childBlobs},
	})
}
