package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestDecisionJSONNoulPresence(t *testing.T) {
	for _, wire := range []string{`{"type":"noul"}`, `{"type":"noul","noul":null}`} {
		var a NoulAnswer
		if err := json.Unmarshal([]byte(wire), &a); err == nil {
			t.Fatal("missing/null noul accepted")
		}
	}
	var a NoulAnswer
	if err := json.Unmarshal([]byte(`{"type":"noul","noul":0}`), &a); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(&a)
	if err != nil || !bytes.Contains(b, []byte(`"noul":0`)) {
		t.Fatalf("%s %v", b, err)
	}
}

func TestDecisionJSONInput(t *testing.T) {
	valid := `{"state":"","questions":{"q":{"type":"noul","instructions":""}}}`
	for name, wire := range map[string]string{
		"null": `null`, "array": `[]`, "trailing": valid + ` {}`, "missing_state": `{"questions":{"q":{"type":"noul","instructions":""}}}`,
		"null_state": `{"state":null,"questions":{"q":{"type":"noul","instructions":""}}}`, "missing_questions": `{"state":""}`, "null_questions": `{"state":"","questions":null}`, "empty_questions": `{"state":"","questions":{}}`,
		"unknown_envelope":         `{"state":"","questions":{"q":{"type":"noul","instructions":""}},"typo":1}`,
		"unknown_question":         `{"state":"","questions":{"q":{"type":"noul","instructions":"","typo":1}}}`,
		"bool":                     `{"state":"","questions":{"q":{"type":"bool","instructions":""}}}`,
		"missing_instructions":     `{"state":"","questions":{"q":{"type":"noul"}}}`,
		"null_instructions":        `{"state":"","questions":{"q":{"type":"noul","instructions":null}}}`,
		"null_criteria":            `{"state":"","questions":{"q":{"type":"noul","instructions":"","criteria":null}}}`,
		"incomplete_noul_criteria": `{"state":"","questions":{"q":{"type":"noul","instructions":"","criteria":{"true":"yes"}}}}`,
		"unknown_noul_criteria":    `{"state":"","questions":{"q":{"type":"noul","instructions":"","criteria":{"true":"yes","false":"no","typo":1}}}}`,
		"missing_choice_criteria":  `{"state":"","questions":{"q":{"type":"choice","instructions":""}}}`,
		"missing_score_criteria":   `{"state":"","questions":{"q":{"type":"score","instructions":""}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var in DecisionInput
			if err := json.Unmarshal([]byte(wire), &in); err == nil {
				t.Fatal("invalid input accepted")
			}
		})
	}
	for _, key := range []string{"model", "provider", "session_id", "trace", "user"} {
		t.Run(key, func(t *testing.T) {
			wire := valid[:len(valid)-1] + `,"` + key + `":"secret"}`
			var in DecisionInput
			if err := json.Unmarshal([]byte(wire), &in); err == nil {
				t.Fatal("routing field accepted")
			}
		})
	}
	var in DecisionInput
	if err := json.Unmarshal([]byte(valid), &in); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionJSONAnswerStructure(t *testing.T) {
	for name, wire := range map[string]string{
		"missing_choice": `{"type":"choice"}`, "null_choice": `{"type":"choice","choice":null}`, "missing_score": `{"type":"score"}`, "null_score": `{"type":"score","score":null}`,
		"unknown_choice": `{"type":"choice","choice":"x","typo":1}`, "unknown_score": `{"type":"score","score":0,"typo":1}`,
		"missing_choice_type": `{"choice":"x"}`, "missing_score_type": `{"score":0}`,
		"wrong_type": `{"type":"choice","noul":0}`, "unknown": `{"type":"noul","noul":0,"confidence":0}`,
		"null_confidence": `{"type":"choice","choice":"","confidence":null}`, "null_probabilities": `{"type":"choice","choice":"","probabilities":null}`, "null_legend": `{"type":"score","score":0,"legend":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			var target any
			switch name {
			case "unknown_choice", "missing_choice_type", "missing_choice", "null_choice", "null_confidence", "null_probabilities":
				target = &ChoiceAnswer{}
			case "unknown_score", "missing_score_type", "missing_score", "null_score", "null_legend":
				target = &ScoreAnswer{}
			default:
				target = &NoulAnswer{}
			}
			if err := json.Unmarshal([]byte(wire), target); err == nil {
				t.Fatal("invalid answer accepted")
			}
		})
	}
}

