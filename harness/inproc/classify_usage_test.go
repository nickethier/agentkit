package inproc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/harness/inproc"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// billedDecider fails every call after the provider billed it.
type billedDecider struct {
	result core.DecisionResult
	err    error
}

func (d billedDecider) Decide(context.Context, core.DecisionInput) (core.DecisionResult, error) {
	return d.result, d.err
}

// A classify call that fails after reporting usage above its reservation is
// charged the reported usage, in the tree and in the journal, and the usage
// is kept on the op.
func TestFailedClassifyChargesReportedUsage(t *testing.T) {
	billed := &core.DecisionUsage{InputTokens: 50000, OutputTokens: 100}
	cases := []struct {
		name    string
		decider billedDecider
	}{
		{"provider_error", billedDecider{result: core.DecisionResult{Usage: billed}, err: errors.New("provider failure after billing")}},
		// No answers: the result fails validation.
		{"invalid_result", billedDecider{result: core.DecisionResult{Model: "decider", Usage: billed}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(newCompleter(script("call_1", classifyCode), script("call_2", `agent.complete("done")`)))
			f.cfg.Decider = tc.decider
			f.cfg.Accounting = fixedDecisionEstimate{Accounting: f.cfg.Accounting, units: 5000}
			tree := budget.NewTree(budget.Limits{})
			f.cfg.Budget = tree
			id := "classify-billed-" + tc.name
			if _, err := runToEnd(t, f, request(id, harness.Limits{MaxTurns: 5})); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			var settled *codeexec.OpSettled
			for _, e := range codeEvents(t, f.journal, id+"/t1") {
				if e.Kind == codeexec.KindOpSettled {
					p := decode[codeexec.OpSettled](t, e)
					settled = &p
				}
			}
			if settled == nil || settled.OK || settled.Charge == nil || *settled.Charge != 50100 {
				t.Fatalf("op.settled = %+v, want a failed op charged 50100", settled)
			}
			if settled.Usage == nil || *settled.Usage != *billed {
				t.Fatalf("op.settled usage = %+v, want %+v", settled.Usage, billed)
			}
			var model int64
			for _, e := range f.events(t, id, kindCommitted) {
				model += decode[inproc.ModelCommitted](t, e).Charge.Units
			}
			if charged, _ := tree.Usage(id); charged != model+50100 {
				t.Fatalf("tree charged = %d, want %d (model %d + classify 50100)", charged, model+50100, model)
			}
			// A rebuild from the journal agrees with the live ledger.
			if units, _ := journalLedger(t, f.journal, id); units != model+50100 {
				t.Fatalf("journal ledger = %d, want %d", units, model+50100)
			}
		})
	}
}
