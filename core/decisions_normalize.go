package core

import (
	"bytes"
	"encoding/json"
)

// DecisionEncodingError keeps caller encoding failures inspectable without
// including custom encoder or payload contents in its message.
type DecisionEncodingError struct {
	cause         error
	jsonStructure bool
}

func (e *DecisionEncodingError) Error() string {
	if e.jsonStructure {
		return errDecisionJSON.Error()
	}
	return "decision: invalid input encoding"
}
func (e *DecisionEncodingError) Unwrap() error { return e.cause }
func (e *DecisionEncodingError) Is(target error) bool {
	return e.jsonStructure && target == errDecisionJSON
}

func normalizeDecisionValue(value any, nullable bool) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, &DecisionEncodingError{cause: err}
	}
	if !validDecisionRaw(raw, nullable) {
		return nil, errDecisionInput
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var next any
	if err := d.Decode(&next); err != nil {
		return nil, &DecisionEncodingError{cause: err}
	}
	return next, nil
}

// NormalizeDecisionInput validates and snapshots all caller-owned JSON values.
// Custom encoders are called once per supplied value; the returned snapshot is
// independent of the request. Callers must not mutate input during this call.
func NormalizeDecisionInput(in DecisionInput) (DecisionInput, error) {
	var next DecisionInput
	var err error
	next.State, err = normalizeDecisionValue(in.State, false)
	if err != nil {
		return DecisionInput{}, err
	}
	if len(in.Questions) == 0 {
		return DecisionInput{}, errDecisionInput
	}
	next.Questions = make(map[string]DecisionQuestion, len(in.Questions))
	for id, q := range in.Questions {
		next.Questions[id], err = normalizeDecisionQuestion(q)
		if err != nil {
			return DecisionInput{}, err
		}
	}
	return next, nil
}
func normalizeDecisionQuestion(question DecisionQuestion) (DecisionQuestion, error) {
	switch q := question.(type) {
	case *ChoiceQuestion:
		if q == nil || len(q.Criteria) == 0 {
			return nil, errDecisionInput
		}
		instructions, err := normalizeDecisionValue(q.Instructions, false)
		if err != nil {
			return nil, err
		}
		criteria := make(map[string]any, len(q.Criteria))
		for label, value := range q.Criteria {
			criteria[label], err = normalizeDecisionValue(value, true)
			if err != nil {
				return nil, err
			}
		}
		return &ChoiceQuestion{Instructions: instructions, Criteria: criteria}, nil
	case *ScoreQuestion:
		if q == nil || len(q.Criteria) == 0 {
			return nil, errDecisionInput
		}
		instructions, err := normalizeDecisionValue(q.Instructions, false)
		if err != nil {
			return nil, err
		}
		criteria := make([]any, len(q.Criteria))
		for i, value := range q.Criteria {
			criteria[i], err = normalizeDecisionValue(value, false)
			if err != nil {
				return nil, err
			}
		}
		return &ScoreQuestion{Instructions: instructions, Criteria: criteria}, nil
	case *NoulQuestion:
		if q == nil {
			return nil, errDecisionInput
		}
		instructions, err := normalizeDecisionValue(q.Instructions, false)
		if err != nil {
			return nil, err
		}
		next := &NoulQuestion{Instructions: instructions}
		if q.Criteria != nil {
			yes, err := normalizeDecisionValue(q.Criteria.True, false)
			if err != nil {
				return nil, err
			}
			no, err := normalizeDecisionValue(q.Criteria.False, false)
			if err != nil {
				return nil, err
			}
			next.Criteria = &NoulCriteria{True: yes, False: no}
		}
		return next, nil
	default:
		return nil, errDecisionInput
	}
}
