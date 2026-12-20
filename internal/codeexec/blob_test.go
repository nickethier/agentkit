package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/state"
)

// otherScope is a scope whose blobs session-1 cannot read until granted.
const otherScope = "session-2"

func openBlobs(t *testing.T, p state.Provider, scope string) state.Blobs {
	t.Helper()
	b, err := p.Blobs(context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func putBlob(t *testing.T, b state.Blobs, data []byte) string {
	t.Helper()
	ref, err := b.Put(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	return ref.ID
}

// blobOutcome wraps an entry's source so the script returns how it ended:
// {ok, value} or {ok: false, code, message}.
const blobOutcome = `try {
  return {ok: true, value: await (async () => {
%s
  })()};
} catch (e) {
  return {ok: false, code: e.code ?? null, message: String(e.message)};
}`

// blobOp is one entry of TestBlobOps and how its script ended.
type blobOp struct {
	Name   string
	Source string
	State  codeexec.StateLimits `json:",omitzero"`
	Ended  json.RawMessage
}

// TestBlobOps runs blob.write and blob.read scripts against one scope:
// text and JSON round trips, content addressing, ranged reads on character
// boundaries, scoped visibility and grants, and every refusal code.
func TestBlobOps(t *testing.T) {
	ctx := context.Background()
	p := state.NewMemory()
	mine := openBlobs(t, p, kvScope)
	foreign := putBlob(t, openBlobs(t, p, otherScope), []byte("foreign bytes"))
	granted := putBlob(t, openBlobs(t, p, otherScope), []byte("granted bytes"))
	if err := p.Grant(ctx, kvScope, granted); err != nil {
		t.Fatal(err)
	}
	binary := putBlob(t, mine, []byte{'o', 'k', 0xff, 0xfe})
	big := putBlob(t, mine, []byte(strings.Repeat("b", 100)))
	unknown := state.RefOf([]byte("never stored")).ID

	entries := []blobOp{
		{Name: "text round trip", Source: `const r = await blob.write("hello"); return [r, await blob.read(r.id)];`},
		{Name: "json read is canonical", Source: `const r = await blob.write({b: 2, a: 1}); return [r, await blob.read(r.id, {as: "json"}), await blob.read(r.id)];`},
		{Name: "same content same id", Source: `const a = await blob.write("x"); const b = await blob.write("x"); const c = await blob.write({k: "x"}); return [a.id === b.id, a.id === c.id];`},
		{Name: "empty string", Source: `const r = await blob.write(""); return [r, await blob.read(r.id), await blob.read(r.id, {offset: 0, length: 1})];`},
		{Name: "json null", Source: `const r = await blob.write(null); return [r, await blob.read(r.id, {as: "json"})];`},
		{Name: "range stops before a split character", Source: `const r = await blob.write("héllo wörld"); return await blob.read(r.id, {offset: 0, length: 2});`},
		{Name: "range offset inside a character", Source: `const r = await blob.write("héllo wörld"); return await blob.read(r.id, {offset: 2, length: 4});`},
		{Name: "range first character does not fit", Source: `const r = await blob.write("héllo wörld"); return await blob.read(r.id, {offset: 1, length: 1});`},
		{Name: "range chunks join to the original", Source: `const s = "héllo wörld"; const r = await blob.write(s);
const parts = []; let off = 0, chunks = 0;
for (;;) { const c = await blob.read(r.id, {offset: off, length: 3}); parts.push(c.data); chunks++; off = c.nextOffset; if (c.eof) break; }
return [parts.join("") === s, chunks, parts];`},
		{Name: "range at size", Source: `const r = await blob.write("héllo wörld"); return await blob.read(r.id, {offset: r.size, length: 5});`},
		{Name: "range past size", Source: `const r = await blob.write("héllo wörld"); return await blob.read(r.id, {offset: r.size + 1, length: 5});`},
		{Name: "range zero length", Source: `const r = await blob.write("abc"); return await blob.read(r.id, {offset: 0, length: 0});`},
		{Name: "range fractional offset", Source: `const r = await blob.write("abc"); return await blob.read(r.id, {offset: 0.5, length: 1});`},
		{Name: "range without length", Source: `const r = await blob.write("abc"); return await blob.read(r.id, {offset: 0});`},
		{Name: "unknown id", Source: fmt.Sprintf(`return await blob.read(%q);`, unknown)},
		{Name: "malformed id", Source: `return await blob.read("sha256:xyz");`},
		{Name: "non-string id", Source: `return await blob.read(7);`},
		{Name: "other scope's blob", Source: fmt.Sprintf(`return await blob.read(%q);`, foreign)},
		{Name: "granted blob", Source: fmt.Sprintf(`return await blob.read(%q);`, granted)},
		{Name: "not UTF-8", Source: fmt.Sprintf(`return await blob.read(%q);`, binary)},
		{Name: "not UTF-8 range", Source: fmt.Sprintf(`return await blob.read(%q, {offset: 0, length: 4});`, binary)},
		{Name: "not JSON", Source: `const r = await blob.write("not json"); return await blob.read(r.id, {as: "json"});`},
		{Name: "write undefined", Source: `return await blob.write(undefined);`},
		{Name: "write a function", Source: `return await blob.write(() => 1);`},
		{Name: "write over the limit", Source: `return await blob.write("w".repeat(65));`, State: codeexec.StateLimits{BlobWriteBytes: 64}},
		{Name: "json write over the limit", Source: `return await blob.write({s: "w".repeat(60)});`, State: codeexec.StateLimits{BlobWriteBytes: 64}},
		{Name: "write at the limit", Source: `return await blob.write("w".repeat(64));`, State: codeexec.StateLimits{BlobWriteBytes: 64}},
		{Name: "whole read over the limit", Source: fmt.Sprintf(`return await blob.read(%q);`, big), State: codeexec.StateLimits{BlobReadBytes: 64}},
		{Name: "range over the limit", Source: fmt.Sprintf(`return await blob.read(%q, {offset: 0, length: 65});`, big), State: codeexec.StateLimits{BlobReadBytes: 64}},
		{Name: "range at the limit", Source: fmt.Sprintf(`return (await blob.read(%q, {offset: 0, length: 64})).nextOffset;`, big), State: codeexec.StateLimits{BlobReadBytes: 64}},
	}
	for i := range entries {
		e := &entries[i]
		source := fmt.Sprintf(blobOutcome, e.Source)
		r := execute(t, executeContext(t), codeexec.Script{
			Manifest: codeexec.NewManifest(testExecID, source, nil, nil, codeexec.ManifestState{Blobs: true}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{State: e.State}),
			Mode:     codeexec.AgentMode,
			Blobs:    mine,
		})
		if !r.OK {
			t.Fatalf("%s: %s", e.Name, r.Error)
		}
		e.Ended = r.Return
	}
	want := map[string]string{
		"range offset inside a character":    "BLOB_RANGE_INVALID",
		"range first character does not fit": "BLOB_RANGE_INVALID",
		"range past size":                    "BLOB_RANGE_INVALID",
		"range zero length":                  "BLOB_RANGE_INVALID",
		"range fractional offset":            "BLOB_RANGE_INVALID",
		"range without length":               "BLOB_RANGE_INVALID",
		"unknown id":                         "BLOB_NOT_FOUND",
		"malformed id":                       "INVALID_BLOB_ID",
		"non-string id":                      "INVALID_BLOB_ID",
		"other scope's blob":                 "BLOB_NOT_FOUND",
		"not UTF-8":                          "NOT_TEXT",
		"not UTF-8 range":                    "NOT_TEXT",
		"not JSON":                           "NOT_JSON",
		"write over the limit":               "BLOB_TOO_LARGE",
		"json write over the limit":          "BLOB_TOO_LARGE",
		"whole read over the limit":          "BLOB_TOO_LARGE",
		"range over the limit":               "BLOB_RANGE_INVALID",
	}
	for _, e := range entries {
		var ended struct {
			OK   bool
			Code *string
		}
		if err := json.Unmarshal(e.Ended, &ended); err != nil {
			t.Fatalf("%s: %s: %v", e.Name, e.Ended, err)
		}
		code, refused := want[e.Name]
		switch {
		case refused && (ended.OK || ended.Code == nil || *ended.Code != code):
			t.Errorf("%s: ended %s, want code %s", e.Name, e.Ended, code)
		case !refused && !ended.OK && !strings.HasPrefix(e.Name, "write undefined") && !strings.HasPrefix(e.Name, "write a function"):
			t.Errorf("%s: ended %s, want success", e.Name, e.Ended)
		}
	}
	checkJSONGolden(t, "state", "blob_ops", entries)
}

// blobScript is a journaled AgentMode script over blobs.
func blobScript(j journal.Journal, source string, clock func() time.Time, blobs state.Blobs) codeexec.Script {
	s := manifestScript(j, source, clock)
	s.Manifest = codeexec.NewManifest(testExecID, source, nil, nil, codeexec.ManifestState{Blobs: true}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{})
	s.Blobs = blobs
	return s
}

const blobReplaySource = `const ref = await blob.write("x".repeat(200000));
const whole = await blob.read(ref.id);
const part = await blob.read(ref.id, {offset: 0, length: 200000});
return [ref.size, whole.length, part.data.length, part.nextOffset, part.eof];`

// TestBlobReadExternalReplayed journals blob reads as external outcomes
// and the write without its data, then resumes from every prefix before
// code.completed to the live result.
func TestBlobReadExternalReplayed(t *testing.T) {
	blobs := openBlobs(t, state.NewMemory(), kvScope)
	j := newTestJournal()
	live, err := codeexec.Execute(executeContext(t), blobScript(j, blobReplaySource, stepClock(), blobs))
	if err != nil || !live.OK || string(live.Return) != "[200000,200000,200000,200000,true]" {
		t.Fatalf("live result = %+v, %v", live, err)
	}
	records := j.records(t)
	text := strings.Repeat("x", 1000)
	var reads int
	for _, r := range records {
		for _, e := range r.Events {
			switch e.Kind {
			case codeexec.KindOpSettled:
				if strings.Contains(string(e.Payload), text) {
					t.Fatalf("settled event holds the blob text")
				}
				if p := payloadOf[codeexec.OpSettled](t, e); p.External != nil {
					reads++
				}
			case codeexec.KindOpStarted:
				var m map[string]json.RawMessage
				if err := json.Unmarshal(e.Payload, &m); err != nil {
					t.Fatal(err)
				}
				if _, ok := m["args"]; ok && string(m["kind"]) == `"blob.write"` {
					t.Fatalf("blob.write start journals its args: %s", e.Payload)
				}
			}
		}
	}
	if reads != 2 {
		t.Fatalf("external settlements = %d, want 2", reads)
	}
	checkJSONGolden(t, "replay", "blob_read_external", streamGolden{Records: records, Result: live})

	for k := 1; k < len(records); k++ {
		rj := seeded(t, records[:k])
		r, err := codeexec.Execute(executeContext(t), blobScript(rj, blobReplaySource, clockFrom(replayClockStart), blobs))
		if err != nil {
			t.Fatalf("prefix %d: %v", k, err)
		}
		if !reflect.DeepEqual(r, live) {
			t.Fatalf("prefix %d: result = %+v, want %+v", k, r, live)
		}
	}
}

// alteredBlobs returns other bytes than were stored.
type alteredBlobs struct{ state.Blobs }

func (a alteredBlobs) Get(ctx context.Context, id string, off, n int64) ([]byte, error) {
	b, err := a.Blobs.Get(ctx, id, off, n)
	if len(b) > 0 {
		b[0] ^= 0x20
	}
	return b, err
}

// blobResumeFailure resumes a write-then-read script just after its read
// settled, against blobs: the run must stop with a *StateError and write
// nothing.
func blobResumeFailure(t *testing.T, blobs func(live state.Blobs) state.Blobs) streamGolden {
	t.Helper()
	const source = `const ref = await blob.write("hello"); return await blob.read(ref.id);`
	live := openBlobs(t, state.NewMemory(), kvScope)
	j := newTestJournal()
	if r, err := codeexec.Execute(executeContext(t), blobScript(j, source, stepClock(), live)); err != nil || !r.OK {
		t.Fatalf("live run: %+v, %v", r, err)
	}
	records := j.records(t)
	k := 0
	for k < len(records) && !hasExternal(t, records[:k]) {
		k++
	}
	if k == len(records) {
		t.Fatal("no external settlement before code.completed")
	}
	rj := seeded(t, records[:k])
	_, err := codeexec.Execute(executeContext(t), blobScript(rj, source, clockFrom(replayClockStart), blobs(live)))
	if !errors.As(err, new(*codeexec.StateError)) {
		t.Fatalf("err = %v, want a *codeexec.StateError", err)
	}
	stream := streamOf(t, rj)
	if !reflect.DeepEqual(stream, records[:k]) {
		t.Fatalf("resume wrote past the prefix: %q", eventKinds(stream[k:]))
	}
	return streamGolden{Records: stream, Error: err.Error()}
}

func hasExternal(t *testing.T, records []journal.Record) bool {
	t.Helper()
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind == codeexec.KindOpSettled && payloadOf[codeexec.OpSettled](t, e).External != nil {
				return true
			}
		}
	}
	return false
}

// TestBlobResolveMissing resumes against a store that no longer holds the
// blob a read settled with.
func TestBlobResolveMissing(t *testing.T) {
	g := blobResumeFailure(t, func(state.Blobs) state.Blobs { return openBlobs(t, state.NewMemory(), kvScope) })
	checkJSONGolden(t, "replay", "blob_resolve_missing", g)
}

// TestBlobHashMismatch resumes against a store that returns other bytes
// than the read settled with.
func TestBlobHashMismatch(t *testing.T) {
	g := blobResumeFailure(t, func(live state.Blobs) state.Blobs { return alteredBlobs{live} })
	checkJSONGolden(t, "replay", "blob_hash_mismatch", g)
}

// TestBlobKindsReserved: hosts cannot supply blob bindings or bindings in
// their namespace; only Script.Blobs installs them.
func TestBlobKindsReserved(t *testing.T) {
	call := func(context.Context, json.RawMessage) (codeexec.Outcome, error) { return codeexec.Outcome{}, nil }
	for _, b := range []codeexec.Binding{
		{Path: "__blob.read", Kind: "blob.read", Target: "blob.read", Call: call},
		{Path: "tools.read", Kind: "blob.write", Target: "blob.write", Call: call},
		{Path: "__blob.extra", Kind: "tool", Target: "extra", Call: call},
	} {
		_, err := codeexec.Execute(executeContext(t), codeexec.Script{
			Manifest: codeexec.Manifest{Source: `return 1`},
			Mode:     codeexec.AgentMode,
			Bindings: []codeexec.Binding{b},
			Blobs:    openBlobs(t, state.NewMemory(), kvScope),
		})
		if err == nil {
			t.Errorf("Execute accepted host binding %s (%s)", b.Path, b.Kind)
		}
	}
}

// TestBlobGlobalsHidden: the blob bindings' namespace is not reachable, blob
// cannot be replaced, and without Blobs there is no blob global.
func TestBlobGlobalsHidden(t *testing.T) {
	blobs := openBlobs(t, state.NewMemory(), kvScope)
	for _, mode := range []codeexec.Mode{codeexec.ToolMode, codeexec.AgentMode} {
		for _, tc := range []struct {
			blobs  state.Blobs
			kv     state.KV
			source string
		}{
			{blobs, nil, `if (typeof __blob !== "undefined") throw new Error("visible");
globalThis.blob = 1;
if (typeof blob.write !== "function" || typeof blob.read !== "function") throw new Error("replaced")`},
			{nil, nil, `if (typeof blob !== "undefined" || typeof __blob !== "undefined") throw new Error("installed")`},
			{nil, newKV(t), `if (typeof blob !== "undefined" || typeof __blob !== "undefined") throw new Error("installed")`},
		} {
			r := execute(t, executeContext(t), codeexec.Script{
				Manifest: codeexec.Manifest{Source: tc.source},
				Mode:     mode, Blobs: tc.blobs, KV: tc.kv,
			})
			if !r.OK {
				t.Errorf("mode %d, blobs %v: %s", mode, tc.blobs != nil, r.Error)
			}
		}
	}
}

// TestBlobInDiscovery: blob bindings are not tools.
func TestBlobInDiscovery(t *testing.T) {
	r := execute(t, executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `return [ALL_TOOLS.map((t) => t.name), (await describeTool("blob.read")) === undefined, (await describeTool("__blob.read")) === undefined, (await describeTool("blob.write")) === undefined]`},
		Mode:     codeexec.AgentMode,
		Bindings: []codeexec.Binding{immediateTool("echo")},
		Blobs:    openBlobs(t, state.NewMemory(), kvScope),
	})
	if !r.OK || string(r.Return) != `[["echo"],true,true,true]` {
		t.Fatalf("result = %s (%s)", r.Return, r.Error)
	}
}

// TestBlobToolMode writes and reads a blob from codemode tool calls.
func TestBlobToolMode(t *testing.T) {
	cm, err := codeexec.New(nil, codeexec.Options{Blobs: openBlobs(t, state.NewMemory(), kvScope)})
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]string{"code": `const r = await blob.write({a: [1, 2]}); const v = await blob.read(r.id, {as: "json"}); return v.a[1] + ":" + (await blob.read(r.id))`})
	out, err := cm.Execute(executeContext(t), in)
	if err != nil || !strings.HasSuffix(out, "\n"+`2:{"a":[1,2]}`) {
		t.Fatalf("output = %q, %v", out, err)
	}
}
