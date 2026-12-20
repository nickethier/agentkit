package core

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func TestDecisionConstructor(t *testing.T) {
	for _, state := range []string{`""`, `{ "n":9007199254740993,"model":null}`, `[null,1]`} {
		q, err := NewChoiceQuestion(raw(`{"ask":[null]}`), map[string]any{"": raw(`null`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewDecisionInput(raw(state), map[string]DecisionQuestion{"__proto__": q}); err != nil {
			t.Fatal(err)
		}
	}
	for _, shape := range []string{`null`, `true`, `3`, ``, `"ok" true`} {
		t.Run("state_"+shape, func(t *testing.T) {
			if _, err := NewDecisionInput(raw(shape), map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: raw(`""`)}}); err == nil {
				t.Fatal("invalid state accepted")
			}
		})
	}
	for _, typ := range []string{"choice", "score", "noul"} {
		for _, shape := range []string{`null`, `true`, `3`, ``} {
			t.Run(typ+"_instructions_"+shape, func(t *testing.T) {
				var err error
				switch typ {
				case "choice":
					_, err = NewChoiceQuestion(raw(shape), map[string]any{"x": raw(`null`)})
				case "score":
					_, err = NewScoreQuestion(raw(shape), []any{raw(`"only"`)})
				case "noul":
					_, err = NewNoulQuestion(raw(shape), nil)
				}
				if err == nil {
					t.Fatal("invalid instructions accepted")
				}
			})
		}
	}
	t.Run("choice_empty", func(t *testing.T) {
		if _, err := NewChoiceQuestion(raw(`""`), nil); err == nil {
			t.Fatal("empty choice")
		}
	})
	t.Run("score_empty", func(t *testing.T) {
		if _, err := NewScoreQuestion(raw(`""`), nil); err == nil {
			t.Fatal("empty score")
		}
	})
	t.Run("choice_description", func(t *testing.T) {
		if _, err := NewChoiceQuestion(raw(`""`), map[string]any{"x": raw(`1`)}); err == nil {
			t.Fatal("numeric description")
		}
	})
	t.Run("score_description", func(t *testing.T) {
		if _, err := NewScoreQuestion(raw(`""`), []any{raw(`null`)}); err == nil {
			t.Fatal("null score description")
		}
	})
	t.Run("noul_description", func(t *testing.T) {
		if _, err := NewNoulQuestion(raw(`""`), &NoulCriteria{True: raw(`null`), False: raw(`"no"`)}); err == nil {
			t.Fatal("null noul description")
		}
	})
	t.Run("no_questions", func(t *testing.T) {
		if _, err := NewDecisionInput(raw(`""`), nil); err == nil {
			t.Fatal("no questions")
		}
	})
	for _, q := range []DecisionQuestion{nil, (*ChoiceQuestion)(nil), (*ScoreQuestion)(nil), (*NoulQuestion)(nil)} {
		if _, err := NewDecisionInput(raw(`""`), map[string]DecisionQuestion{"q": q}); err == nil {
			t.Fatal("nil variant")
		}
	}
	if _, err := NewScoreQuestion(raw(`[]`), []any{raw(`"Only"`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewNoulQuestion(raw(`""`), &NoulCriteria{True: raw(`{}`), False: raw(`[]`)}); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionValidation(t *testing.T) {
	cases := []struct {
		name   string
		change func(*DecisionInput, *DecisionResult)
		valid  bool
	}{
		{"omissions", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["__proto__"] = &ChoiceAnswer{Choice: "timeout"}
			r.Answers["constructor"] = &ScoreAnswer{Score: 1.25}
		}, true},
		{"zero", func(_ *DecisionInput, r *DecisionResult) {
			z := 0.0
			r.Answers["review"] = &NoulAnswer{Noul: 0}
			r.Answers["__proto__"].(*ChoiceAnswer).Confidence = &z
			r.Answers["constructor"].(*ScoreAnswer).Confidence = &z
			r.Usage = &DecisionUsage{Cost: &z}
		}, true},
		{"negative_cost", func(_ *DecisionInput, r *DecisionResult) { v := -1.0; r.Usage.Cost = &v }, true},
		{"tied_choice", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["__proto__"].(*ChoiceAnswer).Probabilities = map[string]float64{"timeout": .5, "other": .5}
		}, true},
		{"fractional", func(_ *DecisionInput, r *DecisionResult) { r.Answers["constructor"].(*ScoreAnswer).Score = 1.25 }, true},
		{"legend_order_whitespace", func(in *DecisionInput, r *DecisionResult) {
			in.Questions["constructor"].(*ScoreQuestion).Criteria[1] = raw(`{"a":1,"b":[9007199254740993]}`)
			r.Answers["constructor"].(*ScoreAnswer).Legend["1"] = raw(` { "b": [9007199254740993], "a":1 } `)
		}, true},
		{"missing_id", func(_ *DecisionInput, r *DecisionResult) { delete(r.Answers, "review") }, false},
		{"extra_id", func(_ *DecisionInput, r *DecisionResult) { r.Answers["extra"] = &NoulAnswer{} }, false},
		{"wrong_id", func(_ *DecisionInput, r *DecisionResult) {
			delete(r.Answers, "review")
			r.Answers["wrong"] = &NoulAnswer{}
		}, false},
		{"type_match_choice", func(_ *DecisionInput, r *DecisionResult) { r.Answers["__proto__"] = &NoulAnswer{} }, false},
		{"type_match_score", func(_ *DecisionInput, r *DecisionResult) { r.Answers["constructor"] = &NoulAnswer{} }, false},
		{"type_match_noul", func(_ *DecisionInput, r *DecisionResult) { r.Answers["review"] = &ChoiceAnswer{} }, false},
		{"choice_label", func(_ *DecisionInput, r *DecisionResult) { r.Answers["__proto__"].(*ChoiceAnswer).Choice = "missing" }, false},
		{"choice_label_without_distribution", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["__proto__"] = &ChoiceAnswer{Choice: "missing"}
		}, false},
		{"choice_maximum", func(_ *DecisionInput, r *DecisionResult) { r.Answers["__proto__"].(*ChoiceAnswer).Choice = "other" }, false},
		{"choice_empty_distribution", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["__proto__"].(*ChoiceAnswer).Probabilities = map[string]float64{}
		}, false},
		{"score_empty_distribution", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["constructor"].(*ScoreAnswer).Probabilities = map[string]float64{}
		}, false},
		{"score_below", func(_ *DecisionInput, r *DecisionResult) { r.Answers["constructor"] = &ScoreAnswer{Score: -.0000001} }, false},
		{"score_above", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["constructor"] = &ScoreAnswer{Score: 2.0000005, Probabilities: map[string]float64{"0": 0, "1": .0000005, "2": 1}}
		}, false},
		{"score_expectation", func(_ *DecisionInput, r *DecisionResult) { r.Answers["constructor"].(*ScoreAnswer).Score = 1.250002 }, false},
		{"score_expectation_inside", func(_ *DecisionInput, r *DecisionResult) { r.Answers["constructor"].(*ScoreAnswer).Score = 1.2500005 }, true},
		{"one_level", func(_ *DecisionInput, r *DecisionResult) { r.Answers["one"].(*ScoreAnswer).Score = 0 }, true},
		{"one_level_invalid", func(_ *DecisionInput, r *DecisionResult) { r.Answers["one"] = &ScoreAnswer{Score: .1} }, false},
		{"legend_missing", func(_ *DecisionInput, r *DecisionResult) { delete(r.Answers["constructor"].(*ScoreAnswer).Legend, "1") }, false},
		{"legend_extra", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["constructor"].(*ScoreAnswer).Legend["3"] = raw(`"extra"`)
		}, false},
		{"legend_wrong_index", func(_ *DecisionInput, r *DecisionResult) {
			a := r.Answers["constructor"].(*ScoreAnswer)
			delete(a.Legend, "1")
			a.Legend["wrong"] = raw(`{"impact":"local"}`)
		}, false},
		{"legend_different", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["constructor"].(*ScoreAnswer).Legend["1"] = raw(`{"impact":"global"}`)
		}, false},
		{"legend_array_order", func(in *DecisionInput, r *DecisionResult) {
			in.Questions["constructor"].(*ScoreQuestion).Criteria[1] = raw(`[1,2]`)
			r.Answers["constructor"].(*ScoreAnswer).Legend["1"] = raw(`[2,1]`)
		}, false},
		{"legend_precision", func(in *DecisionInput, r *DecisionResult) {
			in.Questions["constructor"].(*ScoreQuestion).Criteria[1] = raw(`{"n":9007199254740993}`)
			r.Answers["constructor"].(*ScoreAnswer).Legend["1"] = raw(`{"n":9007199254740992}`)
		}, false},
		{"legend_empty", func(_ *DecisionInput, r *DecisionResult) {
			r.Answers["constructor"].(*ScoreAnswer).Legend = map[string]any{}
		}, false},
		{"usage_nil", func(_ *DecisionInput, r *DecisionResult) { r.Usage = nil }, false},
		{"usage_negative_input", func(_ *DecisionInput, r *DecisionResult) { r.Usage.InputTokens = -1 }, false},
		{"usage_negative_output", func(_ *DecisionInput, r *DecisionResult) { r.Usage.OutputTokens = -1 }, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			in, r := loadDecisionCase(t)
			tt.change(&in, &r)
			err := ValidateDecisionResult(in, r)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v err=%v", tt.valid, err)
			}
		})
	}
	for name, v := range map[string]float64{"nan": math.NaN(), "positive_inf": math.Inf(1), "negative_inf": math.Inf(-1), "below": -.01, "above": 1.01} {
		for _, kind := range []string{"noul", "choice_confidence", "score_confidence", "score"} {
			t.Run(kind+"_"+name, func(t *testing.T) {
				in, r := loadDecisionCase(t)
				switch kind {
				case "noul":
					r.Answers["review"] = &NoulAnswer{Noul: v}
				case "choice_confidence":
					r.Answers["__proto__"].(*ChoiceAnswer).Confidence = &v
				case "score_confidence":
					r.Answers["constructor"].(*ScoreAnswer).Confidence = &v
				case "score":
					if name == "above" {
						v = 3
					}
					r.Answers["constructor"] = &ScoreAnswer{Score: v}
				}
				if err := ValidateDecisionResult(in, r); err == nil {
					t.Fatal("invalid numeric value accepted")
				}
			})
		}
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		in, r := loadDecisionCase(t)
		r.Usage.Cost = &v
		if err := ValidateDecisionResult(in, r); err == nil {
			t.Fatal("nonfinite cost")
		}
	}
	for _, a := range []DecisionAnswer{nil, (*ChoiceAnswer)(nil), (*ScoreAnswer)(nil), (*NoulAnswer)(nil)} {
		in, r := loadDecisionCase(t)
		r.Answers["review"] = a
		if err := ValidateDecisionResult(in, r); err == nil {
			t.Fatal("nil answer")
		}
		if _, err := json.Marshal(r); err == nil {
			t.Fatal("marshaled nil answer")
		}
	}
}

