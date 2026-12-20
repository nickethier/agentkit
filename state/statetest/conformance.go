// Package statetest checks state.Provider implementations: Run is the
// conformance suite every Provider must pass, and Crashing injects process
// crashes around mutations so resume paths can be tested.
package statetest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nickethier/agentkit/state"
)

// Run runs the conformance suite against a fresh Provider from open. Each
// subtest calls open once, so open must return an empty Provider.
func Run(t *testing.T, open func(t *testing.T) state.Provider) {
	t.Helper()
	t.Run("KV", func(t *testing.T) { runKV(t, open) })
	t.Run("Blobs", func(t *testing.T) { runBlobs(t, open) })
}

func runKV(t *testing.T, open func(t *testing.T) state.Provider) {
	t.Run("Empty", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		if h := mustHead(t, kv); h != 0 {
			t.Fatalf("Head = %d, want 0", h)
		}
		if m := mustAt(t, kv, 0); len(m) != 0 {
			t.Fatalf("At(0) = %v, want empty", m)
		}
	})

	t.Run("CommitSequence", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		mustCommit(t, kv, 0, state.Commit{ID: "c1", Set: raw("a", `1`, "b", `"x"`)})
		mustCommit(t, kv, 1, state.Commit{ID: "c2", Set: raw("a", `{"n":2}`), Delete: []string{"b"}})
		mustCommit(t, kv, 2, state.Commit{ID: "c3", Delete: []string{"absent"}})
		if h := mustHead(t, kv); h != 3 {
			t.Fatalf("Head = %d, want 3", h)
		}
		want := []map[string]json.RawMessage{
			{},
			raw("a", `1`, "b", `"x"`),
			raw("a", `{"n":2}`),
			raw("a", `{"n":2}`),
		}
		for rev, w := range want {
			assertMap(t, fmt.Sprintf("At(%d)", rev), mustAt(t, kv, uint64(rev)), w)
		}
	})

	t.Run("ValuesRoundTrip", func(t *testing.T) {
		// At returns the committed bytes: no HTML escaping, no unescaping
		// of escapes the caller wrote, and non-ASCII text kept as is.
		kv := mustKV(t, open(t), "s")
		set := raw(
			"html", `"<a href=\"x\">&amp;</a>"`,
			"separators", "\"line\u2028para\u2029\"",
			"escaped", `"\u003c\u0026\u003e\n"`,
			"text", `"héllo, 世界 🎉"`,
			"nested", `{"z":[1,{"b":"<&>","a":null}],"a":{"k":"ü"},"n":-1.5e+10}`,
		)
		c := state.Commit{ID: "c1", Set: set}
		mustCommit(t, kv, 0, c)
		mustCommit(t, kv, 1, state.Commit{ID: "c2", Set: raw("later", `"<>"`)})
		assertMap(t, "At(1)", mustAt(t, kv, 1), set)
		want := maps.Clone(set)
		want["later"] = json.RawMessage(`"<>"`)
		assertMap(t, "At(2)", mustAt(t, kv, 2), want)
		if rev, err := kv.Commit(t.Context(), 0, c); err != nil || rev != 1 {
			t.Fatalf("identical retry = %d, %v; want 1, nil", rev, err)
		}
	})

	t.Run("AtReturnsCopy", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		mustCommit(t, kv, 0, state.Commit{ID: "c1", Set: raw("a", `1`)})
		m := mustAt(t, kv, 1)
		m["a"][0] = '9'
		m["b"] = json.RawMessage(`2`)
		assertMap(t, "At(1) after caller mutation", mustAt(t, kv, 1), raw("a", `1`))
	})

	t.Run("CommitDoesNotRetainCaller", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		set := raw("a", `1`)
		mustCommit(t, kv, 0, state.Commit{ID: "c1", Set: set})
		set["a"][0] = '9'
		set["b"] = json.RawMessage(`2`)
		assertMap(t, "At(1)", mustAt(t, kv, 1), raw("a", `1`))
	})

	t.Run("IdenticalRetry", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		c := state.Commit{ID: "c1", Set: raw("a", `1`), Delete: []string{"z", "y"}}
		mustCommit(t, kv, 0, c)
		// Delete order is not part of a commit's identity.
		c.Delete = []string{"y", "z"}
		rev, err := kv.Commit(t.Context(), 0, c)
		if err != nil || rev != 1 {
			t.Fatalf("identical retry = %d, %v; want 1, nil", rev, err)
		}
		if h := mustHead(t, kv); h != 1 {
			t.Fatalf("Head after retry = %d, want 1", h)
		}
	})

	t.Run("ConflictDifferentCommit", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		mustCommit(t, kv, 0, state.Commit{ID: "c1", Set: raw("a", `1`)})
		for name, c := range map[string]state.Commit{
			"value": {ID: "c1", Set: raw("a", `2`)},
			"id":    {ID: "c2", Set: raw("a", `1`)},
		} {
			if _, err := kv.Commit(t.Context(), 0, c); !errors.Is(err, state.ErrConflict) {
				t.Fatalf("different %s at occupied base = %v, want ErrConflict", name, err)
			}
		}
	})

	t.Run("ConflictFutureBase", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		if _, err := kv.Commit(t.Context(), 3, state.Commit{ID: "c", Set: raw("a", `1`)}); !errors.Is(err, state.ErrConflict) {
			t.Fatalf("Commit at future base = %v, want ErrConflict", err)
		}
	})

	t.Run("AtPastHead", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		if _, err := kv.At(t.Context(), 1); !errors.Is(err, state.ErrRevision) {
			t.Fatalf("At(1) on empty = %v, want ErrRevision", err)
		}
	})

	t.Run("InvalidCommit", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		for name, c := range map[string]state.Commit{
			"not json":       {ID: "c", Set: map[string]json.RawMessage{"a": json.RawMessage(`{`)}},
			"empty value":    {ID: "c", Set: map[string]json.RawMessage{"a": nil}},
			"invalid utf-8":  {ID: "c", Set: map[string]json.RawMessage{"a": json.RawMessage("\"\xff\"")}},
			"set and delete": {ID: "c", Set: raw("a", `1`), Delete: []string{"a"}},
		} {
			if _, err := kv.Commit(t.Context(), 0, c); !errors.Is(err, state.ErrInvalidCommit) {
				t.Fatalf("%s: Commit = %v, want ErrInvalidCommit", name, err)
			}
		}
		if h := mustHead(t, kv); h != 0 {
			t.Fatalf("Head after invalid commits = %d, want 0", h)
		}
	})

	t.Run("InvalidScope", func(t *testing.T) {
		p := open(t)
		for _, scope := range []string{"", "/a", "a b", strings.Repeat("a", 256)} {
			if _, err := p.KV(t.Context(), scope); !errors.Is(err, state.ErrInvalidScope) {
				t.Fatalf("KV(%q) = %v, want ErrInvalidScope", scope, err)
			}
		}
	})

	t.Run("ScopesIndependent", func(t *testing.T) {
		p := open(t)
		a, b := mustKV(t, p, "a"), mustKV(t, p, "b")
		mustCommit(t, a, 0, state.Commit{ID: "c", Set: raw("k", `1`)})
		if h := mustHead(t, b); h != 0 {
			t.Fatalf("Head(b) = %d, want 0", h)
		}
	})

	t.Run("HandlesShareState", func(t *testing.T) {
		p := open(t)
		a1, a2 := mustKV(t, p, "s"), mustKV(t, p, "s")
		mustCommit(t, a1, 0, state.Commit{ID: "c1", Set: raw("k", `1`)})
		if h := mustHead(t, a2); h != 1 {
			t.Fatalf("second handle Head = %d, want 1", h)
		}
		mustCommit(t, a2, 1, state.Commit{ID: "c2", Set: raw("k", `2`)})
		assertMap(t, "first handle At(2)", mustAt(t, a1, 2), raw("k", `2`))
		if _, err := a1.Commit(t.Context(), 1, state.Commit{ID: "c3", Set: raw("k", `3`)}); !errors.Is(err, state.ErrConflict) {
			t.Fatalf("stale handle Commit = %v, want ErrConflict", err)
		}
	})

	t.Run("ConcurrentCommitsOneWins", func(t *testing.T) {
		kv := mustKV(t, open(t), "s")
		const n = 8
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() {
				_, errs[i] = kv.Commit(t.Context(), 0, state.Commit{ID: fmt.Sprintf("c%d", i), Set: raw("k", fmt.Sprint(i))})
			})
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, state.ErrConflict):
				t.Fatalf("Commit = %v, want nil or ErrConflict", err)
			}
		}
		if won != 1 || mustHead(t, kv) != 1 {
			t.Fatalf("%d commits won, head %d; want 1 and 1", won, mustHead(t, kv))
		}
	})
}

