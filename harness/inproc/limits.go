package inproc

import (
	"fmt"
	"sync"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
)

// limitUsage is what counts against an execution's own limits: admitted
// model attempts, completions and classify admissions alike and retries
// included, the input attempts count (see attemptInput), and the output
// tokens calls reported. It is rebuilt from the journal alone, so a resumed
// execution is limited as the live one was.
type limitUsage struct{ calls, input, output int64 }

// add sums u and v, saturating; a negative reported count fails closed to
// the maximum.
func (u limitUsage) add(v limitUsage) limitUsage {
	return limitUsage{
		calls:  saturatingAdd(u.calls, v.calls),
		input:  saturatingAdd(u.input, v.input),
		output: saturatingAdd(u.output, v.output),
	}
}

// attemptInput is the input an admitted attempt counts against
// MaxInputTokens: the input it reported if it succeeded with usage, and
// otherwise at least its admitted input estimate. A failed, interrupted or
// abandoned call may have been billed without reporting it, and absence of
// usage is not a refund.
func attemptInput(reported, estimate int64, succeeded bool) int64 {
	if succeeded {
		return reported
	}
	return max(reported, estimate)
}

// reportedInput is the input tokens a classify call reported, or zero.
func reportedInput(u *core.DecisionUsage) int64 {
	if u == nil {
		return 0
	}
	return u.InputTokens
}

// reportedOutput is the output tokens a classify call reported, or zero.
func reportedOutput(u *core.DecisionUsage) int64 {
	if u == nil {
		return 0
	}
	return u.OutputTokens
}

// exceededLimit names the limit of l a call whose input is estimated at
// inputEstimate would exceed after used, or returns "" if it fits. Every
// call counts toward MaxModelCalls; MaxOutputTokens refuses once reported
// output reaches it, since a call's output is bounded separately by its
// MaxTokens; MaxInputTokens refuses a call whose estimate does not fit
// what the input earlier attempts count (see attemptInput) has left.
func exceededLimit(l harness.Limits, used limitUsage, inputEstimate int64) string {
	switch {
	case l.MaxModelCalls > 0 && used.calls >= int64(l.MaxModelCalls):
		return "model call limit reached"
	case l.MaxOutputTokens > 0 && used.output >= l.MaxOutputTokens:
		return "output token limit reached"
	case l.MaxInputTokens > 0 && (inputEstimate < 0 || used.input > l.MaxInputTokens || inputEstimate > l.MaxInputTokens-used.input):
		return "input token limit reached"
	}
	return ""
}

// executionLimits enforces an execution's own limits on the classify calls
// a running script makes. Admissions run on the VM owner goroutine and
// usage reports on call goroutines, so it is locked. Calls are keyed by
// operation ID, which a call's Admit and Call contexts share.
type executionLimits struct {
	limits harness.Limits

	mu sync.Mutex
	// base is the usage journaled before the running script continued;
	// live is what the script's calls have added since.
	base, live limitUsage
	// estimates holds the input estimate of each admitted call that has
	// neither returned nor been finished; reservedInput is their sum, so
	// concurrent calls cannot each fit the same remaining input.
	estimates     map[string]int64
	reservedInput int64
}

// reset starts counting a script from base.
func (l *executionLimits) reset(base limitUsage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.base, l.live, l.estimates, l.reservedInput = base, limitUsage{}, map[string]int64{}, 0
}

// admit counts call id with input estimate, or refuses it with an error
// wrapping budget.ErrExceeded, which the script sees as BUDGET_EXCEEDED.
func (l *executionLimits) admit(id string, estimate int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	used := l.base.add(l.live)
	used.input = saturatingAdd(used.input, l.reservedInput)
	if msg := exceededLimit(l.limits, used, estimate); msg != "" {
		return fmt.Errorf("%w: %s", budget.ErrExceeded, msg)
	}
	l.live.calls++
	l.estimates[id] = estimate
	l.reservedInput = saturatingAdd(l.reservedInput, estimate)
	return nil
}

// refuse undoes admit for a call the budget tree refused.
func (l *executionLimits) refuse(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live.calls--
	l.release(id)
}

// report counts what call id returned: the output it reported and the
// input attemptInput gives it. A call no longer admitted, such as one
// abandoned before it returned, counts what it reported.
func (l *executionLimits) report(id string, u *core.DecisionUsage, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	input := reportedInput(u)
	if estimate, ok := l.release(id); ok {
		input = attemptInput(input, estimate, err == nil && u != nil)
	}
	l.live = l.live.add(limitUsage{input: input, output: reportedOutput(u)})
}

// finish counts the input estimate of call id if it was finished without
// returning, since it may have run; a call that returned was counted by
// report.
func (l *executionLimits) finish(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if estimate, ok := l.release(id); ok {
		l.live.input = saturatingAdd(l.live.input, estimate)
	}
}

// release drops call id's reserved input estimate and returns it.
func (l *executionLimits) release(id string) (int64, bool) {
	estimate, ok := l.estimates[id]
	if ok {
		delete(l.estimates, id)
		l.reservedInput -= estimate
	}
	return estimate, ok
}