func TestDecisionDistribution(t *testing.T) {
	cases := []struct {
		name  string
		p     map[string]float64
		valid bool
	}{
		{"normal", map[string]float64{"a": .25, "b": .75}, true},
		{"inside_upper", map[string]float64{"a": .5, "b": .5000005}, true},
		{"inside_lower", map[string]float64{"a": .5, "b": .4999995}, true},
		{"outside_upper", map[string]float64{"a": .5, "b": .500002}, false},
		{"outside_lower", map[string]float64{"a": .5, "b": .499998}, false},
		{"all_zero", map[string]float64{"a": 0, "b": 0}, false},
		{"exact_keys", map[string]float64{"a": .5, "wrong": .5}, false},
		{"missing", map[string]float64{"a": 1}, false},
		{"extra", map[string]float64{"a": .5, "b": .5, "extra": 0}, false},
		{"negative", map[string]float64{"a": -.1, "b": 1}, false},
		{"above", map[string]float64{"a": 0, "b": 1.0000005}, false},
		{"nan", map[string]float64{"a": math.NaN(), "b": 1}, false},
		{"inf", map[string]float64{"a": math.Inf(1), "b": 0}, false},
		{"negative_inf", map[string]float64{"a": math.Inf(-1), "b": 1}, false},
		{"empty", map[string]float64{}, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateDecisionDistribution([]string{"a", "b"}, tt.p)
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v err=%v", tt.valid, err)
			}
		})
	}
}

