package journaltest_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
)

func event(label string) []journal.Event {
	payload, _ := json.Marshal(map[string]string{"label": label})
	return []journal.Event{{Kind: "test.event.v1", At: time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC), Payload: payload}}
}

func head(t *testing.T, j journal.Journal, stream string) uint64 {
	t.Helper()
	recs, err := j.Range(t.Context(), stream, 0, 0)
	if err != nil {
		t.Fatalf("Range(%q): %v", stream, err)
	}
	if len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].Seq
}

func assertCrashedAfter(t *testing.T, c *journaltest.Crashing) {
	t.Helper()
	if _, err := c.Append(t.Context(), "a", 0, event("later")); !errors.Is(err, journaltest.ErrCrashed) {
		t.Fatalf("Append after crash err = %v, want ErrCrashed", err)
	}
	if _, err := c.Range(t.Context(), "a", 0, 0); !errors.Is(err, journaltest.ErrCrashed) {
		t.Fatalf("Range after crash err = %v, want ErrCrashed", err)
	}
}

func TestCrashingBeforeLeavesHeadUnchanged(t *testing.T) {
	inner := journal.NewMemory()
	c := &journaltest.Crashing{Inner: inner, At: 3, Before: true}
	if _, err := c.Append(t.Context(), "a", 0, event("1")); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if _, err := c.Append(t.Context(), "b", 0, event("2")); err != nil {
		t.Fatalf("append 2: %v", err)
	}
	if _, err := c.Append(t.Context(), "a", 1, event("3")); !errors.Is(err, journaltest.ErrCrashed) {
		t.Fatalf("append 3 err = %v, want ErrCrashed", err)
	}
	if got := head(t, inner, "a"); got != 1 {
		t.Fatalf("inner head(a) = %d, want 1", got)
	}
	if got := c.Appends(); got != 2 {
		t.Fatalf("Appends = %d, want 2", got)
	}
	assertCrashedAfter(t, c)
	if got := c.Appends(); got != 2 {
		t.Fatalf("Appends after crash = %d, want 2", got)
	}
}

func TestCrashingAfterLeavesRecordWritten(t *testing.T) {
	inner := journal.NewMemory()
	c := &journaltest.Crashing{Inner: inner, At: 2}
	if _, err := c.Append(t.Context(), "a", 0, event("1")); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if _, err := c.Append(t.Context(), "b", 0, event("2")); !errors.Is(err, journaltest.ErrCrashed) {
		t.Fatalf("append 2 err = %v, want ErrCrashed", err)
	}
	if got := head(t, inner, "b"); got != 1 {
		t.Fatalf("inner head(b) = %d, want 1", got)
	}
	if got := c.Appends(); got != 2 {
		t.Fatalf("Appends = %d, want 2", got)
	}
	assertCrashedAfter(t, c)
	if got := c.Appends(); got != 2 {
		t.Fatalf("Appends after crash = %d, want 2", got)
	}
}

func TestCrashingZeroAtCountsWithoutCrashing(t *testing.T) {
	c := &journaltest.Crashing{Inner: journal.NewMemory()}
	for i := range uint64(5) {
		if _, err := c.Append(t.Context(), "a", i, event("x")); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if _, err := c.Append(t.Context(), "a", 0, event("conflict")); !errors.Is(err, journal.ErrConflict) {
		t.Fatalf("stale append err = %v, want ErrConflict", err)
	}
	if got := c.Appends(); got != 5 {
		t.Fatalf("Appends = %d, want 5", got)
	}
	if got := head(t, c, "a"); got != 5 {
		t.Fatalf("head(a) = %d, want 5", got)
	}
}

func TestCrashingPassesConformance(t *testing.T) {
	journaltest.Run(t, func(*testing.T) journal.Journal {
		return &journaltest.Crashing{Inner: journal.NewMemory()}
	})
}
