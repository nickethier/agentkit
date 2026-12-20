package budget_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
)

func admit(t *testing.T, tree *budget.Tree, id string, estimate int64) *budget.Reservation {
	t.Helper()
	r, err := tree.Admit(context.Background(), id, estimate)
	if err != nil {
		t.Fatalf("Admit(%q, %d): %v", id, estimate, err)
	}
	return r
}

func wantTotal(t *testing.T, tree *budget.Tree, units int64, calls int) {
	t.Helper()
	if u, c := tree.Total(); u != units || c != calls {
		t.Fatalf("Total() = (%d, %d), want (%d, %d)", u, c, units, calls)
	}
}

func wantUsage(t *testing.T, tree *budget.Tree, id string, charged int64, calls int) {
	t.Helper()
	if u, c := tree.Usage(id); u != charged || c != calls {
		t.Fatalf("Usage(%q) = (%d, %d), want (%d, %d)", id, u, c, charged, calls)
	}
}

func TestAdmitWithinQuotaReservesEstimatePlusOutputAllowance(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100, OutputAllowance: 10})
	r := admit(t, tree, "exec", 40)
	if r.Units() != 50 {
		t.Fatalf("Units() = %d, want 50", r.Units())
	}
	wantTotal(t, tree, 50, 1)
	wantUsage(t, tree, "exec", 0, 1)

	// Exactly filling the quota is admitted.
	admit(t, tree, "exec", 40)
	wantTotal(t, tree, 100, 2)
}

func TestAdmitOverQuotaFailsWithErrExceeded(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100, OutputAllowance: 10})
	admit(t, tree, "exec", 60)
	if _, err := tree.Admit(context.Background(), "exec", 31); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit over quota err = %v, want ErrExceeded", err)
	}
	wantTotal(t, tree, 70, 1)
	wantUsage(t, tree, "exec", 0, 1)
}

func TestAdmitRejectsUnrepresentableReservation(t *testing.T) {
	tree := budget.NewTree(budget.Limits{OutputAllowance: 10})
	for _, estimate := range []int64{-1, 1<<63 - 5} {
		if _, err := tree.Admit(context.Background(), "exec", estimate); !errors.Is(err, budget.ErrExceeded) {
			t.Fatalf("Admit(%d) err = %v, want ErrExceeded", estimate, err)
		}
	}
	wantTotal(t, tree, 0, 0)
}

func TestAdmitHonorsCancelledContext(t *testing.T) {
	tree := budget.NewTree(budget.Limits{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tree.Admit(ctx, "exec", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Admit with cancelled ctx err = %v, want context.Canceled", err)
	}
	wantTotal(t, tree, 0, 0)
}

func TestZeroLimitsAreUnlimited(t *testing.T) {
	tree := budget.NewTree(budget.Limits{})
	for range 100 {
		admit(t, tree, "exec", 1<<40)
	}
	wantTotal(t, tree, 100<<40, 100)
}

func TestMaxModelCallsCountsTreeWide(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxModelCalls: 2})
	admit(t, tree, "a", 1).Finish(budget.Charge{Units: 1, Complete: true})
	admit(t, tree, "b", 1)
	if _, err := tree.Admit(context.Background(), "a", 1); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("third Admit err = %v, want ErrExceeded", err)
	}
	wantTotal(t, tree, 2, 2)
	wantUsage(t, tree, "a", 1, 1)
	wantUsage(t, tree, "b", 0, 1)
}

func TestFinishCompleteChargesActualUnits(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100, OutputAllowance: 10})
	r := admit(t, tree, "exec", 40)
	if !r.Finish(budget.Charge{Units: 12, Complete: true}) {
		t.Fatal("first Finish returned false")
	}
	wantTotal(t, tree, 12, 1)
	wantUsage(t, tree, "exec", 12, 1)
	// The freed reservation is available again.
	admit(t, tree, "exec", 78)
	wantTotal(t, tree, 100, 2)
}

func TestFinishCompleteAboveReservationChargesActualUnits(t *testing.T) {
	tree := budget.NewTree(budget.Limits{OutputAllowance: 10})
	admit(t, tree, "exec", 5).Finish(budget.Charge{Units: 90, Complete: true})
	wantUsage(t, tree, "exec", 90, 1)
}

func TestFinishIncompleteKeepsReservation(t *testing.T) {
	tree := budget.NewTree(budget.Limits{OutputAllowance: 10})
	admit(t, tree, "exec", 40).Finish(budget.Charge{Units: 12})
	wantUsage(t, tree, "exec", 50, 1)
	admit(t, tree, "exec", 40).Finish(budget.Charge{Units: 80})
	wantUsage(t, tree, "exec", 130, 2)
	wantTotal(t, tree, 130, 2)
}

