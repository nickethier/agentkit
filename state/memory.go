package state

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/nickethier/agentkit/journal"
)

// Memory is an in-process Provider for tests, demos and ephemeral sessions.
// Nothing survives the process. Reuse one Memory across codemode executions
// to share a session's state between them.
type Memory struct {
	kv journal.Journal

	mu       sync.Mutex
	blobs    map[string][]byte
	readable map[string]map[string]bool // scope → blob IDs
}

// NewMemory returns an empty Memory Provider.
func NewMemory() *Memory {
	return &Memory{kv: journal.NewMemory(), blobs: map[string][]byte{}, readable: map[string]map[string]bool{}}
}

// KV returns scope's KV, kept in an in-memory journal stream named scope.
func (m *Memory) KV(_ context.Context, scope string) (KV, error) {
	return NewKV(m.kv, scope)
}

// Blobs returns scope's view of the blob store.
func (m *Memory) Blobs(_ context.Context, scope string) (Blobs, error) {
	if !ValidScope(scope) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidScope, scope)
	}
	return memoryBlobs{m: m, scope: scope}, nil
}

// Grant makes id readable in scope to.
func (m *Memory) Grant(_ context.Context, to, id string) error {
	if !ValidScope(to) {
		return fmt.Errorf("%w: %q", ErrInvalidScope, to)
	}
	if !ValidID(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.blobs[id]; !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	m.markLocked(to, id)
	return nil
}

func (m *Memory) markLocked(scope, id string) {
	set := m.readable[scope]
	if set == nil {
		set = map[string]bool{}
		m.readable[scope] = set
	}
	set[id] = true
}

type memoryBlobs struct {
	m     *Memory
	scope string
}

func (b memoryBlobs) Put(_ context.Context, data []byte) (Ref, error) {
	ref := RefOf(data)
	b.m.mu.Lock()
	defer b.m.mu.Unlock()
	if _, ok := b.m.blobs[ref.ID]; !ok {
		b.m.blobs[ref.ID] = bytes.Clone(data)
	}
	b.m.markLocked(b.scope, ref.ID)
	return ref, nil
}

func (b memoryBlobs) Get(ctx context.Context, id string, off, n int64) ([]byte, error) {
	data, err := b.lookup(id)
	if err != nil {
		return nil, err
	}
	lo, hi, err := span(int64(len(data)), off, n)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(data[lo:hi]), nil
}

func (b memoryBlobs) Stat(_ context.Context, id string) (Ref, error) {
	data, err := b.lookup(id)
	if err != nil {
		return Ref{}, err
	}
	return Ref{ID: id, Size: int64(len(data))}, nil
}

func (b memoryBlobs) lookup(id string) ([]byte, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	b.m.mu.Lock()
	defer b.m.mu.Unlock()
	if !b.m.readable[b.scope][id] {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	data, ok := b.m.blobs[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s is readable but not stored", ErrCorrupt, id)
	}
	return data, nil
}

// span checks a range [off, off+n) against size and returns it cut at size.
func span(size, off, n int64) (int64, int64, error) {
	if off < 0 || n <= 0 || off > size {
		return 0, 0, fmt.Errorf("%w: offset %d, length %d, size %d", ErrRange, off, n, size)
	}
	return off, off + min(n, size-off), nil
}
