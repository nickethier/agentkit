// Package budget is the tree-wide ledger: it admits model calls against a
// token quota and call limit, converts reservations into charges, admits
// child executions against structural limits, and restores per-execution
// usage and child registrations rebuilt from a journal on resume.
package budget

import (
	"context"
	"errors"
	"math"
	"sync"
)

// Limits bounds model calls and child executions across a whole execution
// tree. A zero value for any field means that dimension is unlimited. The
// token quota and call limit span every execution the Tree serves; the
// child limits apply to each root's tree separately.
type Limits struct {
	// TokenQuota bounds charged plus reserved admission units tree-wide.
	TokenQuota int64
	// OutputAllowance is added to each call's input estimate on admission,
	// because output size is unknown until the call finishes.
	OutputAllowance int64
	// MaxModelCalls bounds admitted completions and decisions tree-wide.
	MaxModelCalls int
	// MaxDepth bounds a child's depth below its root (the root is depth 0).
	MaxDepth int
	// MaxActiveChildrenPerParent bounds one parent's non-terminal children.
	MaxActiveChildrenPerParent int
	// MaxActiveChildren bounds the non-terminal children in one root's tree.
	MaxActiveChildren int
	// MaxChildren bounds the children ever created in one root's tree.
	MaxChildren int
}

// ErrExceeded reports that admitting a call would exceed the tree's limits.
var ErrExceeded = errors.New("budget: exceeded")

// Tree is a concurrency-safe ledger of admitted model calls for one execution
// tree. Charged units and call counts are tracked per execution so a resumed
// execution can restore its own figures without double counting; tree-wide
// charged and call totals are derived from those records with saturating
// sums, so restoring one execution can never undo a saturation another
// execution caused.
type Tree struct {
	mu       sync.Mutex
	limits   Limits
	reserved int64
	usage    map[string]executionUsage
	// children, roots and activeOf are the child registrations, each
	// root's structural counts, and each parent's active children.
	children map[string]child
	roots    map[string]rootCounts
	activeOf map[string]int
}

type executionUsage struct {
	charged int64
	calls   int
	// overflowed records that charged saturated in Finish, so an actual
	// usage above the maximum is not mistaken for exactly the maximum.
	overflowed bool
}

// NewTree returns an empty ledger enforcing l.
func NewTree(l Limits) *Tree {
	return &Tree{
		limits:   l,
		usage:    make(map[string]executionUsage),
		children: make(map[string]child),
		roots:    make(map[string]rootCounts),
		activeOf: make(map[string]int),
	}
}

// Limits returns the limits the tree enforces, so callers that share a tree
// can check how it reserves without mutating it.
func (t *Tree) Limits() Limits { return t.limits }

// Admit reserves estimate+OutputAllowance and counts one call for
// executionID. It returns ErrExceeded when the reservation would exceed
// TokenQuota, the call would exceed MaxModelCalls, or the reservation is not
// representable, and ctx's error when ctx is already done.
func (t *Tree) Admit(ctx context.Context, executionID string, estimate int64) (*Reservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reservation, err := checkedAdd(estimate, t.limits.OutputAllowance)
	if err != nil {
		return nil, ErrExceeded
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	reserved, err := checkedAdd(t.reserved, reservation)
	if err != nil {
		return nil, ErrExceeded
	}
	s := t.sumsLocked()
	used, err := checkedAdd(s.charged, t.reserved)
	if q := t.limits.TokenQuota; q > 0 && (s.chargedOverflowed || err != nil || used > q || reservation > q-used) {
		return nil, ErrExceeded
	}
	if m := t.limits.MaxModelCalls; m > 0 && (s.callsOverflowed || s.calls >= m) {
		return nil, ErrExceeded
	}
	t.reserved = reserved
	u := t.usage[executionID]
	u.calls = saturatingAddInt(u.calls, 1)
	t.usage[executionID] = u
	return &Reservation{tree: t, executionID: executionID, units: reservation}, nil
}

// Reservation holds admission units for one in-flight model call until
// Finish converts them into a charge.
type Reservation struct {
	tree        *Tree
	executionID string
	units       int64
	finished    bool
}

// Units returns the reserved admission units.
func (r *Reservation) Units() int64 { return r.units }

// Finish converts the reservation into a charge. A complete charge replaces
// the reservation with c.Units. Incomplete charges retain max(c.Units,
// reserved), because the provider may have billed more than it reported, and
// negative units fail closed to the reservation. A second call is a no-op and
// returns false.
func (r *Reservation) Finish(c Charge) bool {
	t := r.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if r.finished {
		return false
	}
	r.finished = true
	charged := c.Units
	if charged < 0 {
		charged = r.units
	}
	if !c.Complete {
		charged = max(charged, r.units)
	}
	t.reserved -= r.units
	u := t.usage[r.executionID]
	sum, err := checkedAdd(u.charged, charged)
	if err != nil {
		sum, u.overflowed = math.MaxInt64, true
	}
	u.charged = sum
	t.usage[r.executionID] = u
	return true
}

// Restore sets (not adds) an execution's charged units and call count,
// replacing any in-process figures, so restoring a journal fold twice or
// resuming in the same process cannot double count. In-flight reservations
// are unaffected.
func (t *Tree) Restore(executionID string, charged int64, calls int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usage[executionID] = executionUsage{charged: charged, calls: calls}
}

// Usage returns an execution's charged units and admitted call count.
func (t *Tree) Usage(executionID string) (charged int64, calls int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := t.usage[executionID]
	return u.charged, u.calls
}

// Total returns tree-wide charged+reserved units and calls.
func (t *Tree) Total() (units int64, calls int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.sumsLocked()
	return saturatingAdd(s.charged, t.reserved), s.calls
}

// treeSums is the tree-wide charged and call totals. Each total saturates at
// its maximum, and its overflowed flag records whether the true total
// exceeded that maximum, which an exact maximum does not.
type treeSums struct {
	charged           int64
	chargedOverflowed bool
	calls             int
	callsOverflowed   bool
}

// sumsLocked derives tree-wide totals from the per-execution records. An
// overflowed total refuses every admission against a nonzero limit; negative
// restored figures count as overflow so they fail closed. Callers hold t.mu.
func (t *Tree) sumsLocked() treeSums {
	var s treeSums
	for _, u := range t.usage {
		if u.overflowed {
			s.chargedOverflowed = true
		}
		if sum, err := checkedAdd(s.charged, u.charged); err == nil {
			s.charged = sum
		} else {
			s.charged, s.chargedOverflowed = math.MaxInt64, true
		}
		if u.calls < 0 || s.calls > math.MaxInt-u.calls {
			s.calls, s.callsOverflowed = math.MaxInt, true
		} else {
			s.calls += u.calls
		}
	}
	return s
}

func checkedAdd(a, b int64) (int64, error) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, errors.New("budget arithmetic overflow")
	}
	return a + b, nil
}

// saturatingAdd clamps an overflowing sum to the maximum for reporting;
// admission tracks overflow separately and does not rely on the clamp.
func saturatingAdd(a, b int64) int64 {
	if s, err := checkedAdd(a, b); err == nil {
		return s
	}
	return math.MaxInt64
}

// saturatingAddInt clamps an overflowing call count to the maximum. Admit
// only increments counts it has checked are below a nonzero call limit, so
// the clamp matters only for unlimited trees.
func saturatingAddInt(a, b int) int {
	if a < 0 || b < 0 || a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}