func runBlobs(t *testing.T, open func(t *testing.T) state.Provider) {
	t.Run("PutGetStat", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		data := []byte("hello, world")
		ref := mustPut(t, b, data)
		if ref != state.RefOf(data) {
			t.Fatalf("Put = %+v, want %+v", ref, state.RefOf(data))
		}
		if got := mustGet(t, b, ref.ID, 0, 100); !bytes.Equal(got, data) {
			t.Fatalf("Get = %q, want %q", got, data)
		}
		st, err := b.Stat(t.Context(), ref.ID)
		if err != nil || st != ref {
			t.Fatalf("Stat = %+v, %v; want %+v", st, err, ref)
		}
	})

	t.Run("PutIdempotent", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		r1, r2 := mustPut(t, b, []byte("x")), mustPut(t, b, []byte("x"))
		if r1 != r2 {
			t.Fatalf("repeat Put = %+v, want %+v", r2, r1)
		}
	})

	t.Run("PutDoesNotRetainCaller", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		data := []byte("abc")
		ref := mustPut(t, b, data)
		data[0] = 'z'
		if got := mustGet(t, b, ref.ID, 0, 3); string(got) != "abc" {
			t.Fatalf("Get after caller mutation = %q, want abc", got)
		}
	})

	t.Run("Empty", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		ref := mustPut(t, b, nil)
		if ref.Size != 0 {
			t.Fatalf("Size = %d, want 0", ref.Size)
		}
		if got := mustGet(t, b, ref.ID, 0, 1); len(got) != 0 {
			t.Fatalf("Get = %q, want empty", got)
		}
	})

	t.Run("Ranges", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		ref := mustPut(t, b, []byte("0123456789"))
		for _, tc := range []struct {
			off, n int64
			want   string
			err    error
		}{
			{0, 3, "012", nil},
			{7, 3, "789", nil},
			{7, 100, "789", nil},
			{10, 1, "", nil},
			{11, 1, "", state.ErrRange},
			{-1, 1, "", state.ErrRange},
			{0, 0, "", state.ErrRange},
			{0, -1, "", state.ErrRange},
		} {
			got, err := b.Get(t.Context(), ref.ID, tc.off, tc.n)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("Get(%d, %d) = %v, want %v", tc.off, tc.n, err, tc.err)
				}
				continue
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("Get(%d, %d) = %q, %v; want %q", tc.off, tc.n, got, err, tc.want)
			}
		}
	})

	t.Run("UnknownID", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		id := state.RefOf([]byte("never stored")).ID
		if _, err := b.Get(t.Context(), id, 0, 1); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Get = %v, want ErrNotFound", err)
		}
		if _, err := b.Stat(t.Context(), id); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Stat = %v, want ErrNotFound", err)
		}
	})

	t.Run("InvalidID", func(t *testing.T) {
		b := mustBlobs(t, open(t), "s")
		upper := "sha256:" + strings.ToUpper(strings.TrimPrefix(state.RefOf(nil).ID, "sha256:"))
		for _, id := range []string{"", "sha256:", "md5:00", upper, "sha256:../../etc/passwd", state.RefOf(nil).ID + "0"} {
			if _, err := b.Get(t.Context(), id, 0, 1); !errors.Is(err, state.ErrInvalidID) {
				t.Fatalf("Get(%q) = %v, want ErrInvalidID", id, err)
			}
			if _, err := b.Stat(t.Context(), id); !errors.Is(err, state.ErrInvalidID) {
				t.Fatalf("Stat(%q) = %v, want ErrInvalidID", id, err)
			}
		}
	})

	t.Run("InvalidScope", func(t *testing.T) {
		p := open(t)
		if _, err := p.Blobs(t.Context(), "a b"); !errors.Is(err, state.ErrInvalidScope) {
			t.Fatalf("Blobs = %v, want ErrInvalidScope", err)
		}
		ref := mustPut(t, mustBlobs(t, p, "s"), []byte("x"))
		if err := p.Grant(t.Context(), "a b", ref.ID); !errors.Is(err, state.ErrInvalidScope) {
			t.Fatalf("Grant = %v, want ErrInvalidScope", err)
		}
	})

	t.Run("ScopeIsolation", func(t *testing.T) {
		p := open(t)
		a, b := mustBlobs(t, p, "a"), mustBlobs(t, p, "b")
		ref := mustPut(t, a, []byte("secret"))
		if _, err := b.Get(t.Context(), ref.ID, 0, 1); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("other scope Get = %v, want ErrNotFound", err)
		}
		if _, err := b.Stat(t.Context(), ref.ID); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("other scope Stat = %v, want ErrNotFound", err)
		}
		// Putting the same bytes makes them readable in the putting scope.
		if got := mustPut(t, b, []byte("secret")); got != ref {
			t.Fatalf("Put in second scope = %+v, want %+v", got, ref)
		}
		mustGet(t, b, ref.ID, 0, 1)
	})

	t.Run("Grant", func(t *testing.T) {
		p := open(t)
		a := mustBlobs(t, p, "a")
		ref := mustPut(t, a, []byte("shared"))
		for range 2 {
			if err := p.Grant(t.Context(), "b", ref.ID); err != nil {
				t.Fatalf("Grant: %v", err)
			}
		}
		b := mustBlobs(t, p, "b")
		if got := mustGet(t, b, ref.ID, 0, 100); string(got) != "shared" {
			t.Fatalf("granted Get = %q, want shared", got)
		}
		if _, err := mustBlobs(t, p, "c").Stat(t.Context(), ref.ID); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("ungranted scope Stat = %v, want ErrNotFound", err)
		}
	})

	t.Run("GrantUnknown", func(t *testing.T) {
		p := open(t)
		if err := p.Grant(t.Context(), "b", state.RefOf([]byte("nope")).ID); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("Grant unknown = %v, want ErrNotFound", err)
		}
		if err := p.Grant(t.Context(), "b", "bad"); !errors.Is(err, state.ErrInvalidID) {
			t.Fatalf("Grant invalid = %v, want ErrInvalidID", err)
		}
	})

	t.Run("ConcurrentPutsSameBytes", func(t *testing.T) {
		p := open(t)
		data := bytes.Repeat([]byte("z"), 64<<10)
		var wg sync.WaitGroup
		refs := make([]state.Ref, 8)
		errs := make([]error, 8)
		for i := range 8 {
			wg.Go(func() {
				b, err := p.Blobs(t.Context(), fmt.Sprintf("s%d", i%2))
				if err != nil {
					errs[i] = err
					return
				}
				refs[i], errs[i] = b.Put(t.Context(), data)
			})
		}
		wg.Wait()
		for i := range 8 {
			if errs[i] != nil || refs[i] != state.RefOf(data) {
				t.Fatalf("Put %d = %+v, %v", i, refs[i], errs[i])
			}
		}
		if got := mustGet(t, mustBlobs(t, p, "s1"), refs[0].ID, 0, 1<<20); !bytes.Equal(got, data) {
			t.Fatalf("Get returned %d bytes, want %d", len(got), len(data))
		}
	})
}

