package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
)

var errDecisionJSON = errors.New("decision: invalid JSON structure")

func decisionFields(data []byte, allowed ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errDecisionJSON
	}
	for key := range fields {
		found := false
		for _, a := range allowed {
			if key == a {
				found = true
				break
			}
		}
		if !found {
			return nil, errDecisionJSON
		}
	}
	return fields, nil
}
func requiredDecisionField(fields map[string]json.RawMessage, key string) (json.RawMessage, error) {
	raw, ok := fields[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errDecisionJSON
	}
	return raw, nil
}
func decodeDecisionField(fields map[string]json.RawMessage, key string, target any, required bool) error {
	if _, ok := fields[key]; !ok && !required {
		return nil
	}
	raw, err := requiredDecisionField(fields, key)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return errDecisionJSON
	}
	return nil
}
func decisionType(fields map[string]json.RawMessage) (string, error) {
	var typ string
	err := decodeDecisionField(fields, "type", &typ, true)
	return typ, err
}
func requireDecisionType(fields map[string]json.RawMessage, want string) error {
	typ, err := decisionType(fields)
	if err != nil || typ != want {
		return errDecisionJSON
	}
	return nil
}

// UnmarshalJSON strictly decodes noul and requires actual numeric presence.
func (a *NoulAnswer) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "noul")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "noul"); err != nil {
		return err
	}
	var next NoulAnswer
	if err := decodeDecisionField(f, "noul", &next.Noul, true); err != nil {
		return err
	}
	*a = next
	return nil
}

func validateDecisionUsage(u *DecisionUsage) error {
	if u == nil || u.InputTokens < 0 || u.OutputTokens < 0 || (u.Cost != nil && (math.IsNaN(*u.Cost) || math.IsInf(*u.Cost, 0))) {
		return errDecisionResult
	}
	return nil
}

// UnmarshalJSON requires nonnegative integer counters and finite optional cost.
func (u *DecisionUsage) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "input_tokens", "output_tokens", "cost")
	if err != nil {
		return err
	}
	var next DecisionUsage
	if err := decodeDecisionField(f, "input_tokens", &next.InputTokens, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "output_tokens", &next.OutputTokens, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "cost", &next.Cost, false); err != nil {
		return err
	}
	if err := validateDecisionUsage(&next); err != nil {
		return err
	}
	*u = next
	return nil
}

func encodeDecision(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, &DecisionEncodingError{cause: err, jsonStructure: true}
	}
	return data, nil
}

// MarshalJSON encodes a validated model-free request.
func (in DecisionInput) MarshalJSON() ([]byte, error) {
	next, err := NormalizeDecisionInput(in)
	if err != nil {
		return nil, err
	}
	type inputWire DecisionInput
	return encodeDecision(inputWire(next))
}

// UnmarshalJSON strictly decodes and validates a model-free request.
func (in *DecisionInput) UnmarshalJSON(data []byte) error {
	fields, err := decisionFields(data, "state", "questions")
	if err != nil {
		return err
	}
	var next DecisionInput
	if err := decodeDecisionField(fields, "state", &next.State, true); err != nil {
		return err
	}
	var wires map[string]json.RawMessage
	if err := decodeDecisionField(fields, "questions", &wires, true); err != nil {
		return err
	}
	next.Questions = make(map[string]DecisionQuestion, len(wires))
	for id, wire := range wires {
		header, err := decisionFields(wire, "type", "instructions", "criteria")
		if err != nil {
			return err
		}
		typ, err := decisionType(header)
		if err != nil {
			return err
		}
		var question DecisionQuestion
		switch typ {
		case "choice":
			question = &ChoiceQuestion{}
		case "score":
			question = &ScoreQuestion{}
		case "noul":
			question = &NoulQuestion{}
		default:
			return errDecisionJSON
		}
		if err := json.Unmarshal(wire, question); err != nil {
			return errDecisionJSON
		}
		next.Questions[id] = question
	}
	if err := ValidateDecisionInput(next); err != nil {
		return err
	}
	*in = next
	return nil
}

// MarshalJSON encodes a choice question with a fixed discriminator.
func (q *ChoiceQuestion) MarshalJSON() ([]byte, error) {
	snapshot, err := normalizeDecisionQuestion(q)
	if err != nil {
		return nil, err
	}
	q = snapshot.(*ChoiceQuestion)
	return encodeDecision(map[string]any{"type": "choice", "instructions": q.Instructions, "criteria": q.Criteria})
}

