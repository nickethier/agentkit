package journaltest

import (
	"context"
	"errors"
	"sync"

	"github.com/nickethier/agentkit/journal"
)

// ErrCrashed is returned by a Crashing journal at and after its crash point.
var ErrCrashed = errors.New("journaltest: crashed")

// Crashing wraps Inner and fails the At-th Append (1-based, counted across
// all streams) to simulate a process crash. Before=true fails without
// writing; Before=false writes, then fails, as if the process died before
// seeing the reply. After the crash every call returns ErrCrashed. At = 0
// never crashes, which makes Crashing a plain append counter.
type Crashing struct {
	Inner  journal.Journal
	At     int
	Before bool

	mu      sync.Mutex
	calls   int
	appends int
	crashed bool
}

// Append implements journal.Journal, crashing at the configured append.
func (c *Crashing) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crashed {
		return journal.Record{}, ErrCrashed
	}
	c.calls++
	crashNow := c.At > 0 && c.calls == c.At
	if crashNow && c.Before {
		c.crashed = true
		return journal.Record{}, ErrCrashed
	}
	rec, err := c.Inner.Append(ctx, stream, expected, events)
	if err == nil {
		c.appends++
	}
	if crashNow {
		c.crashed = true
		return journal.Record{}, ErrCrashed
	}
	return rec, err
}

// Range implements journal.Journal; it fails once the journal has crashed.
func (c *Crashing) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	c.mu.Lock()
	crashed := c.crashed
	c.mu.Unlock()
	if crashed {
		return nil, ErrCrashed
	}
	return c.Inner.Range(ctx, stream, after, limit)
}

// Appends returns how many Append calls reached Inner successfully.
func (c *Crashing) Appends() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.appends
}
