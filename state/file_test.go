package state_test

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/state"
	"github.com/nickethier/agentkit/state/statetest"
)

var update = flag.Bool("update", false, "rewrite golden files")

func openFile(t *testing.T, dir string) *state.File {
	t.Helper()
	f, err := state.OpenFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestFileConformance(t *testing.T) {
	statetest.Run(t, func(t *testing.T) state.Provider { return openFile(t, t.TempDir()) })
}

// TestFileReopen checks that a new handle on the same directory, as after a
// process restart, sees every blob, grant and commit an earlier one made.
func TestFileReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	first := openFile(t, dir)
	b, _ := first.Blobs(ctx, "case-42.coord")
	ref, err := b.Put(ctx, []byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Grant(ctx, "c-0123", ref.ID); err != nil {
		t.Fatal(err)
	}
	kv, _ := first.KV(ctx, "case-42.coord")
	if _, err := kv.Commit(ctx, 0, state.Commit{ID: "case-42.coord/t1", Set: map[string]json.RawMessage{"cursor": json.RawMessage(`"p2"`)}}); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := openFile(t, dir)
	for _, scope := range []string{"case-42.coord", "c-0123"} {
		b, _ := second.Blobs(ctx, scope)
		got, err := b.Get(ctx, ref.ID, 0, 10)
		if err != nil || string(got) != "kept" {
			t.Fatalf("%s: Get after reopen = %q, %v", scope, got, err)
		}
	}
	kv, _ = second.KV(ctx, "case-42.coord")
	m, err := kv.At(ctx, 1)
	if err != nil || string(m["cursor"]) != `"p2"` {
		t.Fatalf("At(1) after reopen = %v, %v", m, err)
	}
}

// TestFileStrayTempInvisible checks that staging files a crashed writer left
// behind are never readable as blobs and do not block a later Put.
func TestFileStrayTempInvisible(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	f := openFile(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o750); err != nil {
		t.Fatal(err)
	}
	data := []byte("partial")
	ref := state.RefOf(data)
	if err := os.WriteFile(filepath.Join(dir, "tmp", "blob-1"), data[:3], 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := f.Blobs(ctx, "s")
	if _, err := b.Stat(ctx, ref.ID); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Stat before Put = %v, want ErrNotFound", err)
	}
	if err := f.Grant(ctx, "s", ref.ID); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("Grant before Put = %v, want ErrNotFound", err)
	}
	if _, err := b.Put(ctx, data); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Get(ctx, ref.ID, 0, 100); err != nil || string(got) != "partial" {
		t.Fatalf("Get = %q, %v", got, err)
	}
}

// TestFileMarkerWithoutBytes checks that a scope marker whose bytes are gone
// (a store and its index that disagree) reads as corrupt, not as absent.
func TestFileMarkerWithoutBytes(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	f := openFile(t, dir)
	b, _ := f.Blobs(ctx, "s")
	ref, err := b.Put(ctx, []byte("gone"))
	if err != nil {
		t.Fatal(err)
	}
	h := strings.TrimPrefix(ref.ID, "sha256:")
	if err := os.Remove(filepath.Join(dir, "blobs", "sha256", h[:2], h[2:])); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(ctx, ref.ID, 0, 1); !errors.Is(err, state.ErrCorrupt) {
		t.Fatalf("Get = %v, want ErrCorrupt", err)
	}
}

// TestFileSyncOrder fixes the order of filesystem operations that makes
// each mutation durable: bytes before their directory entry, the entry
// before the scope marker, every new directory's entry synced in its
// parent, and a KV commit synced by the journal.
func TestFileSyncOrder(t *testing.T) {
	ctx := t.Context()
	f := openFile(t, t.TempDir())
	type step struct {
		Action string   `json:"action"`
		Ops    []string `json:"ops"`
	}
	var steps []step
	var cur *step
	state.RecordOps(f, func(op string) { cur.Ops = append(cur.Ops, op) })
	run := func(action string, fn func() error) {
		steps = append(steps, step{Action: action, Ops: []string{}})
		cur = &steps[len(steps)-1]
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	a, _ := f.Blobs(ctx, "a")
	b, _ := f.Blobs(ctx, "b")
	var ref state.Ref
	run("put new blob in scope a", func() (err error) { ref, err = a.Put(ctx, []byte("one")); return err })
	run("put same blob in scope a again", func() error { _, err := a.Put(ctx, []byte("one")); return err })
	run("put same blob in scope b", func() error { _, err := b.Put(ctx, []byte("one")); return err })
	run("put second blob in scope a", func() error { _, err := a.Put(ctx, []byte("two")); return err })
	run("grant blob to scope c", func() error { return f.Grant(ctx, "c", ref.ID) })
	run("grant blob to scope c again", func() error { return f.Grant(ctx, "c", ref.ID) })

	// A fresh handle cannot know an existing blob or marker is durable.
	g := openFile(t, f.Dir())
	state.RecordOps(g, func(op string) { cur.Ops = append(cur.Ops, op) })
	ga, _ := g.Blobs(ctx, "a")
	run("reopened handle puts an existing blob", func() error { _, err := ga.Put(ctx, []byte("one")); return err })

	got, err := json.MarshalIndent(steps, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "file_sync_order.golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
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
	if string(got) != string(want) {
		t.Fatalf("sync order differs from %s (run with -update to accept):\n%s", path, got)
	}
}