func TestDecisionJSONUsage(t *testing.T) {
	for name, wire := range map[string]string{"missing_input": `{"output_tokens":0}`, "missing_output": `{"input_tokens":0}`, "null": `null`, "null_counter": `{"input_tokens":null,"output_tokens":0}`, "fractional": `{"input_tokens":0.5,"output_tokens":0}`, "negative": `{"input_tokens":-1,"output_tokens":0}`, "null_cost": `{"input_tokens":0,"output_tokens":0,"cost":null}`, "unknown": `{"input_tokens":0,"output_tokens":0,"typo":0}`} {
		t.Run(name, func(t *testing.T) {
			var u DecisionUsage
			if err := json.Unmarshal([]byte(wire), &u); err == nil {
				t.Fatal("invalid usage accepted")
			}
		})
	}
	var u DecisionUsage
	if err := json.Unmarshal([]byte(`{"input_tokens":0,"output_tokens":0,"cost":0}`), &u); err != nil || u.Cost == nil || *u.Cost != 0 {
		t.Fatalf("%+v %v", u, err)
	}
}

func TestDecisionJSONResult(t *testing.T) {
	for name, wire := range map[string]string{"missing_model": `{"answers":{},"usage":{"input_tokens":0,"output_tokens":0}}`, "missing_usage": `{"model":"","answers":{}}`, "missing_answers": `{"model":"","usage":{"input_tokens":0,"output_tokens":0}}`, "null_model": `{"model":null,"answers":{},"usage":{"input_tokens":0,"output_tokens":0}}`, "null_answers": `{"model":"","answers":null,"usage":{"input_tokens":0,"output_tokens":0}}`, "null_usage": `{"model":"","answers":{},"usage":null}`, "null_id": `{"model":"","answers":{},"usage":{"input_tokens":0,"output_tokens":0},"id":null}`, "null_provider": `{"model":"","answers":{},"usage":{"input_tokens":0,"output_tokens":0},"provider":null}`, "unknown": `{"model":"","answers":{},"usage":{"input_tokens":0,"output_tokens":0},"typo":1}`, "bool": `{"model":"","answers":{"q":{"type":"bool","noul":0}},"usage":{"input_tokens":0,"output_tokens":0}}`} {
		t.Run(name, func(t *testing.T) {
			var r DecisionResult
			if err := json.Unmarshal([]byte(wire), &r); err == nil {
				t.Fatal("invalid result accepted")
			}
		})
	}
	var r DecisionResult
	if err := json.Unmarshal([]byte(`{"model":"","answers":{"q":{"type":"choice","choice":"","confidence":0}},"usage":{"input_tokens":0,"output_tokens":0},"id":"","provider":""}`), &r); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, literal := range []string{`"confidence":0`, `"id":""`, `"provider":""`} {
		if !bytes.Contains(b, []byte(literal)) {
			t.Fatalf("missing %s: %s", literal, b)
		}
	}
	if bytes.Contains(b, []byte(`"probabilities"`)) {
		t.Fatal("invented probabilities")
	}
}

func loadDecisionCase(t *testing.T) (DecisionInput, DecisionResult) {
	t.Helper()
	b, err := os.ReadFile("testdata/decisions-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Input  DecisionInput  `json:"input"`
		Result DecisionResult `json:"result"`
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Input, fixture.Result
}
func TestDecisionJSONRoundtrip(t *testing.T) {
	in, r := loadDecisionCase(t)
	if err := ValidateDecisionResult(in, r); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"n":9007199254740993`)) {
		t.Fatalf("rounded raw integer: %s", b)
	}
	if !bytes.Contains(b, []byte(`"__proto__"`)) || !bytes.Contains(b, []byte(`"constructor"`)) {
		t.Fatal("changed IDs")
	}
	var next DecisionInput
	if err := json.Unmarshal(b, &next); err != nil {
		t.Fatal(err)
	}
	b, err = json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var result DecisionResult
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDecisionResult(next, result); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"confidence"`, `"cost"`, `"provider"`} {
		if bytes.Contains(b, []byte(field)) {
			t.Fatalf("invented %s", field)
		}
	}
}

