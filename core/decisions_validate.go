package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sort"
	"strconv"
)

var errDecisionInput = errors.New("decision: invalid input")
var errDecisionResult = errors.New("decision: invalid result")

func validDecisionRaw(raw json.RawMessage, nullable bool) bool {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return false
	}
	if nullable && bytes.Equal(raw, []byte("null")) {
		return true
	}
	return raw[0] == '"' || raw[0] == '{' || raw[0] == '['
}

// ValidateDecisionInput validates the model-free request.
func ValidateDecisionInput(in DecisionInput) error {
	_, err := NormalizeDecisionInput(in)
	return err
}
func validateDecisionQuestion(question DecisionQuestion) error {
	_, err := normalizeDecisionQuestion(question)
	return err
}

// ValidateDecisionResult validates a successful envelope against its request.
func ValidateDecisionResult(in DecisionInput, r DecisionResult) error {
	if err := ValidateDecisionInput(in); err != nil {
		return err
	}
	if err := validateDecisionUsage(r.Usage); err != nil {
		return err
	}
	if len(r.Answers) != len(in.Questions) {
		return errDecisionResult
	}
	for id, question := range in.Questions {
		answer, ok := r.Answers[id]
		if !ok {
			return errDecisionResult
		}
		switch q := question.(type) {
		case *ChoiceQuestion:
			a, ok := answer.(*ChoiceAnswer)
			if !ok || a == nil {
				return errDecisionResult
			}
			if _, ok := q.Criteria[a.Choice]; !ok {
				return errDecisionResult
			}
			if !validDecisionConfidence(a.Confidence) {
				return errDecisionResult
			}
			if a.Probabilities != nil {
				labels := make([]string, 0, len(q.Criteria))
				for label := range q.Criteria {
					labels = append(labels, label)
				}
				sort.Strings(labels)
				if err := ValidateDecisionDistribution(labels, a.Probabilities); err != nil {
					return err
				}
				for _, label := range labels {
					if a.Probabilities[label] > a.Probabilities[a.Choice] {
						return errDecisionResult
					}
				}
			}
		case *ScoreQuestion:
			a, ok := answer.(*ScoreAnswer)
			if !ok || a == nil {
				return errDecisionResult
			}
			if math.IsNaN(a.Score) || math.IsInf(a.Score, 0) || a.Score < 0 || a.Score > float64(len(q.Criteria)-1) {
				return errDecisionResult
			}
			if !validDecisionConfidence(a.Confidence) {
				return errDecisionResult
			}
			labels := make([]string, len(q.Criteria))
			for i := range labels {
				labels[i] = strconv.Itoa(i)
			}
			if a.Probabilities != nil {
				if err := ValidateDecisionDistribution(labels, a.Probabilities); err != nil {
					return err
				}
				expected := 0.0
				for i, label := range labels {
					expected += float64(i) * a.Probabilities[label]
				}
				if math.Abs(a.Score-expected) > DecisionProbabilityTolerance {
					return errDecisionResult
				}
			}
			if a.Legend != nil {
				if len(a.Legend) != len(q.Criteria) {
					return errDecisionResult
				}
				for i, label := range labels {
					d, ok := a.Legend[label]
					if !ok || !equalDecisionDescription(d, q.Criteria[i]) {
						return errDecisionResult
					}
				}
			}
		case *NoulQuestion:
			a, ok := answer.(*NoulAnswer)
			if !ok || a == nil || !validDecisionProbability(a.Noul) {
				return errDecisionResult
			}
		default:
			return errDecisionResult
		}
	}
	return nil
}
func validDecisionProbability(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}
func validDecisionConfidence(v *float64) bool { return v == nil || validDecisionProbability(*v) }
func equalDecisionDescription(first, second any) bool {
	a, ae := json.Marshal(first)
	b, be := json.Marshal(second)
	if ae != nil || be != nil || !json.Valid(a) || !json.Valid(b) {
		return false
	}
	decode := func(raw json.RawMessage) (any, error) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		err := d.Decode(&v)
		return v, err
	}
	av, err := decode(a)
	if err != nil {
		return false
	}
	bv, err := decode(b)
	return err == nil && reflect.DeepEqual(av, bv)
}

// ValidateDecisionDistribution validates an exact-label probability distribution.
func ValidateDecisionDistribution(labels []string, p map[string]float64) error {
	if len(p) != len(labels) {
		return errDecisionResult
	}
	total := 0.0
	for _, label := range labels {
		value, ok := p[label]
		if !ok || !validDecisionProbability(value) {
			return errDecisionResult
		}
		total += value
	}
	if math.Abs(total-1) > DecisionProbabilityTolerance {
		return errDecisionResult
	}
	return nil
}
