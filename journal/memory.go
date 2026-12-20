package journal

import (
	"bytes"
	"context"
	"fmt"
	"sync"
)

// Memory is an in-process Journal for tests and ephemeral runs. It stores the
// canonical encoding of each record, so retry and decode behave as they do in
// durable stores.
type Memory struct {
	mu      sync.Mutex
	streams map[string][][]byte
}

// NewMemory returns an empty in-memory journal.
func NewMemory() *Memory {
	return &Memory{streams: make(map[string][][]byte)}
}

// Append implements Journal.
func (m *Memory) Append(ctx context.Context, stream string, expected uint64, events []Event) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	data, err := Encode(Record{Stream: stream, Seq: expected + 1, Events: events})
	if err != nil {
		return Record{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	records := m.streams[stream]
	head := uint64(len(records))
	switch {
	case head == expected:
		m.streams[stream] = append(records, data)
	case head > expected && bytes.Equal(records[expected], data):
	default:
		return Record{}, fmt.Errorf("%w: stream %q head %d, expected %d", ErrConflict, stream, head, expected)
	}
	return decode(data)
}

// Range implements Journal.
func (m *Memory) Range(ctx context.Context, stream string, after uint64, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidStream(stream) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidStream, stream)
	}
	m.mu.Lock()
	records := m.streams[stream]
	m.mu.Unlock()
	out := []Record{}
	for i := after; i < uint64(len(records)); i++ {
		if limit > 0 && len(out) == limit {
			break
		}
		r, err := decode(records[i])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
