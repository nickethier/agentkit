package budget

import "errors"

// Child admission errors.
var (
	// ErrMaxDepth reports a child that would be deeper than Limits.MaxDepth.
	ErrMaxDepth = errors.New("budget: max recursion depth")
	// ErrTooManyChildren reports a child that would exceed
	// MaxActiveChildrenPerParent, MaxActiveChildren or MaxChildren.
	ErrTooManyChildren = errors.New("budget: too many children")
	// ErrChildConflict reports a child ID already registered under another
	// parent.
	ErrChildConflict = errors.New("budget: child registered under another parent")
)

// child is one registered child execution.
type child struct {
	parent, root string
	depth        int
	active       bool
}

// rootCounts are the structural counts of one root's tree.
type rootCounts struct{ active, total int }

// AdmitChild registers childID under parentID if MaxDepth,
// MaxActiveChildrenPerParent, MaxActiveChildren and MaxChildren all allow
// it; the counts are per root, where an unregistered parent is a root at
// depth 0. Admitting a child already registered under parentID returns nil
// without counting it again, so a retried spawn is accepted even when the
// caps have since filled; under another parent it is ErrChildConflict.
func (t *Tree) AdmitChild(parentID, childID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.children[childID]; ok {
		if c.parent != parentID {
			return ErrChildConflict
		}
		return nil
	}
	root, depth := t.lineageLocked(parentID)
	depth++
	l, counts := t.limits, t.roots[root]
	switch {
	case l.MaxDepth > 0 && depth > l.MaxDepth:
		return ErrMaxDepth
	case l.MaxActiveChildrenPerParent > 0 && t.activeOf[parentID] >= l.MaxActiveChildrenPerParent,
		l.MaxActiveChildren > 0 && counts.active >= l.MaxActiveChildren,
		l.MaxChildren > 0 && counts.total >= l.MaxChildren:
		return ErrTooManyChildren
	}
	t.registerLocked(childID, child{parent: parentID, root: root, depth: depth, active: true})
	return nil
}

// EndChild marks a registered child terminal, freeing its active slots; it
// still counts toward MaxChildren. Ending an unknown or already ended child
// does nothing.
func (t *Tree) EndChild(childID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.children[childID]
	if !ok || !c.active {
		return
	}
	t.unregisterLocked(childID)
	c.active = false
	t.registerLocked(childID, c)
}

// ReleaseChild removes a child that was admitted but never created, so it
// counts toward no limit.
func (t *Tree) ReleaseChild(childID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.children[childID]; ok {
		t.unregisterLocked(childID)
	}
}

// RestoreChild sets childID's registration from a journal fold without
// checking limits: restoring twice, or after an admission, never double
// counts. Depth is taken from parentID's registration, so restore parents
// before their children.
func (t *Tree) RestoreChild(parentID, childID string, active bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.children[childID]; ok {
		t.unregisterLocked(childID)
	}
	root, depth := t.lineageLocked(parentID)
	t.registerLocked(childID, child{parent: parentID, root: root, depth: depth + 1, active: active})
}

// Depth returns a registered child's depth below its root; 0 for a root or
// an unregistered ID.
func (t *Tree) Depth(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, depth := t.lineageLocked(id)
	return depth
}

// Root returns a registered child's root; an unregistered ID is its own
// root.
func (t *Tree) Root(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	root, _ := t.lineageLocked(id)
	return root
}

// lineageLocked returns id's root and depth: its registration, or itself at
// depth 0 when unregistered. Callers hold t.mu.
func (t *Tree) lineageLocked(id string) (string, int) {
	if c, ok := t.children[id]; ok {
		return c.root, c.depth
	}
	return id, 0
}

// registerLocked adds c's counts and records it. Callers hold t.mu and have
// removed any previous registration of id.
func (t *Tree) registerLocked(id string, c child) {
	t.children[id] = c
	counts := t.roots[c.root]
	counts.total++
	if c.active {
		counts.active++
		t.activeOf[c.parent]++
	}
	t.roots[c.root] = counts
}

// unregisterLocked removes id's registration and its counts. Callers hold
// t.mu and know id is registered.
func (t *Tree) unregisterLocked(id string) {
	c := t.children[id]
	delete(t.children, id)
	counts := t.roots[c.root]
	counts.total--
	if c.active {
		counts.active--
		if t.activeOf[c.parent]--; t.activeOf[c.parent] == 0 {
			delete(t.activeOf, c.parent)
		}
	}
	t.roots[c.root] = counts
}
