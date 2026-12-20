package core

import "context"

// DecisionProbabilityTolerance is the absolute distribution/expectation tolerance.
const DecisionProbabilityTolerance = 1e-6

// Decider is a model-bound, non-streaming classification backend. On error only
// returned Usage is meaningful (cumulative reported usage, possibly absent).
// Callers must not concurrently mutate input maps or values during Decide.
type Decider interface {
	Decide(context.Context, DecisionInput) (DecisionResult, error)
}

// DecisionQuestion is a sealed union of pointer question variants.
type DecisionQuestion interface{ decisionQuestion() }

// ChoiceQuestion selects a label from described criteria.
type ChoiceQuestion struct {
	Instructions any
	Criteria     map[string]any
}

// ScoreQuestion uses an ordered rubric, including a one-level rubric.
type ScoreQuestion struct {
	Instructions any
	Criteria     []any
}

// NoulCriteria describes both possible outcomes of a yes-probability question.
type NoulCriteria struct {
	True  any
	False any
}

// NoulQuestion asks for a probability of yes; criteria may be absent.
type NoulQuestion struct {
	Instructions any
	Criteria     *NoulCriteria
}

func (*ChoiceQuestion) decisionQuestion() {}
func (*ScoreQuestion) decisionQuestion()  {}
func (*NoulQuestion) decisionQuestion()   {}

// DecisionInput is the local, model-free Decisions request projection.
// Opaque values use standard encoding/json semantics (including []byte encoding).
// State and instructions must encode as strings, objects or arrays. Only choice
// criteria may encode as null. Decoded opaque numbers are json.Number values.
type DecisionInput struct {
	State     any                         `json:"state"`
	Questions map[string]DecisionQuestion `json:"questions"`
}

// DecisionAnswer is a sealed union of pointer answer variants.
type DecisionAnswer interface{ decisionAnswer() }

// ChoiceAnswer reports a selected label and optional probability metadata.
type ChoiceAnswer struct {
	Choice        string
	Probabilities map[string]float64
	Confidence    *float64
}

// ScoreAnswer reports a fractional rubric index and optional metadata.
type ScoreAnswer struct {
	Score         float64
	Probabilities map[string]float64
	Confidence    *float64
	Legend        map[string]any
}

// NoulAnswer reports the probability of yes, including a legitimate zero.
type NoulAnswer struct{ Noul float64 }

func (*ChoiceAnswer) decisionAnswer() {}
func (*ScoreAnswer) decisionAnswer()  {}
func (*NoulAnswer) decisionAnswer()   {}

// DecisionUsage contains reported Decisions counters, distinct from Usage.
// Cost is optional and is not inferred from token counts.
type DecisionUsage struct {
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	Cost         *float64 `json:"cost,omitempty"`
}

// DecisionResult is the standard successful envelope; Usage may be nil on errors.
type DecisionResult struct {
	Model    string                    `json:"model"`
	Answers  map[string]DecisionAnswer `json:"answers"`
	Usage    *DecisionUsage            `json:"usage"`
	ID       *string                   `json:"id,omitempty"`
	Provider *string                   `json:"provider,omitempty"`
}

// NewDecisionInput validates input and retains caller-owned maps and values.
// Validation invokes custom JSON encoders; a later Decide snapshots them anew.
func NewDecisionInput(state any, questions map[string]DecisionQuestion) (DecisionInput, error) {
	in := DecisionInput{state, questions}
	return in, ValidateDecisionInput(in)
}

// NewChoiceQuestion validates a choice question, retaining supplied values.
func NewChoiceQuestion(instructions any, criteria map[string]any) (*ChoiceQuestion, error) {
	q := &ChoiceQuestion{instructions, criteria}
	return q, validateDecisionQuestion(q)
}

// NewScoreQuestion validates a score question, retaining caller-owned values
// and rubric order.
func NewScoreQuestion(instructions any, criteria []any) (*ScoreQuestion, error) {
	q := &ScoreQuestion{instructions, criteria}
	return q, validateDecisionQuestion(q)
}

// NewNoulQuestion validates a yes-probability question with optional criteria,
// retaining caller-owned values.
func NewNoulQuestion(instructions any, criteria *NoulCriteria) (*NoulQuestion, error) {
	q := &NoulQuestion{instructions, criteria}
	return q, validateDecisionQuestion(q)
}
