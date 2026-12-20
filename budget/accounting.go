package budget

import (
	"encoding/json"
	"errors"

	"github.com/nickethier/agentkit/core"
)

// Accounting supplies host token-count admission units, not billing cost.
// Use one consistent adapter for a Completer and Decider pairing so estimates
// and charges are in the same units.
type Accounting interface {
	EstimateCompletion(core.CompleteParams) (int64, error)
	EstimateDecision(core.DecisionInput) (int64, error)
	Completion(core.Usage, error) Charge
	Decision(*core.DecisionUsage, error) Charge
}

// Charge is an effective charge in admission units; Complete false means the
// usage was not fully reported and the units are conservative. Absence of
// usage is not a refund.
type Charge struct {
	Units    int64 `json:"units"`
	Complete bool  `json:"complete"`
}

// ConservativeOpenAI uses UTF-8 serialized bytes plus a positive
// host-selected overhead for admission. This is not a tokenizer accuracy claim.
// Cache-read tokens are a subset of OpenAI input tokens, not additional spend.
type ConservativeOpenAI struct{ FixedOverhead int64 }

// ConservativeAnthropic uses Anthropic's disjoint input/cache counters.
// Use a single consistent adapter for the configured Completer/Decider pairing.
type ConservativeAnthropic struct{ FixedOverhead int64 }

func estimateInput(v any, overhead int64) (int64, error) {
	if overhead <= 0 {
		return 0, errors.New("invalid accounting overhead")
	}
	// The caller bounds the request envelope before estimation/admission.
	b, err := json.Marshal(v)
	if err != nil {
		return 0, errors.New("invalid accounting input")
	}
	return checkedAdd(int64(len(b)), overhead)
}

// EstimateCompletion returns the admission estimate for a completion request.
func (a ConservativeOpenAI) EstimateCompletion(p core.CompleteParams) (int64, error) {
	// Retry policy is host-side request metadata, not model input.
	p.MaxRetries = nil
	return estimateInput(p, a.FixedOverhead)
}

// EstimateDecision returns the admission estimate for a decision request.
func (a ConservativeOpenAI) EstimateDecision(p core.DecisionInput) (int64, error) {
	return estimateInput(p, a.FixedOverhead)
}

// EstimateCompletion returns the admission estimate for a completion request.
func (a ConservativeAnthropic) EstimateCompletion(p core.CompleteParams) (int64, error) {
	// Retry policy is host-side request metadata, not model input.
	p.MaxRetries = nil
	return estimateInput(p, a.FixedOverhead)
}

// EstimateDecision returns the admission estimate for a decision request.
func (a ConservativeAnthropic) EstimateDecision(p core.DecisionInput) (int64, error) {
	return estimateInput(p, a.FixedOverhead)
}

func usageCharge(units ...int64) Charge {
	var total int64
	for _, n := range units {
		var err error
		total, err = checkedAdd(total, n)
		if err != nil {
			return Charge{Units: -1}
		}
	}
	return Charge{Units: total}
}

// Completion converts reported completion usage into a charge.
func (ConservativeOpenAI) Completion(u core.Usage, _ error) Charge {
	// Validate even subset counters: malformed native envelopes fail closed.
	if u.CacheReadInputTokens < 0 || u.CacheCreationInputTokens < 0 {
		return Charge{Units: -1}
	}
	return usageCharge(int64(u.InputTokens), int64(u.OutputTokens))
}

// Completion converts reported completion usage into a charge.
func (ConservativeAnthropic) Completion(u core.Usage, _ error) Charge {
	return usageCharge(int64(u.InputTokens), int64(u.CacheReadInputTokens), int64(u.CacheCreationInputTokens), int64(u.OutputTokens))
}

func decisionCharge(u *core.DecisionUsage) Charge {
	if u == nil {
		return Charge{}
	}
	return usageCharge(u.InputTokens, u.OutputTokens)
}

// Decision converts reported decision usage into a charge.
func (ConservativeOpenAI) Decision(u *core.DecisionUsage, _ error) Charge {
	return decisionCharge(u)
}

// Decision converts reported decision usage into a charge.
func (ConservativeAnthropic) Decision(u *core.DecisionUsage, _ error) Charge {
	return decisionCharge(u)
}