func raw(kv ...string) map[string]json.RawMessage {
	m := make(map[string]json.RawMessage, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = json.RawMessage(kv[i+1])
	}
	return m
}

func mustKV(t *testing.T, p state.Provider, scope string) state.KV {
	t.Helper()
	kv, err := p.KV(t.Context(), scope)
	if err != nil {
		t.Fatalf("KV(%q): %v", scope, err)
	}
	return kv
}

func mustBlobs(t *testing.T, p state.Provider, scope string) state.Blobs {
	t.Helper()
	b, err := p.Blobs(t.Context(), scope)
	if err != nil {
		t.Fatalf("Blobs(%q): %v", scope, err)
	}
	return b
}

func mustHead(t *testing.T, kv state.KV) uint64 {
	t.Helper()
	h, err := kv.Head(t.Context())
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	return h
}

func mustAt(t *testing.T, kv state.KV, rev uint64) map[string]json.RawMessage {
	t.Helper()
	m, err := kv.At(t.Context(), rev)
	if err != nil {
		t.Fatalf("At(%d): %v", rev, err)
	}
	return m
}

func mustCommit(t *testing.T, kv state.KV, base uint64, c state.Commit) {
	t.Helper()
	rev, err := kv.Commit(t.Context(), base, c)
	if err != nil {
		t.Fatalf("Commit at %d: %v", base, err)
	}
	if rev != base+1 {
		t.Fatalf("Commit at %d = %d, want %d", base, rev, base+1)
	}
}

func mustPut(t *testing.T, b state.Blobs, data []byte) state.Ref {
	t.Helper()
	ref, err := b.Put(t.Context(), data)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return ref
}

func mustGet(t *testing.T, b state.Blobs, id string, off, n int64) []byte {
	t.Helper()
	data, err := b.Get(t.Context(), id, off, n)
	if err != nil {
		t.Fatalf("Get(%s, %d, %d): %v", id, off, n, err)
	}
	return data
}

func assertMap(t *testing.T, what string, got, want map[string]json.RawMessage) {
	t.Helper()
	if !maps.EqualFunc(got, want, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		t.Fatalf("%s = %s, want %s", what, show(got), show(want))
	}
}

// show prints m with its values' bytes as they are; json.Marshal would
// HTML-escape them and hide a difference.
func show(m map[string]json.RawMessage) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(m)) {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q:%s", k, m[k])
	}
	b.WriteByte('}')
	return b.String()
}