func TestDecisionRepairNoulFalse(t *testing.T) {
	for _, shape := range []string{`null`, `3`, `"no"`, `{}`, `[]`} {
		t.Run(shape, func(t *testing.T) {
			_, err := NewNoulQuestion(raw(`"ask"`), &NoulCriteria{True: raw(`"yes"`), False: raw(shape)})
			if shape == `null` || shape == `3` {
				if err != errDecisionInput {
					t.Fatalf("got %v want invalid input", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDecisionRepairInputPrecedence(t *testing.T) {
	for _, typ := range []string{"choice", "score", "noul"} {
		t.Run(typ, func(t *testing.T) {
			in, r := loadDecisionCase(t)
			switch typ {
			case "choice":
				in.Questions["__proto__"] = (*ChoiceQuestion)(nil)
			case "score":
				in.Questions["constructor"] = (*ScoreQuestion)(nil)
			case "noul":
				in.Questions["review"] = (*NoulQuestion)(nil)
			}
			if err := ValidateDecisionResult(in, r); err != errDecisionInput {
				t.Fatalf("got %v want invalid input", err)
			}
		})
	}
}

func TestDecisionRepairRawWhitespace(t *testing.T) {
	for _, shape := range []string{`"x"`, `{}`, `[]`} {
		t.Run(shape, func(t *testing.T) {
			padded := raw(" \t" + shape + "\r\n")
			choice, err := NewChoiceQuestion(padded, map[string]any{"x": padded})
			if err != nil {
				t.Fatal(err)
			}
			score, err := NewScoreQuestion(padded, []any{padded})
			if err != nil {
				t.Fatal(err)
			}
			noul, err := NewNoulQuestion(padded, &NoulCriteria{True: padded, False: padded})
			if err != nil {
				t.Fatal(err)
			}
			in, err := NewDecisionInput(padded, map[string]DecisionQuestion{"c": choice, "s": score, "n": noul})
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []any{in.State, choice.Instructions, choice.Criteria["x"], score.Instructions, score.Criteria[0], noul.Instructions, noul.Criteria.True, noul.Criteria.False} {
				if !reflect.DeepEqual(got, padded) {
					t.Fatalf("raw bytes changed: %q want %q", got, padded)
				}
			}
		})
	}
}

func TestDecisionRepairLegendTrailing(t *testing.T) {
	in, r := loadDecisionCase(t)
	a := r.Answers["constructor"].(*ScoreAnswer)
	a.Legend["0"] = raw(`"None" "junk"`)
	if err := ValidateDecisionResult(in, r); err != errDecisionResult {
		t.Fatalf("got %v want invalid result", err)
	}
}

func TestDecisionRepairMatchingNilAnswers(t *testing.T) {
	for _, typ := range []string{"choice", "score"} {
		t.Run(typ, func(t *testing.T) {
			in, r := loadDecisionCase(t)
			if typ == "choice" {
				r.Answers["__proto__"] = (*ChoiceAnswer)(nil)
			} else {
				r.Answers["constructor"] = (*ScoreAnswer)(nil)
			}
			if err := ValidateDecisionResult(in, r); err != errDecisionResult {
				t.Fatalf("got %v want invalid result", err)
			}
		})
	}
}

func TestDecisionRepairDistributionLookup(t *testing.T) {
	if err := ValidateDecisionDistribution([]string{"a", "b"}, map[string]float64{"a": 1, "b": 0}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDecisionDistribution([]string{"a", "b"}, map[string]float64{"a": 1, "wrong": 0}); err != errDecisionResult {
		t.Fatalf("got %v want invalid result", err)
	}
}