func TestFinishNegativeUnitsChargesReservation(t *testing.T) {
	tree := budget.NewTree(budget.Limits{OutputAllowance: 10})
	admit(t, tree, "exec", 40).Finish(budget.Charge{Units: -1, Complete: true})
	wantUsage(t, tree, "exec", 50, 1)
}

func TestDoubleFinishIsNoOp(t *testing.T) {
	tree := budget.NewTree(budget.Limits{OutputAllowance: 10})
	r := admit(t, tree, "exec", 40)
	if !r.Finish(budget.Charge{Units: 7, Complete: true}) {
		t.Fatal("first Finish returned false")
	}
	if r.Finish(budget.Charge{Units: 1000}) {
		t.Fatal("second Finish returned true")
	}
	wantTotal(t, tree, 7, 1)
	wantUsage(t, tree, "exec", 7, 1)
}

func TestRestoreSetsUsage(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 1000})
	tree.Restore("exec", 300, 4)
	tree.Restore("exec", 300, 4)
	wantUsage(t, tree, "exec", 300, 4)
	wantTotal(t, tree, 300, 4)

	// Restore replaces in-process figures rather than adding to them.
	admit(t, tree, "exec", 50).Finish(budget.Charge{Units: 50, Complete: true})
	tree.Restore("exec", 320, 5)
	wantUsage(t, tree, "exec", 320, 5)
	wantTotal(t, tree, 320, 5)
}

func TestRestoreCountsAgainstLimits(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100, MaxModelCalls: 5})
	tree.Restore("exec", 90, 1)
	if _, err := tree.Admit(context.Background(), "other", 11); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit over restored quota err = %v, want ErrExceeded", err)
	}
	admit(t, tree, "other", 10)

	tree.Restore("exec", 0, 4)
	if _, err := tree.Admit(context.Background(), "other", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit over restored calls err = %v, want ErrExceeded", err)
	}
	wantTotal(t, tree, 10, 5)
}

func TestRestoreCannotReopenTreeSaturatedByAnotherExecution(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100})
	ra := admit(t, tree, "a", 0)
	rb := admit(t, tree, "b", 0)
	ra.Finish(budget.Charge{Units: math.MaxInt64, Complete: true})
	rb.Finish(budget.Charge{Units: math.MaxInt64, Complete: true})

	tree.Restore("a", 0, 1)
	wantUsage(t, tree, "b", math.MaxInt64, 1)
	wantTotal(t, tree, math.MaxInt64, 2)
	if _, err := tree.Admit(context.Background(), "c", 1); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit after restore err = %v, want ErrExceeded", err)
	}
}

func TestRestoreSaturatesOverflowingFigures(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: 100, MaxModelCalls: 2})
	tree.Restore("a", math.MaxInt64, math.MaxInt)
	tree.Restore("b", math.MaxInt64, 1)
	tree.Restore("c", 10, 0)
	wantTotal(t, tree, math.MaxInt64, math.MaxInt)
	if _, err := tree.Admit(context.Background(), "d", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit after saturating restore err = %v, want ErrExceeded", err)
	}

	// Only the call limit is saturated: a token-unlimited tree still refuses.
	calls := budget.NewTree(budget.Limits{MaxModelCalls: 2})
	calls.Restore("a", 0, math.MaxInt)
	calls.Restore("b", 0, 1)
	wantTotal(t, calls, 0, math.MaxInt)
	if _, err := calls.Admit(context.Background(), "c", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit after saturating call restore err = %v, want ErrExceeded", err)
	}
}

func TestRestoredTokenOverflowAtMaximumQuota(t *testing.T) {
	tree := budget.NewTree(budget.Limits{TokenQuota: math.MaxInt64})
	tree.Restore("a", math.MaxInt64, 1)
	tree.Restore("b", math.MaxInt64, 1)
	tree.Restore("c", 10, 1)
	tree.Restore("c", 0, 1)
	if _, err := tree.Admit(context.Background(), "d", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit(d, 0) err = %v, want ErrExceeded", err)
	}

	// An exact maximum is not overflow: it fills the quota but stays usable.
	exact := budget.NewTree(budget.Limits{TokenQuota: math.MaxInt64})
	exact.Restore("a", math.MaxInt64, 1)
	admit(t, exact, "b", 0)
}

func TestRestoredCallOverflowAtMaximumLimit(t *testing.T) {
	tree := budget.NewTree(budget.Limits{MaxModelCalls: math.MaxInt})
	tree.Restore("a", 0, math.MaxInt)
	tree.Restore("b", 0, math.MaxInt)
	tree.Restore("c", 0, 10)
	tree.Restore("c", 0, 0)
	if _, err := tree.Admit(context.Background(), "d", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit(d, 0) err = %v, want ErrExceeded", err)
	}
}