func TestDecisionJSONConcrete(t *testing.T) {
	cases := []struct {
		name   string
		value  any
		target any
		wire   string
	}{
		{"choice_question", &ChoiceQuestion{Instructions: map[string]any{"nested": []any{nil, json.Number("9007199254740993")}}, Criteria: map[string]any{"": nil}}, &ChoiceQuestion{}, `{"type":"choice","instructions":{"nested":[null,9007199254740993]},"criteria":{"":null}}`},
		{"score_question", &ScoreQuestion{Instructions: []any{}, Criteria: []any{"Only"}}, &ScoreQuestion{}, `{"type":"score","instructions":[],"criteria":["Only"]}`},
		{"noul_question", &NoulQuestion{Instructions: "", Criteria: &NoulCriteria{True: map[string]any{}, False: []any{}}}, &NoulQuestion{}, `{"type":"noul","instructions":"","criteria":{"true":{},"false":[]}}`},
		{"choice_answer", &ChoiceAnswer{Choice: ""}, &ChoiceAnswer{}, `{"type":"choice","choice":""}`},
		{"choice_metadata", &ChoiceAnswer{Choice: "", Probabilities: map[string]float64{}, Confidence: new(float64)}, &ChoiceAnswer{}, `{"type":"choice","choice":"","probabilities":{},"confidence":0}`},
		{"score_answer", &ScoreAnswer{Score: 0}, &ScoreAnswer{}, `{"type":"score","score":0}`},
		{"score_metadata", &ScoreAnswer{Score: 0, Probabilities: map[string]float64{}, Confidence: new(float64), Legend: map[string]any{}}, &ScoreAnswer{}, `{"type":"score","score":0,"probabilities":{},"confidence":0,"legend":{}}`},
		{"noul_answer", &NoulAnswer{Noul: 0}, &NoulAnswer{}, `{"type":"noul","noul":0}`},
	}
	for _, tt := range cases {
		t.Run(tt.name+"_encode", func(t *testing.T) {
			b, err := json.Marshal(tt.value)
			if err != nil {
				t.Fatal(err)
			}
			if !equalTestDecisionJSON(b, []byte(tt.wire)) {
				t.Fatalf("got %s want %s", b, tt.wire)
			}
		})
		t.Run(tt.name+"_decode", func(t *testing.T) {
			if err := json.Unmarshal([]byte(tt.wire), tt.target); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tt.target, tt.value) {
				t.Fatalf("got %+v want %+v", tt.target, tt.value)
			}
		})
		t.Run(tt.name+"_discriminator", func(t *testing.T) {
			wire := bytes.Replace([]byte(tt.wire), []byte(`"type":"`), []byte(`"type":"wrong-`), 1)
			if err := json.Unmarshal(wire, tt.target); err == nil {
				t.Fatal("contradicting discriminator accepted")
			}
		})
	}
}
func equalTestDecisionJSON(a, b []byte) bool {
	var av, bv any
	ad := json.NewDecoder(bytes.NewReader(a))
	ad.UseNumber()
	bd := json.NewDecoder(bytes.NewReader(b))
	bd.UseNumber()
	if ad.Decode(&av) != nil || bd.Decode(&bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func TestDecisionJSONMapValues(t *testing.T) {
	for name, wire := range map[string]string{
		"choice_null_probability": `{"type":"choice","choice":"x","probabilities":{"x":null}}`,
		"score_null_probability":  `{"type":"score","score":0,"probabilities":{"0":null}}`,
		"legend_null":             `{"type":"score","score":0,"legend":{"0":null}}`,
		"legend_number":           `{"type":"score","score":0,"legend":{"0":1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var target any = &ScoreAnswer{}
			if strings.HasPrefix(name, "choice") {
				target = &ChoiceAnswer{}
			}
			if err := json.Unmarshal([]byte(wire), target); err == nil {
				t.Fatal("invalid map value accepted")
			}
		})
	}
}

func TestDecisionJSONSafeErrors(t *testing.T) {
	for _, value := range []any{&ScoreAnswer{Score: math.NaN()}, &ChoiceAnswer{Choice: "SECRET", Probabilities: map[string]float64{"SECRET": math.Inf(1)}}, &ScoreAnswer{Legend: map[string]any{"SECRET": raw(`SECRET`)}}} {
		_, err := json.Marshal(value)
		if !errors.Is(err, errDecisionJSON) {
			t.Fatalf("not fixed category: %v", err)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Fatal("payload leaked")
		}
	}
}

func TestDecisionRepairJSONFalse(t *testing.T) {
	var q NoulQuestion
	if err := json.Unmarshal([]byte(`{"type":"noul","instructions":"","criteria":{"true":"yes","false":3}}`), &q); err != errDecisionInput {
		t.Fatalf("got %v want invalid input", err)
	}
}

func TestDecisionRepairCounterNumbers(t *testing.T) {
	for name, wire := range map[string]string{
		"input_overflow":  `{"input_tokens":9223372036854775808,"output_tokens":0}`,
		"output_overflow": `{"input_tokens":0,"output_tokens":9223372036854775808}`,
		"output_fraction": `{"input_tokens":0,"output_tokens":0.5}`,
	} {
		t.Run(name, func(t *testing.T) {
			var u DecisionUsage
			if err := json.Unmarshal([]byte(wire), &u); err != errDecisionJSON {
				t.Fatalf("got %v want invalid JSON structure", err)
			}
		})
	}
}
