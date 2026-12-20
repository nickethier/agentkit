package codeexec

import (
	"encoding/json"
	"errors"

	"github.com/nickethier/agentkit/core"
)

// ClassificationLimits configures trusted classification caps. Zero takes the
// default; positive values may only tighten it.
type ClassificationLimits struct {
	MaxActive      int
	MaxCalls       int
	MaxQuestions   int
	MaxInputBytes  int
	MaxResultBytes int
}

// Default classification limits apply per script, not across the process.
const (
	DefaultClassificationMaxActive      = 4
	DefaultClassificationMaxCalls       = 64
	DefaultClassificationMaxQuestions   = 32
	DefaultClassificationMaxInputBytes  = 1 << 20
	DefaultClassificationMaxResultBytes = 2 << 20
)

// checkClassification validates classification input against the
// classification limits when the script calls classify. It returns the
// decoded input, or the rejection message scripts see.
func (s *scriptState) checkClassification(argsJSON string) (core.DecisionInput, string) {
	limits := s.opts.ClassificationLimits
	if len(argsJSON) > limits.MaxInputBytes {
		return core.DecisionInput{}, "classification input exceeds limit"
	}
	var in core.DecisionInput
	var envelope struct {
		Questions map[string]json.RawMessage `json:"questions"`
	}
	if json.Unmarshal([]byte(argsJSON), &envelope) == nil && envelope.Questions != nil && (len(envelope.Questions) == 0 || len(envelope.Questions) > limits.MaxQuestions) {
		return core.DecisionInput{}, "classification question limit exceeded"
	}
	if err := json.Unmarshal([]byte(argsJSON), &in); err != nil {
		return core.DecisionInput{}, "invalid classification input"
	}
	if err := core.ValidateDecisionInput(in); err != nil {
		return core.DecisionInput{}, "invalid classification input"
	}
	return in, ""
}

func normalizeClassificationLimits(l ClassificationLimits) (ClassificationLimits, error) {
	fields := []*int{&l.MaxActive, &l.MaxCalls, &l.MaxQuestions, &l.MaxInputBytes, &l.MaxResultBytes}
	defaults := []int{DefaultClassificationMaxActive, DefaultClassificationMaxCalls, DefaultClassificationMaxQuestions, DefaultClassificationMaxInputBytes, DefaultClassificationMaxResultBytes}
	for i, p := range fields {
		if *p < 0 || *p > defaults[i] {
			return ClassificationLimits{}, errors.New("codemode: invalid classification limits")
		}
		if *p == 0 {
			*p = defaults[i]
		}
	}
	return l, nil
}