func TestFinishedTokenOverflowAtMaximumQuota(t *testing.T) {
	// One execution's own charges overflow.
	tree := budget.NewTree(budget.Limits{TokenQuota: math.MaxInt64})
	r1 := admit(t, tree, "a", 0)
	r2 := admit(t, tree, "a", 0)
	r1.Finish(budget.Charge{Units: math.MaxInt64, Complete: true})
	r2.Finish(budget.Charge{Units: 1, Complete: true})
	if _, err := tree.Admit(context.Background(), "b", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit after per-execution overflow err = %v, want ErrExceeded", err)
	}

	// Charges plus in-flight reservations overflow.
	inflight := budget.NewTree(budget.Limits{TokenQuota: math.MaxInt64, OutputAllowance: 5})
	admit(t, inflight, "a", 0)
	inflight.Restore("b", math.MaxInt64, 1)
	if _, err := inflight.Admit(context.Background(), "c", 0); err == nil {
		t.Fatal("Admit with charged+reserved overflowing quota succeeded, want ErrExceeded")
	}
}

func TestConcurrentAdmitFinishKeepsTotalsConsistent(t *testing.T) {
	const workers, perWorker = 16, 200
	tree := budget.NewTree(budget.Limits{TokenQuota: 1 << 40, OutputAllowance: 3, MaxModelCalls: workers * perWorker})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			id := fmt.Sprintf("exec-%d", w%4)
			for i := range perWorker {
				r, err := tree.Admit(context.Background(), id, 7)
				if err != nil {
					t.Errorf("Admit: %v", err)
					return
				}
				// Alternate complete (charges 2) and incomplete (keeps 10).
				r.Finish(budget.Charge{Units: 2, Complete: i%2 == 0})
				r.Finish(budget.Charge{Units: 99, Complete: true})
			}
		})
	}
	wg.Wait()
	const calls = workers * perWorker
	wantTotal(t, tree, calls/2*2+calls/2*10, calls)
	for e := range 4 {
		wantUsage(t, tree, fmt.Sprintf("exec-%d", e), calls/4/2*2+calls/4/2*10, calls/4)
	}
	if _, err := tree.Admit(context.Background(), "exec-0", 0); !errors.Is(err, budget.ErrExceeded) {
		t.Fatalf("Admit past MaxModelCalls err = %v, want ErrExceeded", err)
	}
}

// The expected figures were produced by codemode's Conservative*Accounting
// before the adapters moved to this package.
func TestConservativeAccountingFigures(t *testing.T) {
	retries := 3
	params := core.CompleteParams{
		Model: "fixture-model", SystemPrompt: "You are a fixture.",
		Messages:  []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{&core.TextBlock{Text: "hello"}}}},
		Tools:     []core.ToolDef{{Name: "search", Description: "find things", Schema: json.RawMessage(`{"type":"object"}`)}},
		MaxTokens: 256, MaxRetries: &retries, ReasoningEffort: "low",
	}
	decision := core.DecisionInput{State: "state", Questions: map[string]core.DecisionQuestion{"q": &core.NoulQuestion{Instructions: "is it?"}}}
	usage := core.Usage{InputTokens: 100, OutputTokens: 20, CacheReadInputTokens: 30, CacheCreationInputTokens: 5}
	decisionUsage := &core.DecisionUsage{InputTokens: 7, OutputTokens: 3}

	for _, tc := range []struct {
		name       string
		a          budget.Accounting
		completion int64
	}{
		{"openai", budget.ConservativeOpenAI{FixedOverhead: 64}, 120},
		{"anthropic", budget.ConservativeAnthropic{FixedOverhead: 64}, 155},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tc.a.EstimateCompletion(params); err != nil || got != 323 {
				t.Fatalf("EstimateCompletion = (%d, %v), want (323, nil)", got, err)
			}
			if got, err := tc.a.EstimateDecision(decision); err != nil || got != 139 {
				t.Fatalf("EstimateDecision = (%d, %v), want (139, nil)", got, err)
			}
			if got := tc.a.Completion(usage, nil); got != (budget.Charge{Units: tc.completion}) {
				t.Fatalf("Completion = %+v, want {Units:%d}", got, tc.completion)
			}
			if got := tc.a.Decision(decisionUsage, nil); got != (budget.Charge{Units: 10}) {
				t.Fatalf("Decision = %+v, want {Units:10}", got)
			}
			if got := tc.a.Decision(nil, nil); got != (budget.Charge{}) {
				t.Fatalf("Decision(nil) = %+v, want zero", got)
			}
		})
	}
	if _, err := (budget.ConservativeOpenAI{}).EstimateCompletion(params); err == nil {
		t.Fatal("zero overhead estimate succeeded")
	}
}