// UnmarshalJSON strictly decodes a choice question.
func (q *ChoiceQuestion) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "instructions", "criteria")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "choice"); err != nil {
		return err
	}
	var next ChoiceQuestion
	if err := decodeDecisionField(f, "instructions", &next.Instructions, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "criteria", &next.Criteria, true); err != nil {
		return err
	}
	if err := validateDecisionQuestion(&next); err != nil {
		return err
	}
	*q = next
	return nil
}

// MarshalJSON encodes a score question, preserving rubric order.
func (q *ScoreQuestion) MarshalJSON() ([]byte, error) {
	snapshot, err := normalizeDecisionQuestion(q)
	if err != nil {
		return nil, err
	}
	q = snapshot.(*ScoreQuestion)
	return encodeDecision(map[string]any{"type": "score", "instructions": q.Instructions, "criteria": q.Criteria})
}

// UnmarshalJSON strictly decodes a score question.
func (q *ScoreQuestion) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "instructions", "criteria")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "score"); err != nil {
		return err
	}
	var next ScoreQuestion
	if err := decodeDecisionField(f, "instructions", &next.Instructions, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "criteria", &next.Criteria, true); err != nil {
		return err
	}
	if err := validateDecisionQuestion(&next); err != nil {
		return err
	}
	*q = next
	return nil
}

// MarshalJSON encodes a noul question without fabricating optional criteria.
func (q *NoulQuestion) MarshalJSON() ([]byte, error) {
	snapshot, err := normalizeDecisionQuestion(q)
	if err != nil {
		return nil, err
	}
	q = snapshot.(*NoulQuestion)
	f := map[string]any{"type": "noul", "instructions": q.Instructions}
	if q.Criteria != nil {
		f["criteria"] = map[string]any{"true": q.Criteria.True, "false": q.Criteria.False}
	}
	return encodeDecision(f)
}

// UnmarshalJSON strictly decodes a noul question and complete optional criteria.
func (q *NoulQuestion) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "instructions", "criteria")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "noul"); err != nil {
		return err
	}
	var next NoulQuestion
	if err := decodeDecisionField(f, "instructions", &next.Instructions, true); err != nil {
		return err
	}
	if _, present := f["criteria"]; present {
		wire, err := requiredDecisionField(f, "criteria")
		if err != nil {
			return err
		}
		c, err := decisionFields(wire, "true", "false")
		if err != nil {
			return err
		}
		next.Criteria = &NoulCriteria{}
		if err := decodeDecisionField(c, "true", &next.Criteria.True, true); err != nil {
			return err
		}
		if err := decodeDecisionField(c, "false", &next.Criteria.False, true); err != nil {
			return err
		}
	}
	if err := validateDecisionQuestion(&next); err != nil {
		return err
	}
	*q = next
	return nil
}

func decodeDecisionProbabilities(f map[string]json.RawMessage) (map[string]float64, error) {
	if _, present := f["probabilities"]; !present {
		return nil, nil
	}
	var values map[string]json.RawMessage
	if err := decodeDecisionField(f, "probabilities", &values, true); err != nil {
		return nil, err
	}
	p := make(map[string]float64, len(values))
	for label := range values {
		var number float64
		if err := decodeDecisionField(values, label, &number, true); err != nil {
			return nil, err
		}
		p[label] = number
	}
	return p, nil
}

// MarshalJSON encodes a choice answer and only supplied optional metadata.
func (a *ChoiceAnswer) MarshalJSON() ([]byte, error) {
	if a == nil {
		return nil, errDecisionResult
	}
	f := map[string]any{"type": "choice", "choice": a.Choice}
	if a.Probabilities != nil {
		f["probabilities"] = a.Probabilities
	}
	if a.Confidence != nil {
		f["confidence"] = *a.Confidence
	}
	return encodeDecision(f)
}

// UnmarshalJSON strictly decodes a choice answer with required choice presence.
func (a *ChoiceAnswer) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "choice", "probabilities", "confidence")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "choice"); err != nil {
		return err
	}
	var next ChoiceAnswer
	if err := decodeDecisionField(f, "choice", &next.Choice, true); err != nil {
		return err
	}
	next.Probabilities, err = decodeDecisionProbabilities(f)
	if err != nil {
		return err
	}
	if err := decodeDecisionField(f, "confidence", &next.Confidence, false); err != nil {
		return err
	}
	*a = next
	return nil
}

