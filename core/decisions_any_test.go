package core

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestDecisionNativeStateBoundary(t *testing.T) {
	in := DecisionInput{State: struct {
		Count int64 `json:"count"`
	}{9007199254740993}, Questions: map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: "yes?"}}}
	if err := ValidateDecisionInput(in); err != nil {
		t.Fatalf("native state rejected: %v", err)
	}
}

var errAnyEncoderFailure = errors.New("SECRET_CUSTOM_ENCODER")

type anyEncoder struct {
	calls int
	fail  bool
}

func (v *anyEncoder) MarshalJSON() ([]byte, error) {
	v.calls++
	if v.fail {
		return nil, errAnyEncoderFailure
	}
	if v.calls > 1 {
		return []byte(`false`), nil
	}
	return []byte(`{"n":9007199254740993,"e":1e3,"d":1000.0}`), nil
}

// Re-encoding a caller value can validate one document and dispatch another.
func TestDecisionAnyMarshalSnapshot(t *testing.T) {
	value := &anyEncoder{}
	in := DecisionInput{State: value, Questions: map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: "ask"}}}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if value.calls != 1 {
		t.Fatalf("encoder calls=%d want 1", value.calls)
	}
	if string(data) != `{"state":{"d":1000.0,"e":1e3,"n":9007199254740993},"questions":{"q":{"instructions":"ask","type":"noul"}}}` {
		t.Fatalf("lost numeric state: %s", data)
	}
	var decoded DecisionInput
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	state, ok := decoded.State.(map[string]any)
	if !ok {
		t.Fatalf("state not usable object: %T", decoded.State)
	}
	for key, want := range map[string]string{"n": "9007199254740993", "e": "1e3", "d": "1000.0"} {
		n, ok := state[key].(json.Number)
		if !ok || n.String() != want {
			t.Fatalf("%s number=%v (%T)", key, state[key], state[key])
		}
	}
}

func TestDecisionAnyEncodingErrors(t *testing.T) {
	cycle := map[string]any{}
	cycle["self"] = cycle
	for name, value := range map[string]any{"unsupported": make(chan int), "cycle": cycle, "nonfinite": map[string]any{"n": math.Inf(1)}, "custom": &anyEncoder{fail: true}, "raw": json.RawMessage(`SECRET_INVALID_JSON`)} {
		t.Run(name, func(t *testing.T) {
			in := DecisionInput{State: value, Questions: map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: "ask"}}}
			err := ValidateDecisionInput(in)
			if err == nil {
				t.Fatal("encoding failure accepted")
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("unsafe error: %v", err)
			}
			if name == "custom" && !errors.Is(err, errAnyEncoderFailure) {
				t.Fatal("custom encoding error not inspectable")
			}
			if name == "unsupported" {
				var typed *json.UnsupportedTypeError
				if !errors.As(err, &typed) {
					t.Fatal("unsupported type error not inspectable")
				}
			}
		})
	}
}

// Losing a caller encoder cause on an opaque result legend breaks inspection.
func TestDecisionAnyLegendEncodingError(t *testing.T) {
	_, err := json.Marshal(&ScoreAnswer{Legend: map[string]any{"0": &anyEncoder{fail: true}}})
	if !errors.Is(err, errAnyEncoderFailure) {
		t.Fatal("legend encoding cause not inspectable")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatal("legend encoding text leaked")
	}
}

