// Package journaltest checks journal.Journal implementations: Run is the
// shared conformance suite every store must pass, and Crashing injects
// process crashes around appends so resume paths can be tested.
package journaltest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/journal"
)

// Run runs the conformance suite against a fresh journal from open. Each
// subtest calls open once, so open must return an empty journal.
func Run(t *testing.T, open func(t *testing.T) journal.Journal) {
	t.Helper()

	t.Run("AppendFirst", func(t *testing.T) {
		j := open(t)
		rec, err := j.Append(t.Context(), "s", 0, events("a"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if rec.Stream != "s" || rec.Seq != 1 {
			t.Fatalf("Append = stream %q seq %d, want s 1", rec.Stream, rec.Seq)
		}
		assertEvents(t, rec.Events, events("a"))
	})

	t.Run("AppendSequence", func(t *testing.T) {
		j := open(t)
		for i := range uint64(5) {
			rec, err := j.Append(t.Context(), "s", i, events(string(rune('a'+i))))
			if err != nil {
				t.Fatalf("Append at %d: %v", i, err)
			}
			if rec.Seq != i+1 {
				t.Fatalf("Append at %d = seq %d, want %d", i, rec.Seq, i+1)
			}
		}
		recs := mustRange(t, j, "s", 0, 0)
		if got := seqs(recs); !equalSeqs(got, []uint64{1, 2, 3, 4, 5}) {
			t.Fatalf("Range seqs = %v, want 1..5", got)
		}
		for i, rec := range recs {
			assertEvents(t, rec.Events, events(string(rune('a'+i))))
		}
	})

	t.Run("StaleExpectedConflicts", func(t *testing.T) {
		j := open(t)
		mustAppend(t, j, "s", 0, events("a"))
		mustAppend(t, j, "s", 1, events("b"))
		if _, err := j.Append(t.Context(), "s", 1, events("c")); !errors.Is(err, journal.ErrConflict) {
			t.Fatalf("stale Append err = %v, want ErrConflict", err)
		}
		if _, err := j.Append(t.Context(), "s", 5, events("c")); !errors.Is(err, journal.ErrConflict) {
			t.Fatalf("future Append err = %v, want ErrConflict", err)
		}
		if got := seqs(mustRange(t, j, "s", 0, 0)); !equalSeqs(got, []uint64{1, 2}) {
			t.Fatalf("Range seqs = %v, want [1 2]", got)
		}
	})

	t.Run("IdenticalRetrySucceeds", func(t *testing.T) {
		j := open(t)
		first := mustAppend(t, j, "s", 0, events("a", "b"))
		mustAppend(t, j, "s", 1, events("c"))
		again, err := j.Append(t.Context(), "s", 0, events("a", "b"))
		if err != nil {
			t.Fatalf("identical retry: %v", err)
		}
		if again.Stream != first.Stream || again.Seq != first.Seq {
			t.Fatalf("retry = stream %q seq %d, want %q %d", again.Stream, again.Seq, first.Stream, first.Seq)
		}
		assertEvents(t, again.Events, first.Events)
		if got := seqs(mustRange(t, j, "s", 0, 0)); !equalSeqs(got, []uint64{1, 2}) {
			t.Fatalf("Range seqs = %v, want [1 2]", got)
		}
	})

	t.Run("DifferentRetryConflicts", func(t *testing.T) {
		j := open(t)
		mustAppend(t, j, "s", 0, events("a"))
		if _, err := j.Append(t.Context(), "s", 0, events("different")); !errors.Is(err, journal.ErrConflict) {
			t.Fatalf("different retry err = %v, want ErrConflict", err)
		}
		recs := mustRange(t, j, "s", 0, 0)
		if len(recs) != 1 {
			t.Fatalf("Range len = %d, want 1", len(recs))
		}
		assertEvents(t, recs[0].Events, events("a"))
	})

	t.Run("TimestampsNormalizedToUTC", func(t *testing.T) {
		j := open(t)
		loc := time.FixedZone("UTC+5", 5*60*60)
		instant := time.Date(2026, 10, 14, 12, 30, 0, 123456789, time.UTC)
		local := []journal.Event{{Kind: "test.event.v1", At: instant.In(loc), Payload: json.RawMessage(`{"n":1}`)}}
		rec := mustAppend(t, j, "s", 0, local)
		if rec.Events[0].At.Location() != time.UTC || !rec.Events[0].At.Equal(instant) {
			t.Fatalf("At = %v, want %v in UTC", rec.Events[0].At, instant)
		}
		utc := []journal.Event{{Kind: "test.event.v1", At: instant, Payload: json.RawMessage(`{"n":1}`)}}
		if _, err := j.Append(t.Context(), "s", 0, utc); err != nil {
			t.Fatalf("UTC retry of same instant: %v", err)
		}
		recs := mustRange(t, j, "s", 0, 0)
		if len(recs) != 1 || recs[0].Events[0].At.Location() != time.UTC || !recs[0].Events[0].At.Equal(instant) {
			t.Fatalf("Range = %+v, want one record at %v UTC", recs, instant)
		}
	})

	t.Run("PayloadComparatorRejectsTrailingContent", func(t *testing.T) {
		want := json.RawMessage(`{"n":1}`)
		for _, got := range []string{`{"n":1}garbage`, `{"n":1}{"extra":2}`} {
			if jsonEqual(json.RawMessage(got), want) {
				t.Fatalf("payload comparator treats %s as equal to %s", got, want)
			}
		}
	})

	t.Run("LargeIntegersRoundTrip", func(t *testing.T) {
		j := open(t)
		at := time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)
		payload := json.RawMessage(`{"big":9007199254740993,"neg":-9007199254740993}`)
		rounded := json.RawMessage(`{"big":9007199254740992,"neg":-9007199254740992}`)
		if jsonEqual(payload, rounded) {
			t.Fatal("payload comparator treats distinct integers beyond 2^53 as equal")
		}
		want := []journal.Event{{Kind: "test.event.v1", At: at, Payload: payload}}
		rec := mustAppend(t, j, "s", 0, want)
		assertEvents(t, rec.Events, want)
		recs := mustRange(t, j, "s", 0, 0)
		if len(recs) != 1 {
			t.Fatalf("Range len = %d, want 1", len(recs))
		}
		assertEvents(t, recs[0].Events, want)
	})

	t.Run("RangePaging", func(t *testing.T) {
		j := open(t)
		for i := range uint64(10) {
			mustAppend(t, j, "s", i, events("e"))
		}
		if got := seqs(mustRange(t, j, "s", 3, 4)); !equalSeqs(got, []uint64{4, 5, 6, 7}) {
			t.Fatalf("Range(3, 4) seqs = %v, want [4 5 6 7]", got)
		}
		if got := seqs(mustRange(t, j, "s", 8, 0)); !equalSeqs(got, []uint64{9, 10}) {
			t.Fatalf("Range(8, 0) seqs = %v, want [9 10]", got)
		}
		if got := seqs(mustRange(t, j, "s", 7, -1)); !equalSeqs(got, []uint64{8, 9, 10}) {
			t.Fatalf("Range(7, -1) seqs = %v, want [8 9 10]", got)
		}
		if got := mustRange(t, j, "s", 10, 0); len(got) != 0 {
			t.Fatalf("Range(10, 0) = %v, want empty", seqs(got))
		}
		if got := mustRange(t, j, "s", 50, 3); len(got) != 0 {
			t.Fatalf("Range(50, 3) = %v, want empty", seqs(got))
		}
	})

	t.Run("RangeUnknownStream", func(t *testing.T) {
		j := open(t)
		if got := mustRange(t, j, "never-written", 0, 0); len(got) != 0 {
			t.Fatalf("Range = %v, want empty", seqs(got))
		}
	})

	t.Run("InvalidStreamRejected", func(t *testing.T) {
		j := open(t)
		for _, name := range []string{"", "-x", strings.Repeat("a", 256), "a b"} {
			if journal.ValidStream(name) {
				t.Errorf("ValidStream(%q) = true, want false", name)
			}
			if _, err := j.Append(t.Context(), name, 0, events("a")); !errors.Is(err, journal.ErrInvalidStream) {
				t.Errorf("Append(%q) err = %v, want ErrInvalidStream", name, err)
			}
			if _, err := j.Range(t.Context(), name, 0, 0); !errors.Is(err, journal.ErrInvalidStream) {
				t.Errorf("Range(%q) err = %v, want ErrInvalidStream", name, err)
			}
		}
		for _, name := range []string{"a", strings.Repeat("a", 255), "exec:root/code#1.v-2_x"} {
			if !journal.ValidStream(name) {
				t.Errorf("ValidStream(%q) = false, want true", name)
			}
		}
	})

	t.Run("InvalidEventRejected", func(t *testing.T) {
		j := open(t)
		at := time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC)
		cases := map[string][]journal.Event{
			"empty events":        {},
			"nil events":          nil,
			"empty kind":          {{Kind: "", At: at, Payload: json.RawMessage(`{}`)}},
			"kind without suffix": {{Kind: "code.op.settled", At: at, Payload: json.RawMessage(`{}`)}},
			"kind version zero":   {{Kind: "code.op.v0", At: at, Payload: json.RawMessage(`{}`)}},
			"kind single segment": {{Kind: "code.v1", At: at, Payload: json.RawMessage(`{}`)}},
			"kind uppercase":      {{Kind: "Code.op.v1", At: at, Payload: json.RawMessage(`{}`)}},
			"invalid JSON":        {{Kind: "code.op.v1", At: at, Payload: json.RawMessage(`{"a":`)}},
			"missing payload":     {{Kind: "code.op.v1", At: at}},
			"one bad of two":      {{Kind: "code.op.v1", At: at, Payload: json.RawMessage(`{}`)}, {Kind: "bad", At: at, Payload: json.RawMessage(`{}`)}},
		}
		for name, evs := range cases {
			if _, err := j.Append(t.Context(), "s", 0, evs); !errors.Is(err, journal.ErrInvalidEvent) {
				t.Errorf("%s: Append err = %v, want ErrInvalidEvent", name, err)
			}
		}
		if got := mustRange(t, j, "s", 0, 0); len(got) != 0 {
			t.Fatalf("Range after rejected appends = %v, want empty", seqs(got))
		}
	})

	t.Run("StreamsIndependent", func(t *testing.T) {
		j := open(t)
		mustAppend(t, j, "a", 0, events("a1"))
		mustAppend(t, j, "a", 1, events("a2"))
		rec := mustAppend(t, j, "b", 0, events("b1"))
		if rec.Seq != 1 {
			t.Fatalf("first append to b = seq %d, want 1", rec.Seq)
		}
		if got := seqs(mustRange(t, j, "a", 0, 0)); !equalSeqs(got, []uint64{1, 2}) {
			t.Fatalf("Range(a) seqs = %v, want [1 2]", got)
		}
		recs := mustRange(t, j, "b", 0, 0)
		if len(recs) != 1 || recs[0].Stream != "b" {
			t.Fatalf("Range(b) = %+v, want one record on b", recs)
		}
		assertEvents(t, recs[0].Events, events("b1"))
	})

	t.Run("ConcurrentAppendsOneWins", func(t *testing.T) {
		j := open(t)
		const writers = 16
		errs := make([]error, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Go(func() {
				_, errs[i] = j.Append(t.Context(), "s", 0, events(strings.Repeat("w", i+1)))
			})
		}
		wg.Wait()
		wins := 0
		for i, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, journal.ErrConflict):
				t.Errorf("writer %d err = %v, want nil or ErrConflict", i, err)
			}
		}
		if wins != 1 {
			t.Fatalf("winners = %d, want 1", wins)
		}
		if got := seqs(mustRange(t, j, "s", 0, 0)); !equalSeqs(got, []uint64{1}) {
			t.Fatalf("Range seqs = %v, want [1]", got)
		}
	})
}