// MarshalJSON encodes a score answer, preserving zero and optional map presence.
func (a *ScoreAnswer) MarshalJSON() ([]byte, error) {
	if a == nil {
		return nil, errDecisionResult
	}
	f := map[string]any{"type": "score", "score": a.Score}
	if a.Probabilities != nil {
		f["probabilities"] = a.Probabilities
	}
	if a.Confidence != nil {
		f["confidence"] = *a.Confidence
	}
	if a.Legend != nil {
		f["legend"] = a.Legend
	}
	return encodeDecision(f)
}

// UnmarshalJSON strictly decodes a score answer with required score presence.
func (a *ScoreAnswer) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "type", "score", "probabilities", "confidence", "legend")
	if err != nil {
		return err
	}
	if err := requireDecisionType(f, "score"); err != nil {
		return err
	}
	var next ScoreAnswer
	if err := decodeDecisionField(f, "score", &next.Score, true); err != nil {
		return err
	}
	next.Probabilities, err = decodeDecisionProbabilities(f)
	if err != nil {
		return err
	}
	if err := decodeDecisionField(f, "confidence", &next.Confidence, false); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "legend", &next.Legend, false); err != nil {
		return err
	}
	for _, description := range next.Legend {
		if _, err := normalizeDecisionValue(description, false); err != nil {
			return errDecisionJSON
		}
	}
	*a = next
	return nil
}

// MarshalJSON encodes noul, including supplied zero.
func (a *NoulAnswer) MarshalJSON() ([]byte, error) {
	if a == nil {
		return nil, errDecisionResult
	}
	return encodeDecision(struct {
		Type string  `json:"type"`
		Noul float64 `json:"noul"`
	}{Type: "noul", Noul: a.Noul})
}

// MarshalJSON encodes a structurally complete success envelope.
func (r DecisionResult) MarshalJSON() ([]byte, error) {
	if err := validateDecisionUsage(r.Usage); err != nil {
		return nil, err
	}
	if r.Answers == nil {
		return nil, errDecisionResult
	}
	for _, answer := range r.Answers {
		switch a := answer.(type) {
		case *ChoiceAnswer:
			if a == nil {
				return nil, errDecisionResult
			}
		case *ScoreAnswer:
			if a == nil {
				return nil, errDecisionResult
			}
		case *NoulAnswer:
			if a == nil {
				return nil, errDecisionResult
			}
		default:
			return nil, errDecisionResult
		}
	}
	type resultWire DecisionResult
	return encodeDecision(resultWire(r))
}

// UnmarshalJSON strictly decodes a success envelope. Request correlation is
// checked separately by ValidateDecisionResult.
func (r *DecisionResult) UnmarshalJSON(data []byte) error {
	f, err := decisionFields(data, "model", "answers", "usage", "id", "provider")
	if err != nil {
		return err
	}
	var next DecisionResult
	if err := decodeDecisionField(f, "model", &next.Model, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "usage", &next.Usage, true); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "id", &next.ID, false); err != nil {
		return err
	}
	if err := decodeDecisionField(f, "provider", &next.Provider, false); err != nil {
		return err
	}
	var wires map[string]json.RawMessage
	if err := decodeDecisionField(f, "answers", &wires, true); err != nil {
		return err
	}
	next.Answers = make(map[string]DecisionAnswer, len(wires))
	for id, wire := range wires {
		var header map[string]json.RawMessage
		if err := json.Unmarshal(wire, &header); err != nil || header == nil {
			return errDecisionJSON
		}
		typ, err := decisionType(header)
		if err != nil {
			return err
		}
		var answer DecisionAnswer
		switch typ {
		case "choice":
			answer = &ChoiceAnswer{}
		case "score":
			answer = &ScoreAnswer{}
		case "noul":
			answer = &NoulAnswer{}
		default:
			return errDecisionJSON
		}
		if err := json.Unmarshal(wire, answer); err != nil {
			return errDecisionJSON
		}
		next.Answers[id] = answer
	}
	*r = next
	return nil
}
