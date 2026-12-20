package inproc_test

import (
	"errors"
	"testing"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness/inproc"
)

// failingDecisionEstimate cannot estimate decisions.
type failingDecisionEstimate struct{ budget.Accounting }

func (failingDecisionEstimate) EstimateDecision(core.DecisionInput) (int64, error) {
	return 0, errors.New("no decision estimate")
}

// New refuses Accounting that cannot estimate a minimal request, instead of
// failing every execution later with BUDGET_EXCEEDED.
func TestNewRejectsUnusableAccounting(t *testing.T) {
	cases := []struct {
		name string
		edit func(*inproc.Config)
	}{
		{"zero_overhead", func(c *inproc.Config) { c.Accounting = budget.ConservativeOpenAI{} }},
		{"zero_overhead_anthropic", func(c *inproc.Config) { c.Accounting = budget.ConservativeAnthropic{} }},
		{"decision_estimate_fails", func(c *inproc.Config) {
			c.Decider = fakeDecider{}
			c.Accounting = failingDecisionEstimate{c.Accounting}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(newCompleter())
			tc.edit(&f.cfg)
			if h, err := inproc.New(f.cfg); err == nil {
				_ = h.Close()
				t.Fatal("New accepted Accounting that cannot estimate a minimal request")
			}
		})
	}
	// The decision estimate matters only with a Decider.
	f := newFixture(newCompleter())
	f.cfg.Accounting = failingDecisionEstimate{f.cfg.Accounting}
	h, err := inproc.New(f.cfg)
	if err != nil {
		t.Fatalf("New without a Decider: %v", err)
	}
	_ = h.Close()
}