// events returns one UTC event per label with a payload carrying the label,
// so different labels encode to different bytes.
func events(labels ...string) []journal.Event {
	at := time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)
	out := make([]journal.Event, len(labels))
	for i, label := range labels {
		payload, _ := json.Marshal(map[string]string{"label": label})
		out[i] = journal.Event{Kind: "test.event.v1", OperationID: "op-" + label, At: at.Add(time.Duration(i) * time.Second), Payload: payload}
	}
	return out
}

func mustAppend(t *testing.T, j journal.Journal, stream string, expected uint64, evs []journal.Event) journal.Record {
	t.Helper()
	rec, err := j.Append(t.Context(), stream, expected, evs)
	if err != nil {
		t.Fatalf("Append(%q, %d): %v", stream, expected, err)
	}
	return rec
}

func mustRange(t *testing.T, j journal.Journal, stream string, after uint64, limit int) []journal.Record {
	t.Helper()
	recs, err := j.Range(t.Context(), stream, after, limit)
	if err != nil {
		t.Fatalf("Range(%q, %d, %d): %v", stream, after, limit, err)
	}
	for _, rec := range recs {
		if rec.Stream != stream {
			t.Fatalf("Range(%q) returned record on stream %q", stream, rec.Stream)
		}
	}
	return recs
}

func seqs(recs []journal.Record) []uint64 {
	out := make([]uint64, len(recs))
	for i, rec := range recs {
		out[i] = rec.Seq
	}
	return out
}

func equalSeqs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// assertEvents compares events by meaning: same kind, operation, instant,
// and compacted payload.
func assertEvents(t *testing.T, got, want []journal.Event) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.Kind || g.OperationID != w.OperationID || !g.At.Equal(w.At) || !jsonEqual(g.Payload, w.Payload) {
			t.Fatalf("event %d = %+v, want %+v", i, g, w)
		}
	}
}

// jsonEqual compares JSON values ignoring whitespace and key order. Numbers
// are compared by their literal tokens, so a store that rounds integers beyond
// float64 precision fails.
func jsonEqual(a, b json.RawMessage) bool {
	x, errX := canonicalJSON(a)
	y, errY := canonicalJSON(b)
	return errX == nil && errY == nil && x == y
}

func canonicalJSON(data json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("trailing content after JSON value (%v)", err)
	}
	out, err := json.Marshal(v)
	return string(out), err
}
