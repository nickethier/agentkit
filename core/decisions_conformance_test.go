package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	jschema "github.com/google/jsonschema-go/jsonschema"
)

func decisionInstance(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func decisionMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func decisionSchema(t *testing.T, name string) *jschema.Resolved {
	t.Helper()
	b, err := os.ReadFile("testdata/openrouter-decisions-conformance.json")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveDecisionSnapshot(b, name)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
func resolveDecisionSnapshot(data []byte, name string) (*jschema.Resolved, error) {
	bad := errors.New("invalid Decisions snapshot")
	var snapshot struct {
		Source       string          `json:"source"`
		Date         string          `json:"retrieved_at"`
		SourceDigest string          `json:"source_sha256"`
		Digest       string          `json:"schemas_sha256"`
		Components   json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.Source != "https://openrouter.ai/openapi.json" || !strings.HasPrefix(snapshot.Date, "2026-10-03T") || snapshot.SourceDigest != "7fa62818121617baac967d1055a128b19b7421c644b41f3a797cb5f4b11674f2" || snapshot.Digest != "33983863e2d484427de15e831ee3623a0cb59bbfee87bc641e72f124e2d35002" {
		return nil, bad
	}
	var components map[string]any
	if err := json.Unmarshal(snapshot.Components, &components); err != nil {
		return nil, err
	}
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(components); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n")))
	if hex.EncodeToString(digest[:]) != snapshot.Digest {
		return nil, bad
	}
	defs, ok := components["schemas"].(map[string]any)
	if !ok || len(defs) != 19 {
		return nil, bad
	}
	known := make(map[string]bool, len(defs))
	for key := range defs {
		known[key] = true
	}
	if !known[name] {
		return nil, bad
	}
	if err := rewriteDecisionRefs(defs, known); err != nil {
		return nil, err
	}
	root := map[string]any{"$ref": "#/$defs/" + name, "$defs": defs}
	rootBytes, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	var schema jschema.Schema
	if err := json.Unmarshal(rootBytes, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}
func rewriteDecisionRefs(value any, known map[string]bool) error {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if key == "$ref" {
				ref, ok := child.(string)
				if !ok || !strings.HasPrefix(ref, "#/components/schemas/") {
					return errors.New("nonlocal Decisions ref")
				}
				target := strings.TrimPrefix(ref, "#/components/schemas/")
				if !known[target] {
					return errors.New("unresolved Decisions ref")
				}
				node[key] = "#/$defs/" + target
			} else if err := rewriteDecisionRefs(child, known); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range node {
			if err := rewriteDecisionRefs(child, known); err != nil {
				return err
			}
		}
	}
	return nil
}

func decisionRequestWire(t *testing.T, b []byte) []byte {
	t.Helper()
	var projection map[string]json.RawMessage
	if err := json.Unmarshal(b, &projection); err != nil {
		t.Fatal(err)
	}
	projection["model"] = raw(`"test-model"`)
	return decisionMarshal(t, projection)
}
func TestDecisionConformance(t *testing.T) {
	request := decisionSchema(t, "DecisionsRequest")
	response := decisionSchema(t, "DecisionsResponse")
	b, err := os.ReadFile("testdata/decisions-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	in, result := loadDecisionCase(t)
	zero := 0.0
	nativeIn := DecisionInput{State: raw(`{"nested":[null,{"k":1}]}`), Questions: map[string]DecisionQuestion{
		"choice": &ChoiceQuestion{Instructions: raw(`{"ask":["category"]}`), Criteria: map[string]any{"": raw(`null`), "b": raw(`{"desc":[1,null]}`)}},
		"score":  &ScoreQuestion{Instructions: raw(`["level"]`), Criteria: []any{raw(`"Only"`)}},
		"noul":   &NoulQuestion{Instructions: raw(`""`), Criteria: &NoulCriteria{True: raw(`{}`), False: raw(`[]`)}},
	}}
	nativeResult := DecisionResult{Model: "", Answers: map[string]DecisionAnswer{"choice": &ChoiceAnswer{Choice: "", Confidence: &zero}, "score": &ScoreAnswer{Score: 0, Confidence: &zero}, "noul": &NoulAnswer{Noul: 0}}, Usage: &DecisionUsage{InputTokens: 0, OutputTokens: 0, Cost: &zero}}
	if err := ValidateDecisionResult(nativeIn, nativeResult); err != nil {
		t.Fatal(err)
	}
	layers := []struct {
		name          string
		input, result []byte
	}{
		{"raw_fixture", decisionRequestWire(t, fixture["input"]), fixture["result"]},
		{"codec_fixture", decisionRequestWire(t, decisionMarshal(t, in)), decisionMarshal(t, result)},
		{"native", decisionRequestWire(t, decisionMarshal(t, nativeIn)), decisionMarshal(t, nativeResult)},
	}
	for _, layer := range layers {
		t.Run(layer.name, func(t *testing.T) {
			if err := request.Validate(decisionInstance(t, layer.input)); err != nil {
				t.Fatal(err)
			}
			if err := response.Validate(decisionInstance(t, layer.result)); err != nil {
				t.Fatal(err)
			}
		})
	}
	encoded := decisionMarshal(t, nativeResult)
	for _, literal := range []string{`"type":"noul"`, `"noul":0`, `"confidence":0`, `"cost":0`, `"input_tokens":0`, `"output_tokens":0`} {
		if !bytes.Contains(encoded, []byte(literal)) {
			t.Fatalf("missing zero/required literal %s in %s", literal, encoded)
		}
	}
	for _, literal := range []string{`"probabilities"`, `"legend"`, `"id"`, `"provider"`} {
		if bytes.Contains(encoded, []byte(literal)) {
			t.Fatalf("fabricated %s", literal)
		}
	}
	// Each negative control starts from actual encoder output, not rebuilt fixture data.
	requestWire := layers[2].input
	responseWire := layers[2].result
	for _, key := range []string{"state", "model", "questions"} {
		t.Run("required_request_"+key, func(t *testing.T) {
			v := decisionInstance(t, requestWire)
			delete(v, key)
			if err := request.Validate(v); err == nil {
				t.Fatal("missing required request field accepted")
			}
		})
	}
	for _, typ := range []string{"choice", "score", "noul"} {
		keys := []string{"type", "instructions"}
		if typ != "noul" {
			keys = append(keys, "criteria")
		}
		for _, key := range keys {
			t.Run("required_"+typ+"_"+key, func(t *testing.T) {
				v := decisionInstance(t, requestWire)
				q := v["questions"].(map[string]any)[typ].(map[string]any)
				delete(q, key)
				if err := request.Validate(v); err == nil {
					t.Fatal("missing required variant field accepted")
				}
			})
		}
	}
	for _, key := range []string{"model", "answers", "usage"} {
		t.Run("required_response_"+key, func(t *testing.T) {
			v := decisionInstance(t, responseWire)
			delete(v, key)
			if err := response.Validate(v); err == nil {
				t.Fatal("missing required response field accepted")
			}
		})
	}
	for _, key := range []string{"input_tokens", "output_tokens"} {
		t.Run("required_usage_"+key, func(t *testing.T) {
			v := decisionInstance(t, responseWire)
			delete(v["usage"].(map[string]any), key)
			if err := response.Validate(v); err == nil {
				t.Fatal("missing required counter accepted")
			}
		})
	}
	for typ, key := range map[string]string{"choice": "choice", "score": "score", "noul": "noul"} {
		t.Run("required_answer_"+typ, func(t *testing.T) {
			v := decisionInstance(t, responseWire)
			delete(v["answers"].(map[string]any)[typ].(map[string]any), key)
			if err := response.Validate(v); err == nil {
				t.Fatal("missing required answer field accepted")
			}
		})
	}
	for _, key := range []string{"true", "false"} {
		t.Run("required_noul_criteria_"+key, func(t *testing.T) {
			v := decisionInstance(t, requestWire)
			delete(v["questions"].(map[string]any)["noul"].(map[string]any)["criteria"].(map[string]any), key)
			if err := request.Validate(v); err == nil {
				t.Fatal("incomplete criteria accepted")
			}
		})
	}
	t.Run("optional_omissions", func(t *testing.T) {
		v := decisionInstance(t, layers[1].result)
		delete(v, "provider")
		delete(v, "id")
		u := v["usage"].(map[string]any)
		delete(u, "cost")
		for _, a := range v["answers"].(map[string]any) {
			for _, k := range []string{"confidence", "probabilities", "legend"} {
				delete(a.(map[string]any), k)
			}
		}
		if err := response.Validate(v); err != nil {
			t.Fatal(err)
		}
		q := decisionInstance(t, requestWire)
		delete(q["questions"].(map[string]any)["noul"].(map[string]any), "criteria")
		if err := request.Validate(q); err != nil {
			t.Fatal(err)
		}
	})
	// Independent union shape controls ensure ref rewriting did not weaken variants.
	for _, typ := range []string{"choice", "score", "noul"} {
		for _, field := range []string{"instructions", "criteria"} {
			if typ == "noul" && field == "criteria" {
				continue
			}
			t.Run("shape_"+typ+"_"+field, func(t *testing.T) {
				v := decisionInstance(t, requestWire)
				q := v["questions"].(map[string]any)[typ].(map[string]any)
				q[field] = true
				if err := request.Validate(v); err == nil {
					t.Fatal("invalid variant shape accepted")
				}
			})
		}
		t.Run("shape_answer_"+typ, func(t *testing.T) {
			v := decisionInstance(t, responseWire)
			v["answers"].(map[string]any)[typ].(map[string]any)[typ] = true
			if err := response.Validate(v); err == nil {
				t.Fatal("invalid answer shape accepted")
			}
		})
	}
	for _, typ := range []string{"bool", "unknown"} {
		t.Run("union_"+typ, func(t *testing.T) {
			v := decisionInstance(t, requestWire)
			v["questions"].(map[string]any)["noul"].(map[string]any)["type"] = typ
			if err := request.Validate(v); err == nil {
				t.Fatal("invalid discriminator accepted")
			}
			v = decisionInstance(t, responseWire)
			v["answers"].(map[string]any)["noul"].(map[string]any)["type"] = typ
			if err := response.Validate(v); err == nil {
				t.Fatal("invalid answer discriminator accepted")
			}
		})
	}
}

func TestDecisionConformanceSnapshotIntegrity(t *testing.T) {
	b, err := os.ReadFile("testdata/openrouter-decisions-conformance.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"source", func(v map[string]any) { v["source"] = "https://invalid.example/schema" }},
		{"date", func(v map[string]any) { v["retrieved_at"] = "2025-01-01" }},
		{"source_digest", func(v map[string]any) { v["source_sha256"] = "wrong" }},
		{"component_digest", func(v map[string]any) { v["schemas_sha256"] = "wrong" }},
		{"count", func(v map[string]any) {
			delete(v["components"].(map[string]any)["schemas"].(map[string]any), "Quantization")
		}},
		{"schema_change", func(v map[string]any) {
			v["components"].(map[string]any)["schemas"].(map[string]any)["DecisionsRequest"].(map[string]any)["required"] = []any{}
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			v := decisionInstance(t, b)
			tt.mutate(v)
			if _, err := resolveDecisionSnapshot(decisionMarshal(t, v), "DecisionsRequest"); err == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
	// Ref closure has a direct helper control independently of the digest gate.
	for _, ref := range []string{"https://invalid.example/schema", "#/components/schemas/Absent"} {
		t.Run(ref, func(t *testing.T) {
			defs := map[string]any{"A": map[string]any{"$ref": ref}}
			if err := rewriteDecisionRefs(defs, map[string]bool{"A": true}); err == nil {
				t.Fatal("invalid ref accepted")
			}
		})
	}
}

// These are pinned schema sensitivity checks, not duplicate host validators.
func TestDecisionRepairSchemaShapes(t *testing.T) {
	in, result := loadDecisionCase(t)
	request := decisionSchema(t, "DecisionsRequest")
	response := decisionSchema(t, "DecisionsResponse")
	for typ, id := range map[string]string{"choice": "__proto__", "score": "constructor", "noul": "review"} {
		t.Run("answer_type_"+typ, func(t *testing.T) {
			v := decisionInstance(t, decisionMarshal(t, result))
			if err := response.Validate(v); err != nil {
				t.Fatal(err)
			}
			delete(v["answers"].(map[string]any)[id].(map[string]any), "type")
			if err := response.Validate(v); err == nil {
				t.Fatal("missing answer type accepted by pinned schema")
			}
		})
	}
	in.Questions["review"].(*NoulQuestion).Criteria = &NoulCriteria{True: raw(`"yes"`), False: raw(`"no"`)}
	for _, side := range []string{"true", "false"} {
		for _, shape := range []string{"null", "number"} {
			t.Run("criterion_"+side+"_"+shape, func(t *testing.T) {
				v := decisionInstance(t, decisionRequestWire(t, decisionMarshal(t, in)))
				if err := request.Validate(v); err != nil {
					t.Fatal(err)
				}
				var invalid any
				if shape == "number" {
					invalid = float64(3)
				}
				v["questions"].(map[string]any)["review"].(map[string]any)["criteria"].(map[string]any)[side] = invalid
				if err := request.Validate(v); err == nil {
					t.Fatal("invalid criterion shape accepted by pinned schema")
				}
			})
		}
	}
}

func TestDecisionRepairRefTypes(t *testing.T) {
	for name, ref := range map[string]any{"number": float64(3), "null": nil, "object": map[string]any{}, "array": []any{}} {
		t.Run(name, func(t *testing.T) {
			err := rewriteDecisionRefs(map[string]any{"$ref": ref}, map[string]bool{"A": true})
			if err == nil || err.Error() != "nonlocal Decisions ref" {
				t.Fatalf("got %v want nonlocal Decisions ref", err)
			}
		})
	}
}
