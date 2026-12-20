// Package journal is the harness's append-only durable store. Each stream is
// a sequence of records; a record is one atomic batch of events, and sequence
// numbers count records, not events. Appends are compare-and-set on the
// stream head, and an identical retry at an occupied position succeeds so a
// writer that lost the reply to a successful append can retry safely.
package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Event is one journaled fact. At comes from the caller's clock; the journal
// never reads the clock, so a retried append encodes to identical bytes.
type Event struct {
	// Kind names the event type with a version suffix, e.g. "code.op.settled.v1".
	Kind string `json:"kind"`
	// OperationID links the event to the operation it describes, if any.
	OperationID string `json:"op,omitempty"`
	// At is when the event happened; it is stored in UTC.
	At time.Time `json:"at"`
	// Payload is the event body and must be valid JSON.
	Payload json.RawMessage `json:"payload"`
}

// Record is the unit of atomic append: the events written at one sequence
// position of a stream. Seq starts at 1.
type Record struct {
	Stream string  `json:"stream"`
	Seq    uint64  `json:"seq"`
	Events []Event `json:"events"`
}

// Journal is an append-only store of per-stream record sequences.
type Journal interface {
	// Append writes events as one record at expected+1, where expected is the
	// caller's view of the stream head. An identical retry at that position
	// returns the stored record; different bytes or a different head return
	// ErrConflict.
	Append(ctx context.Context, stream string, expected uint64, events []Event) (Record, error)
	// Range returns records with Seq > after, in order, at most limit
	// (<= 0: all). An unknown stream has no records.
	Range(ctx context.Context, stream string, after uint64, limit int) ([]Record, error)
}

var (
	// ErrConflict reports that an append lost the compare-and-set: the head
	// differs from expected and the position does not hold identical bytes.
	ErrConflict = errors.New("journal: conflict")
	// ErrCorrupt reports stored data that cannot be decoded.
	ErrCorrupt = errors.New("journal: corrupt")
	// ErrInvalidStream reports a stream name that fails ValidStream.
	ErrInvalidStream = errors.New("journal: invalid stream")
	// ErrInvalidEvent reports an empty batch or an event with a malformed
	// kind or payload.
	ErrInvalidEvent = errors.New("journal: invalid event")
)

var (
	streamPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,254}$`)
	kindPattern   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+\.v[1-9][0-9]*$`)
)

// ValidStream reports whether name is a legal stream name. Names are limited
// to a portable character set so every store can map them to keys or files.
func ValidStream(name string) bool {
	return streamPattern.MatchString(name)
}

// Encode returns the canonical bytes of r, which stores persist and compare
// for identical-retry checks. It normalizes each At to UTC and rejects an
// invalid stream name or events.
func Encode(r Record) ([]byte, error) {
	if !ValidStream(r.Stream) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidStream, r.Stream)
	}
	if len(r.Events) == 0 {
		return nil, fmt.Errorf("%w: record has no events", ErrInvalidEvent)
	}
	events := make([]Event, len(r.Events))
	for i, e := range r.Events {
		if !kindPattern.MatchString(e.Kind) {
			return nil, fmt.Errorf("%w: event %d kind %q", ErrInvalidEvent, i, e.Kind)
		}
		if !json.Valid(e.Payload) {
			return nil, fmt.Errorf("%w: event %d payload is not valid JSON", ErrInvalidEvent, i)
		}
		e.At = e.At.UTC()
		events[i] = e
	}
	r.Events = events
	data, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	return data, nil
}

// decode parses bytes produced by Encode.
func decode(data []byte) (Record, error) {
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{}, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return r, nil
}
