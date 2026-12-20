package statetest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/nickethier/agentkit/state"
)

// ErrCrashed is returned by a Crashing provider at and after its crash point.
var ErrCrashed = errors.New("statetest: crashed")

// Crashing wraps Inner and fails the At-th mutation (1-based, counting
// Blobs.Put, Provider.Grant and KV.Commit across all scopes) to simulate a
// process crash. Before=true fails without mutating; Before=false mutates,
// then fails, as if the process died before seeing the reply. After the
// crash every call returns ErrCrashed. At = 0 never crashes, which makes
// Crashing a plain mutation counter.
type Crashing struct {
	Inner  state.Provider
	At     int
	Before bool

	mu        sync.Mutex
	calls     int
	mutations int
	crashed   bool
}

// Mutations returns how many mutations reached Inner successfully.
func (c *Crashing) Mutations() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mutations
}

// mutate runs fn as one counted mutation.
func (c *Crashing) mutate(fn func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crashed {
		return ErrCrashed
	}
	c.calls++
	crashNow := c.At > 0 && c.calls == c.At
	if crashNow && c.Before {
		c.crashed = true
		return ErrCrashed
	}
	err := fn()
	if err == nil {
		c.mutations++
	}
	if crashNow {
		c.crashed = true
		return ErrCrashed
	}
	return err
}

// read runs fn unless the provider has crashed.
func (c *Crashing) read(fn func() error) error {
	c.mu.Lock()
	crashed := c.crashed
	c.mu.Unlock()
	if crashed {
		return ErrCrashed
	}
	return fn()
}

func (c *Crashing) KV(ctx context.Context, scope string) (state.KV, error) {
	var kv state.KV
	err := c.read(func() (err error) { kv, err = c.Inner.KV(ctx, scope); return err })
	if err != nil {
		return nil, err
	}
	return crashingKV{c: c, inner: kv}, nil
}

func (c *Crashing) Blobs(ctx context.Context, scope string) (state.Blobs, error) {
	var b state.Blobs
	err := c.read(func() (err error) { b, err = c.Inner.Blobs(ctx, scope); return err })
	if err != nil {
		return nil, err
	}
	return crashingBlobs{c: c, inner: b}, nil
}

func (c *Crashing) Grant(ctx context.Context, to, id string) error {
	return c.mutate(func() error { return c.Inner.Grant(ctx, to, id) })
}

type crashingKV struct {
	c     *Crashing
	inner state.KV
}

func (k crashingKV) Head(ctx context.Context) (rev uint64, err error) {
	err = k.c.read(func() (err error) { rev, err = k.inner.Head(ctx); return err })
	return rev, err
}

func (k crashingKV) At(ctx context.Context, rev uint64) (m map[string]json.RawMessage, err error) {
	err = k.c.read(func() (err error) { m, err = k.inner.At(ctx, rev); return err })
	return m, err
}

func (k crashingKV) Commit(ctx context.Context, base uint64, cm state.Commit) (rev uint64, err error) {
	err = k.c.mutate(func() (err error) { rev, err = k.inner.Commit(ctx, base, cm); return err })
	if err != nil {
		return 0, err
	}
	return rev, nil
}

type crashingBlobs struct {
	c     *Crashing
	inner state.Blobs
}

func (b crashingBlobs) Put(ctx context.Context, data []byte) (ref state.Ref, err error) {
	err = b.c.mutate(func() (err error) { ref, err = b.inner.Put(ctx, data); return err })
	if err != nil {
		return state.Ref{}, err
	}
	return ref, nil
}

func (b crashingBlobs) Get(ctx context.Context, id string, off, n int64) (data []byte, err error) {
	err = b.c.read(func() (err error) { data, err = b.inner.Get(ctx, id, off, n); return err })
	return data, err
}

func (b crashingBlobs) Stat(ctx context.Context, id string) (ref state.Ref, err error) {
	err = b.c.read(func() (err error) { ref, err = b.inner.Stat(ctx, id); return err })
	return ref, err
}
