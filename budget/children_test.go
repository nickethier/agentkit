package budget_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nickethier/agentkit/budget"
)

// Ways the child ledger could fail, each covered below:
//   - a child admitted past MaxDepth, MaxActiveChildrenPerParent,
//     MaxActiveChildren or MaxChildren;
//   - a terminal child still holding an active slot, or no longer counting
//     toward MaxChildren;
//   - a repeated admission (a spawn retried after a crash) counting twice, or
//     being refused because the caps filled after the first admission;
//   - one root's children counting against another root in a shared tree;
//   - a restore from the journal double counting, being refused by limits,
//     or losing depth for later admissions;
//   - a refused or released admission leaving a registration behind;
//   - concurrent admissions overshooting a cap.

func admitChild(t *testing.T, tree *budget.Tree, parent, child string) {
	t.Helper()
	if err := tree.AdmitChild(parent, child); err != nil {
		t.Fatalf("AdmitChild(%q, %q): %v", parent, child, err)
	}
}

func wantRefused(t *testing.T, tree *budget.Tree, parent, child string, want error) {
	t.Helper()
	if err := tree.AdmitChild(parent, child); !errors.Is(err, want) {
		t.Fatalf("AdmitChild(%q, %q) = %v, want %v", parent, child, err, want)
	}
	if d := tree.Depth(child); d != 0 {
		t.Fatalf("refused child %q has depth %d, want 0 (unregistered)", child, d)
	}
}

func TestChildDepth(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxDepth: 2})
	admitChild(t, tree, "root", "a")
	admitChild(t, tree, "a", "aa")
	for id, want := range map[string]int{"root": 0, "a": 1, "aa": 2, "unknown": 0} {
		if d := tree.Depth(id); d != want {
			t.Errorf("Depth(%q) = %d, want %d", id, d, want)
		}
	}
	for id, want := range map[string]string{"root": "root", "a": "root", "aa": "root", "unknown": "unknown"} {
		if r := tree.Root(id); r != want {
			t.Errorf("Root(%q) = %q, want %q", id, r, want)
		}
	}
	wantRefused(t, tree, "aa", "aaa", budget.ErrMaxDepth)
}

func TestActiveChildrenPerParent(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxActiveChildrenPerParent: 2})
	admitChild(t, tree, "root", "a")
	admitChild(t, tree, "root", "b")
	wantRefused(t, tree, "root", "c", budget.ErrTooManyChildren)
	// Another parent in the same tree has its own allowance.
	admitChild(t, tree, "a", "aa")
	admitChild(t, tree, "a", "ab")
	// A terminal child frees its slot.
	tree.EndChild("a")
	admitChild(t, tree, "root", "c")
	// Ending twice, or ending an unknown child, changes nothing.
	tree.EndChild("a")
	tree.EndChild("unknown")
	wantRefused(t, tree, "root", "d", budget.ErrTooManyChildren)
}

func TestActiveChildrenPerTree(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxActiveChildren: 3})
	admitChild(t, tree, "root", "a")
	admitChild(t, tree, "root", "b")
	admitChild(t, tree, "a", "aa")
	wantRefused(t, tree, "b", "ba", budget.ErrTooManyChildren)
	tree.EndChild("aa")
	admitChild(t, tree, "b", "ba")
}

func TestTotalChildrenCountsTerminal(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxChildren: 2})
	admitChild(t, tree, "root", "a")
	tree.EndChild("a")
	admitChild(t, tree, "root", "b")
	tree.EndChild("b")
	wantRefused(t, tree, "root", "c", budget.ErrTooManyChildren)
}

// A retried spawn admits the same child again: it is accepted without
// counting, even once the caps are full.
func TestAdmitChildIdempotent(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxActiveChildrenPerParent: 1, MaxActiveChildren: 1, MaxChildren: 1})
	admitChild(t, tree, "root", "a")
	admitChild(t, tree, "root", "a")
	tree.EndChild("a")
	admitChild(t, tree, "root", "a")
	// The same ID under a different parent is a different dispatch.
	if err := tree.AdmitChild("other-root", "a"); !errors.Is(err, budget.ErrChildConflict) {
		t.Fatalf("AdmitChild of a known child under another parent = %v, want ErrChildConflict", err)
	}
}

func TestRootsAreIsolated(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxActiveChildren: 1, MaxChildren: 1})
	admitChild(t, tree, "root-1", "a")
	admitChild(t, tree, "root-2", "b")
	wantRefused(t, tree, "a", "aa", budget.ErrTooManyChildren)
	wantRefused(t, tree, "b", "ba", budget.ErrTooManyChildren)
}

// Restore rebuilds registrations from a journal fold: it bypasses limits,
// sets rather than adds, and restores depth for later admissions.
func TestRestoreChild(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxDepth: 2, MaxActiveChildren: 2, MaxChildren: 4})
	tree.RestoreChild("root", "a", true)
	tree.RestoreChild("a", "aa", true)
	tree.RestoreChild("root", "b", false)
	// Restoring again, in any order, never double counts.
	tree.RestoreChild("a", "aa", true)
	tree.RestoreChild("root", "a", true)
	if d := tree.Depth("aa"); d != 2 {
		t.Fatalf("Depth(aa) = %d, want 2", d)
	}
	wantRefused(t, tree, "aa", "aaa", budget.ErrMaxDepth)
	wantRefused(t, tree, "root", "c", budget.ErrTooManyChildren) // a and aa active
	tree.RestoreChild("a", "aa", false)
	admitChild(t, tree, "root", "c") // fourth child, second active
	wantRefused(t, tree, "root", "d", budget.ErrTooManyChildren)
}

func TestRestoreBypassesLimits(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxDepth: 1, MaxActiveChildren: 1, MaxChildren: 1})
	tree.RestoreChild("root", "a", true)
	tree.RestoreChild("a", "aa", true)
	tree.RestoreChild("root", "b", true)
	if d := tree.Depth("aa"); d != 2 {
		t.Fatalf("Depth(aa) = %d, want 2", d)
	}
	wantRefused(t, tree, "root", "c", budget.ErrTooManyChildren)
}

func TestReleaseChild(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxChildren: 1})
	admitChild(t, tree, "root", "a")
	tree.ReleaseChild("a")
	if d := tree.Depth("a"); d != 0 {
		t.Fatalf("released child has depth %d, want 0", d)
	}
	admitChild(t, tree, "root", "b")
}

func TestConcurrentAdmissionsRespectCaps(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxActiveChildrenPerParent: 3})
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if tree.AdmitChild("root", fmt.Sprintf("c%d", i)) == nil {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	if n := admitted.Load(); n != 3 {
		t.Fatalf("admitted %d children, want 3", n)
	}
}