func TestDecisionAnyConstructorsAndOwnership(t *testing.T) {
	description := map[string]any{"rubric": []any{"local", json.Number("9007199254740993"), json.Number("1e3"), json.Number("1000.0")}}
	choice, err := NewChoiceQuestion(struct {
		Ask string `json:"ask"`
	}{"choose"}, map[string]any{"a": description, "b": nil})
	if err != nil {
		t.Fatal(err)
	}
	score, err := NewScoreQuestion([]string{"score"}, []any{description})
	if err != nil {
		t.Fatal(err)
	}
	noul, err := NewNoulQuestion("review", &NoulCriteria{True: map[string]any{}, False: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	in, err := NewDecisionInput(map[string]any{"state": "native"}, map[string]DecisionQuestion{"c": choice, "s": score, "n": noul})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := NormalizeDecisionInput(in)
	if err != nil {
		t.Fatal(err)
	}
	description["rubric"].([]any)[0] = "changed"
	if choice.Criteria["a"].(map[string]any)["rubric"].([]any)[0] != "changed" {
		t.Fatal("constructor unexpectedly took ownership")
	}
	rubric := snapshot.Questions["s"].(*ScoreQuestion).Criteria[0].(map[string]any)["rubric"].([]any)
	if rubric[0] != "local" || rubric[1] != json.Number("9007199254740993") || rubric[2] != json.Number("1e3") || rubric[3] != json.Number("1000.0") {
		t.Fatalf("snapshot=%v", rubric)
	}
}

func TestDecisionAnyNullAndByteSemantics(t *testing.T) {
	var typedNil *struct{}
	for name, value := range map[string]any{"nil": nil, "typed_nil": typedNil, "bool": true, "number": 1} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewDecisionInput(value, map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: "ask"}}); err == nil {
				t.Fatal("invalid state accepted")
			}
			if _, err := NewScoreQuestion("ask", []any{value}); err == nil {
				t.Fatal("invalid score criterion accepted")
			}
			_, err := NewChoiceQuestion("ask", map[string]any{"q": value})
			if (err == nil) != (name == "nil" || name == "typed_nil") {
				t.Fatalf("choice nullable criterion err=%v", err)
			}
		})
	}
	in := DecisionInput{State: []byte(`{"x":1}`), Questions: map[string]DecisionQuestion{"q": &NoulQuestion{Instructions: "ask"}}}
	snapshot, err := NormalizeDecisionInput(in)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != "eyJ4IjoxfQ==" {
		t.Fatalf("bytes treated as raw: %v", snapshot.State)
	}
}

// Each opaque seam must normalize before its enclosing JSON marshal.
func TestDecisionAnyQuestionEncodersOnce(t *testing.T) {
	for _, kind := range []string{"choice", "score", "noul"} {
		t.Run(kind, func(t *testing.T) {
			instructions := &anyEncoder{}
			criterion := &anyEncoder{}
			var question DecisionQuestion
			switch kind {
			case "choice":
				question = &ChoiceQuestion{Instructions: instructions, Criteria: map[string]any{"a": criterion}}
			case "score":
				question = &ScoreQuestion{Instructions: instructions, Criteria: []any{criterion}}
			case "noul":
				question = &NoulQuestion{Instructions: instructions, Criteria: &NoulCriteria{True: criterion, False: "no"}}
			}
			data, err := json.Marshal(DecisionInput{State: "document", Questions: map[string]DecisionQuestion{"q": question}})
			if err != nil {
				t.Fatal(err)
			}
			if instructions.calls != 1 || criterion.calls != 1 {
				t.Fatalf("encoder calls instructions=%d criterion=%d", instructions.calls, criterion.calls)
			}
			if !strings.Contains(string(data), `"n":9007199254740993`) || !strings.Contains(string(data), `"e":1e3`) || !strings.Contains(string(data), `"d":1000.0`) {
				t.Fatalf("description precision=%s", data)
			}
		})
	}
}

func TestDecisionAnyEncodingErrorsAtDescriptionSeams(t *testing.T) {
	for _, kind := range []string{"choice_instructions", "choice_criterion", "score_instructions", "score_criterion", "noul_instructions", "noul_true", "noul_false"} {
		t.Run(kind, func(t *testing.T) {
			broken := &anyEncoder{fail: true}
			var question DecisionQuestion
			switch kind {
			case "choice_instructions":
				question = &ChoiceQuestion{Instructions: broken, Criteria: map[string]any{"a": "ok"}}
			case "choice_criterion":
				question = &ChoiceQuestion{Instructions: "ask", Criteria: map[string]any{"a": broken}}
			case "score_instructions":
				question = &ScoreQuestion{Instructions: broken, Criteria: []any{"ok"}}
			case "score_criterion":
				question = &ScoreQuestion{Instructions: "ask", Criteria: []any{broken}}
			case "noul_instructions":
				question = &NoulQuestion{Instructions: broken}
			case "noul_true":
				question = &NoulQuestion{Instructions: "ask", Criteria: &NoulCriteria{True: broken, False: "no"}}
			case "noul_false":
				question = &NoulQuestion{Instructions: "ask", Criteria: &NoulCriteria{True: "yes", False: broken}}
			}
			_, err := json.Marshal(DecisionInput{State: "document", Questions: map[string]DecisionQuestion{"q": question}})
			if !errors.Is(err, errAnyEncoderFailure) {
				t.Fatal("description cause lost")
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatal("description text leaked")
			}
			if broken.calls != 1 {
				t.Fatalf("encoder calls=%d", broken.calls)
			}
		})
	}
}
