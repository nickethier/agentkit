package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// contractLimits pairs schema limits with the feedback byte cap compileContract takes.
type contractLimits struct {
	SchemaLimits
	MaxFeedbackBytes int
}

func schemaLimits() contractLimits {
	return contractLimits{SchemaLimits: SchemaLimits{
		MaxSchemaBytes: 16 << 10, MaxSchemaDepth: 16, MaxSchemaNodes: 512, MaxValidationIssues: 16,
		Value: ValueLimits{Bytes: 64 << 10, Depth: 16, Nodes: 2048, Properties: 2048, Items: 2048, Work: 1 << 20},
	}, MaxFeedbackBytes: 2048}
}

func compileOutputContract(ctx context.Context, schema Snapshot, l contractLimits) (*outputContract, error) {
	return compileContract(ctx, schema, l.SchemaLimits, l.MaxFeedbackBytes)
}
func schemaCompile(t *testing.T, text string, l contractLimits) *outputContract {
	t.Helper()
	c, e := compileOutputContract(context.Background(), Snapshot{encoded: text}, l)
	if e != nil {
		t.Fatalf("compile %s: %v", text, e)
	}
	return c
}
func schemaResult(t *testing.T, c *outputContract, text string, valid bool, issues ...ValidationIssue) {
	t.Helper()
	r := c.Validate(context.Background(), Snapshot{encoded: text})
	if r.err != nil || r.Valid != valid || !reflect.DeepEqual(r.Issues, append([]ValidationIssue{}, issues...)) {
		t.Fatalf("%s: got %+v err=%v want valid=%v issues=%+v", text, r, r.err, valid, issues)
	}
}

// These literal boundary pairs catch independently removed constraint branches.
func TestOutputConstraints(t *testing.T) {
	cases := []struct{ name, schema, good, bad, path, kind string }{
		{"type", `{"type":"string"}`, `"x"`, `1`, "", "string"},
		{"integer", `{"type":"integer"}`, `1.0`, `1.5`, "", "integer"},
		{"minimum", `{"minimum":2}`, `2`, `1`, "", "number"},
		{"maximum", `{"maximum":2}`, `2`, `3`, "", "number"},
		{"exclusiveMinimum", `{"exclusiveMinimum":2}`, `3`, `2`, "", "number"},
		{"exclusiveMaximum", `{"exclusiveMaximum":2}`, `1`, `2`, "", "number"},
		{"minLength", `{"minLength":2}`, `"ab"`, `"a"`, "", "length"},
		{"maxLength", `{"maxLength":2}`, `"ab"`, `"abc"`, "", "length"},
		{"minItems", `{"minItems":2}`, `[1,2]`, `[1]`, "", "items"},
		{"maxItems", `{"maxItems":2}`, `[1,2]`, `[1,2,3]`, "", "items"},
		{"required", `{"required":["x"]}`, `{"x":1,"extra":2}`, `{}`, "/x", "property"},
		{"additionalProperties", `{"properties":{"x":{}},"additionalProperties":false}`, `{"x":1}`, `{"extra":1}`, "/extra", "property"},
		{"properties", `{"properties":{"pattern":{"type":"boolean"}}}`, `{"pattern":true}`, `{"pattern":1}`, "/pattern", "boolean"},
		{"items", `{"items":{"type":"null"}}`, `[null]`, `[false]`, "/0", "null"},
		{"enum", `{"enum":[1]}`, `1.0`, `2`, "", "enum"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := schemaCompile(t, tc.schema, schemaLimits())
			schemaResult(t, c, tc.good, true)
			keyword := tc.name
			if keyword == "integer" || keyword == "properties" || keyword == "items" {
				keyword = "type"
			}
			schemaResult(t, c, tc.bad, false, ValidationIssue{Path: tc.path, Keyword: keyword, Expected: tc.kind})
			for _, nested := range []struct{ name, schema, good, bad, prefix string }{
				{"properties", `{"properties":{"p":` + tc.schema + `}}`, `{"p":` + tc.good + `}`, `{"p":` + tc.bad + `}`, "/p"},
				{"items", `{"items":` + tc.schema + `}`, `[` + tc.good + `]`, `[` + tc.bad + `]`, "/0"},
			} {
				t.Run(nested.name, func(t *testing.T) {
					c := schemaCompile(t, nested.schema, schemaLimits())
					schemaResult(t, c, nested.good, true)
					schemaResult(t, c, nested.bad, false, ValidationIssue{Path: nested.prefix + tc.path, Keyword: keyword, Expected: tc.kind})
				})
			}
		})
	}
}
func TestOutputTypes(t *testing.T) {
	for _, tc := range []struct{ kind, value string }{{"null", "null"}, {"boolean", "false"}, {"string", `""`}, {"number", "1.5"}, {"integer", "-0"}, {"object", "{}"}, {"array", "[]"}} {
		t.Run(tc.kind, func(t *testing.T) {
			c := schemaCompile(t, `{"type":"`+tc.kind+`"}`, schemaLimits())
			schemaResult(t, c, tc.value, true)
			bad := `null`
			if tc.kind == "null" {
				bad = `true`
			}
			schemaResult(t, c, bad, false, ValidationIssue{Keyword: "type", Expected: tc.kind})
		})
	}
}
func TestSchemaUnknownKeywords(t *testing.T) {
	for _, where := range []string{"root", "properties", "items"} {
		t.Run(where, func(t *testing.T) {
			for _, key := range []string{"$ref", "$defs", "format", "pattern", "anyOf", "allOf", "oneOf", "not", "$recursiveRef", "unknown"} {
				t.Run(key, func(t *testing.T) {
					s := `{"` + key + `":{}}`
					switch where {
					case "properties":
						s = `{"properties":{"x":` + s + `}}`
					case "items":
						s = `{"items":` + s + `}`
					}
					_, e := compileOutputContract(context.Background(), Snapshot{encoded: s}, schemaLimits())
					if !errors.Is(e, ErrInvalidSchema) {
						t.Fatalf("got %v", e)
					}
				})
			}
		})
	}
}
func TestSchemaMalformed(t *testing.T) {
	cases := []string{`null`, `false`, `[]`, `{"type":[]}`, `{"type":"float"}`, `{"type":1}`, `{"properties":[]}`, `{"properties":{"x":true}}`, `{"required":{}}`, `{"required":[1]}`, `{"required":["x","x"]}`, `{"additionalProperties":{}}`, `{"items":[]}`, `{"items":false}`, `{"enum":[]}`, `{"enum":{}}`, `{"minimum":"x"}`, `{"maximum":1e400}`, `{"exclusiveMinimum":true}`, `{"exclusiveMaximum":null}`, `{"minLength":-1}`, `{"maxLength":1.5}`, `{"minItems":-1}`, `{"maxItems":1.5}`, `{"minLength":2,"maxLength":1}`, `{"minItems":2,"maxItems":1}`, `{"minimum":2,"maximum":1}`, `{"minimum":2,"exclusiveMaximum":2}`, `{"exclusiveMinimum":2,"maximum":2}`, `{"exclusiveMinimum":2,"exclusiveMaximum":2}`, `{"title":1}`, `{"description":false}`, `{"$schema":"http://json-schema.org/draft-07/schema#"}`, `{"type":"string","type":"number"}`}
	for _, s := range cases {
		t.Run(s, func(t *testing.T) {
			_, e := compileOutputContract(context.Background(), Snapshot{encoded: s}, schemaLimits())
			if !errors.Is(e, ErrInvalidSchema) {
				t.Fatalf("got %v", e)
			}
			for _, nested := range []struct{ name, schema string }{
				{"properties", `{"properties":{"p":` + s + `}}`},
				{"items", `{"items":` + s + `}`},
			} {
				t.Run(nested.name, func(t *testing.T) {
					_, e := compileOutputContract(context.Background(), Snapshot{encoded: nested.schema}, schemaLimits())
					if !errors.Is(e, ErrInvalidSchema) {
						t.Fatalf("got %v", e)
					}
				})
			}
		})
	}
}
func TestOutputSemantics(t *testing.T) {
	for _, tc := range []struct{ schema, value string }{
		{`{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"a","description":"b"}`, `null`},
		{`{"enum":[{"pattern":1,"x":[true,null,"s",0]}]}`, `{"x":[true,null,"s",-0],"pattern":1.0}`},
		{`{"minLength":1,"maxLength":1}`, `"😀"`}, {`{"minLength":2,"maxLength":2}`, `"é"`},
		{`{"properties":{"x":{}},"items":{"type":"boolean"},"minimum":9,"minLength":9}`, `null`},
		{`{"minimum":-9007199254740991,"maximum":9007199254740991}`, `9007199254740991`},
	} {
		c := schemaCompile(t, tc.schema, schemaLimits())
		schemaResult(t, c, tc.value, true)
	}
	for _, tc := range []struct{ schema, value string }{{`{"enum":[[1,2]]}`, `[2,1]`}, {`{"enum":[true]}`, `false`}, {`{"enum":[null]}`, `false`}, {`{"enum":["s"]}`, `"S"`}, {`{"enum":[{}]}`, `{"x":1}`}} {
		schemaResult(t, schemaCompile(t, tc.schema, schemaLimits()), tc.value, false, ValidationIssue{Keyword: "enum", Expected: "enum"})
	}
	schemaResult(t, schemaCompile(t, `{"maximum":9007199254740991}`, schemaLimits()), `9007199254740992`, false, ValidationIssue{Keyword: "maximum", Expected: "number"})
}
func TestSchemaValueLimits(t *testing.T) {
	l := schemaLimits()
	l.Value = ValueLimits{Bytes: 100, Depth: 9, Nodes: 40, Properties: 7, Items: 8, Work: 1000}
	l.MaxSchemaBytes = 300
	l.MaxSchemaDepth = 5
	l.MaxSchemaNodes = 20
	if got := l.schemaDecodeLimits(); got != (ValueLimits{Bytes: 300, Depth: 5, Nodes: 20, Properties: 7, Items: 8, Work: 1000}) {
		t.Fatal(got)
	}
	s := `{"type":"string","description":"` + strings.Repeat("x", 266) + `"}`
	if len(s) != 300 {
		t.Fatal(len(s))
	}
	c := schemaCompile(t, s, l)
	schemaResult(t, c, `"`+strings.Repeat("x", 98)+`"`, true)
	for _, tc := range []struct {
		name, s string
		change  func(*contractLimits)
	}{
		{"bytes", `{"description":"xx"}`, func(l *contractLimits) { l.MaxSchemaBytes = 19 }},
		{"depth", `{"items":{}}`, func(l *contractLimits) { l.MaxSchemaDepth = 1 }},
		{"nodes", `{"items":{}}`, func(l *contractLimits) { l.MaxSchemaNodes = 1 }},
		{"properties", `{"title":"x","description":"y"}`, func(l *contractLimits) { l.Value.Properties = 1 }},
		{"items", `{"enum":[1,2]}`, func(l *contractLimits) { l.Value.Items = 1 }},
		{"work", `{}`, func(l *contractLimits) { l.Value.Work = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := schemaLimits()
			tc.change(&l)
			_, e := compileOutputContract(context.Background(), Snapshot{encoded: tc.s}, l)
			if !errors.Is(e, ErrInvalidSchema) {
				t.Fatalf("%v", e)
			}
		})
	}
}

// Cancels deterministically during scanner/walker charges, without timer races.
type schemaStepContext struct {
	context.Context
	remaining int
	cause     error
}

func (c *schemaStepContext) Err() error {
	c.remaining--
	if c.remaining <= 0 {
		return c.cause
	}
	return nil
}
func TestOutputValidationCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, steps := range []int{0, 30} {
			ctx := &schemaStepContext{Context: context.Background(), remaining: steps, cause: cause}
			_, e := compileOutputContract(ctx, Snapshot{encoded: `{"properties":{"a":{"type":"string"}},"enum":[{"a":"abc"}]}`}, schemaLimits())
			if !errors.Is(e, cause) {
				t.Fatalf("compile %v", e)
			}
			c := schemaCompile(t, `{"enum":["`+strings.Repeat("x", 100)+`"]}`, schemaLimits())
			ctx = &schemaStepContext{Context: context.Background(), remaining: steps, cause: cause}
			r := c.Validate(ctx, Snapshot{encoded: `"` + strings.Repeat("x", 100) + `"`})
			if !errors.Is(r.err, cause) || r.Valid || len(r.Issues) != 0 {
				t.Fatalf("validate %+v %v", r, r.err)
			}
		}
	}
}
func TestOutputFeedback(t *testing.T) {
	s := `{"properties":{"a/b~":{"type":"string"},"z":{"type":"boolean"}}}`
	v := `{"z":"SECRET","a/b~":7}`
	c := schemaCompile(t, s, schemaLimits())
	schemaResult(t, c, v, false, ValidationIssue{Path: "/a~1b~0", Keyword: "type", Expected: "string"}, ValidationIssue{Path: "/z", Keyword: "type", Expected: "boolean"})
	for _, cap := range []int{0, 1, 70, 200} {
		l := schemaLimits()
		l.MaxFeedbackBytes = cap
		l.MaxValidationIssues = 1
		c := schemaCompile(t, s, l)
		r := c.Validate(context.Background(), Snapshot{encoded: v})
		b, _ := json.Marshal(r.Issues)
		if r.Valid || r.err != nil || len(r.Issues) > 1 || (len(r.Issues) > 0 && len(b) > cap) || strings.Contains(string(b), "SECRET") {
			t.Fatalf("%+v %s", r, b)
		}
	}
	c = schemaCompile(t, s, schemaLimits())
	before := c.schema.encoded
	for range 2 {
		c.Validate(context.Background(), Snapshot{encoded: v})
	}
	if c.schema.encoded != before || before != s {
		t.Fatal("mutated snapshot")
	}
}
func TestOutputTransport(t *testing.T) {
	c := schemaCompile(t, `{}`, schemaLimits())
	for _, v := range []string{`undefined`, `{"x":1,"x":2}`, `1e400`} {
		schemaResult(t, c, v, false, ValidationIssue{Keyword: "transport", Expected: "json"})
	}
}
func TestOutputLargeBounded(t *testing.T) {
	c := schemaCompile(t, `{"items":{"type":"integer"}}`, schemaLimits())
	v := `[` + strings.Repeat(`1,`, 1000) + `1]`
	start := time.Now()
	schemaResult(t, c, v, true)
	if time.Since(start) > time.Second {
		t.Fatal("bounded validation exceeds second")
	}
}

// Removing enum comparison charging (while preserving node charging) makes this
// exhaustively invalid candidate finish with enum issues but no work marker.
func TestOutputEnumWork(t *testing.T) {
	l := schemaLimits()
	l.Value.Work = 2000
	l.MaxValidationIssues = 200
	l.MaxFeedbackBytes = 20000
	s := `{"items":{"enum":["aaaaaaaaa0","aaaaaaaaa1","aaaaaaaaa2","aaaaaaaaa3","aaaaaaaaa4","aaaaaaaaa5","aaaaaaaaa6","aaaaaaaaa7","aaaaaaaaa8","aaaaaaaaa9"]}}`
	c := schemaCompile(t, s, l)
	v := `[` + strings.Repeat(`"aaaaaaaaaz",`, 29) + `"aaaaaaaaaz"]`
	r := c.Validate(context.Background(), Snapshot{encoded: v})
	if r.Valid || r.err != nil || len(r.Issues) == 0 || r.Issues[len(r.Issues)-1] != (ValidationIssue{Keyword: "work", Expected: "budget"}) {
		t.Fatalf("%+v err=%v", r, r.err)
	}
}
func TestOutputWalkWork(t *testing.T) {
	l := schemaLimits()
	l.Value.Work = 500
	l.MaxValidationIssues = 2000
	l.MaxFeedbackBytes = 200000
	c := schemaCompile(t, `{"items":{"required":["a","b","c","d","e","f","g","h","i","j"]}}`, l)
	// Repeated required checks exhaust walk work, not scanner or enum work.
	v := `[` + strings.Repeat(`{},`, 99) + `{}]`
	if _, e := decodeValue(context.Background(), v, l.Value); e != nil {
		t.Fatal("fixture must reach walk", e)
	}
	r := c.Validate(context.Background(), Snapshot{encoded: v})
	if r.Valid || r.err != nil || len(r.Issues) == 0 || r.Issues[len(r.Issues)-1] != (ValidationIssue{Keyword: "work", Expected: "budget"}) {
		t.Fatalf("%+v", r)
	}
}
func TestOutputWalkCancellation(t *testing.T) {
	c := schemaCompile(t, `{"enum":["abcdefghij"]}`, schemaLimits())
	v := `"abcdefghij"`
	// Independently count host decode's context checks, then cancel inside the
	// validation walk rather than before admission or during scanner decoding.
	witness := &schemaStepContext{Context: context.Background(), remaining: 10000, cause: context.Canceled}
	if _, e := decodeValue(witness, v, c.limits.Value); e != nil {
		t.Fatal(e)
	}
	consumed := 10000 - witness.remaining
	ctx := &schemaStepContext{Context: context.Background(), remaining: consumed + 6, cause: context.Canceled}
	r := c.Validate(ctx, Snapshot{encoded: v})
	if !errors.Is(r.err, context.Canceled) || r.Valid || len(r.Issues) != 0 {
		t.Fatalf("%+v err=%v", r, r.err)
	}
	// Compile decode likewise succeeds, then schema-node traversal cancels.
	text := `{"items":{"type":"string"}}`
	witness = &schemaStepContext{Context: context.Background(), remaining: 10000, cause: context.DeadlineExceeded}
	if _, e := decodeValue(witness, text, schemaLimits().schemaDecodeLimits()); e != nil {
		t.Fatal(e)
	}
	consumed = 10000 - witness.remaining
	ctx = &schemaStepContext{Context: context.Background(), remaining: consumed + 4, cause: context.DeadlineExceeded}
	if _, e := compileOutputContract(ctx, Snapshot{encoded: text}, schemaLimits()); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
}
func TestOutputFeedbackExactBytes(t *testing.T) {
	// Hand-counted JSON: [{"path":"","keyword":"type","expected":"string"}] = 50 bytes.
	for _, tc := range []struct{ cap, count int }{{49, 0}, {50, 1}} {
		l := schemaLimits()
		l.MaxFeedbackBytes = tc.cap
		r := schemaCompile(t, `{"type":"string"}`, l).Validate(context.Background(), Snapshot{encoded: `0`})
		if r.Valid || r.err != nil || len(r.Issues) != tc.count {
			t.Fatalf("cap %d: %+v", tc.cap, r)
		}
		if tc.count > 0 {
			b, _ := json.Marshal(r.Issues)
			if len(b) != 50 {
				t.Fatalf("fixture %d %s", len(b), b)
			}
		}
	}
}

func TestOutputVisitCancellation(t *testing.T) {
	// Cancel at the last accounted visit. Each fixture isolates the charge named
	// in the subtest; removing that charge yields an ordinary successful outcome.
	for _, tc := range []struct {
		name, schema, value string
		walkVisits          int
	}{
		{"node", `{}`, `0`, 1},
		{"property", `{}`, `{"a":0}`, 4},
		{"item", `{}`, `[0]`, 3},
		{"unicode", `{}`, `"😀"`, 2},
		{"enum", `{"enum":[0]}`, `0`, 3},
		{"enumString", `{"enum":["a"]}`, `"a"`, 5},
		{"required", `{"required":["a"]}`, `{"a":0}`, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := schemaCompile(t, tc.schema, schemaLimits())
			witness := &schemaStepContext{Context: context.Background(), remaining: 10000, cause: context.Canceled}
			if _, e := decodeValue(witness, tc.value, c.limits.Value); e != nil {
				t.Fatal(e)
			}
			consumed := 10000 - witness.remaining
			ctx := &schemaStepContext{Context: context.Background(), remaining: consumed + 1 + tc.walkVisits, cause: context.Canceled}
			r := c.Validate(ctx, Snapshot{encoded: tc.value})
			if !errors.Is(r.err, context.Canceled) || r.Valid || len(r.Issues) != 0 {
				t.Fatalf("%+v err=%v", r, r.err)
			}
		})
	}
}
func TestSchemaAdmissionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, s   string
		good, bad int
		field     string
	}{
		{"bytes", `{"title":"xx"}`, 14, 13, "bytes"},
		{"depth", `{"items":{}}`, 2, 1, "depth"},
		{"nodes", `{"items":{}}`, 2, 1, "nodes"},
		{"properties", `{"title":"x","description":"y"}`, 2, 1, "properties"},
		{"items", `{"enum":[1,2]}`, 2, 1, "items"},
		{"work", `{}`, 3, 2, "work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []int{tc.good, tc.bad} {
				l := schemaLimits()
				switch tc.field {
				case "bytes":
					l.MaxSchemaBytes = limit
				case "depth":
					l.MaxSchemaDepth = limit
				case "nodes":
					l.MaxSchemaNodes = limit
				case "properties":
					l.Value.Properties = limit
				case "items":
					l.Value.Items = limit
				case "work":
					l.Value.Work = limit
				}
				_, e := compileOutputContract(context.Background(), Snapshot{encoded: tc.s}, l)
				if limit == tc.good {
					if e != nil {
						t.Fatalf("boundary %s: %v", tc.s, e)
					}
				} else {
					if !errors.Is(e, ErrInvalidSchema) {
						t.Fatalf("plus one: %v", e)
					}
				}
			}
		})
	}
	l := schemaLimits()
	l.MaxSchemaBytes = 300
	l.Value.Bytes = 100
	_, e := compileOutputContract(context.Background(), Snapshot{encoded: `{"type":"string","description":"` + strings.Repeat("x", 267) + `"}`}, l)
	if !errors.Is(e, ErrInvalidSchema) {
		t.Fatal(e)
	}
}

func TestSchemaCountAdmission(t *testing.T) {
	for _, key := range []string{"minItems", "maxItems", "minLength", "maxLength"} {
		for _, value := range []string{"-1", "0.5", `"x"`, `null`} {
			t.Run(key+"/"+value, func(t *testing.T) {
				s := `{"` + key + `":` + value + `}`
				_, e := compileOutputContract(context.Background(), Snapshot{encoded: s}, schemaLimits())
				if !errors.Is(e, ErrInvalidSchema) {
					t.Fatal(e)
				}
			})
		}
	}
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{`"x"`, `null`, `1e400`} {
				_, e := compileOutputContract(context.Background(), Snapshot{encoded: `{"` + key + `":` + value + `}`}, schemaLimits())
				if !errors.Is(e, ErrInvalidSchema) {
					t.Fatal(e)
				}
			}
		})
	}
}
func TestOutputPrivateErrorChannel(t *testing.T) {
	c := schemaCompile(t, `{}`, schemaLimits())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := c.Validate(ctx, Snapshot{encoded: `0`})
	if !errors.Is(r.err, context.Canceled) {
		t.Fatal(r.err)
	}
	b, e := json.Marshal(r)
	if e != nil {
		t.Fatal(e)
	}
	if string(b) != `{"valid":false,"issues":null}` {
		t.Fatalf("private error leaked: %s", b)
	}
}
func TestOutputNoCoercion(t *testing.T) {
	c := schemaCompile(t, `{"properties":{"x":{"type":"integer"}}}`, schemaLimits())
	v := Snapshot{encoded: `{"x":"1"}`}
	schemaResult(t, c, v.encoded, false, ValidationIssue{Path: "/x", Keyword: "type", Expected: "integer"})
	if v.encoded != `{"x":"1"}` {
		t.Fatal("mutated candidate")
	}
}

func TestOutputEnumData(t *testing.T) {
	for _, tc := range []struct{ s, v string }{{`{"enum":["é"]}`, `"è"`}, {`{"enum":[{"a":1}]}`, `{"b":1}`}, {`{"enum":[[1,2]]}`, `[1]`}, {`{"enum":[1]}`, `"1"`}} {
		schemaResult(t, schemaCompile(t, tc.s, schemaLimits()), tc.v, false, ValidationIssue{Keyword: "enum", Expected: "enum"})
	}
	for _, tc := range []struct{ s, v string }{{`{"enum":["é"]}`, `"é"`}, {`{"enum":[-0]}`, `0`}} {
		schemaResult(t, schemaCompile(t, tc.s, schemaLimits()), tc.v, true)
	}
}
func TestOutputRequiredOrder(t *testing.T) {
	schemaResult(t, schemaCompile(t, `{"required":["z","a"]}`, schemaLimits()), `{}`, false, ValidationIssue{Path: "/a", Keyword: "required", Expected: "property"}, ValidationIssue{Path: "/z", Keyword: "required", Expected: "property"})
}

// Allocation counters cover only Validate, not fixture construction/compilation.
// The 60KB ancestor must not be copied into each of 2000 descendant paths.
func TestOutputLazyPathAllocation(t *testing.T) {
	key := strings.Repeat("k", 60000)
	value := Snapshot{encoded: `{"` + key + `":[` + strings.Repeat(`0,`, 1999) + `0]}`}
	if len(value.encoded) > 65536 {
		t.Fatal(len(value.encoded))
	}
	for _, tc := range []struct {
		name, schema, candidate string
		valid                   bool
	}{
		{"valid", `{}`, value.encoded, true},
		{"missing", `{"properties":{"` + key + `":{"items":{"required":["absent"]}}}}`, `{"` + key + `":[` + strings.Repeat(`{},`, 999) + `{}]}`, false},
		{"additional", `{"additionalProperties":false}`, value.encoded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := schemaLimits()
			l.MaxSchemaBytes = 65536
			c := schemaCompile(t, tc.schema, l)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r := c.Validate(context.Background(), Snapshot{encoded: tc.candidate})
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("candidate=%d TotalAlloc=%d", len(tc.candidate), allocated)
			if r.err != nil || r.Valid != tc.valid {
				t.Fatalf("%+v err=%v", r, r.err)
			}
			if allocated > 8<<20 {
				t.Fatalf("ancestor-path allocation amplification: %d > 8MiB", allocated)
			}
		})
	}
}
func TestOutputDiscardedPathAllocation(t *testing.T) {
	key := strings.Repeat("k", 60000)
	value := Snapshot{encoded: `{"` + key + `":[` + strings.Repeat(`{},`, 999) + `{}]}`}
	l := schemaLimits()
	l.MaxSchemaBytes = 65536
	l.MaxValidationIssues = 2000
	l.MaxFeedbackBytes = 58 // exactly the /a issue array, count remains far from full
	s := `{"required":["a"],"properties":{"` + key + `":{"items":{"required":["absent"],"additionalProperties":false}}}}`
	c := schemaCompile(t, s, l)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := c.Validate(context.Background(), value)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("candidate=%d TotalAlloc=%d issues=%d", len(value.encoded), allocated, len(r.Issues))
	if r.err != nil || r.Valid || len(r.Issues) != 1 || r.Issues[0] != (ValidationIssue{Path: "/a", Keyword: "required", Expected: "property"}) {
		t.Fatalf("%+v err=%v", r, r.err)
	}
	if allocated > 8<<20 {
		t.Fatalf("discarded issue allocation: %d > 8MiB", allocated)
	}
}

func TestOutputTransportFailureHelper(t *testing.T) {
	for _, tc := range []struct {
		name               string
		bytes, count, want int
	}{
		{"ample", 2048, 16, 1}, {"zeroBytes", 0, 16, 0}, {"belowBytes", 52, 16, 0}, {"exactBytes", 53, 16, 1}, {"zeroCount", 2048, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := schemaLimits()
			l.MaxFeedbackBytes = tc.bytes
			l.MaxValidationIssues = tc.count
			c := schemaCompile(t, `{}`, l)
			for _, r := range []validationResult{c.transportFailure(context.Background()), c.Validate(context.Background(), Snapshot{encoded: `undefined`})} {
				if r.err != nil || r.Valid || len(r.Issues) != tc.want {
					t.Fatalf("%+v err=%v", r, r.err)
				}
				if tc.want == 1 && r.Issues[0] != (ValidationIssue{Keyword: "transport", Expected: "json"}) {
					t.Fatalf("%+v", r)
				}
			}
		})
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		c := schemaCompile(t, `{}`, schemaLimits())
		ctx := &schemaStepContext{Context: context.Background(), remaining: 0, cause: cause}
		r := c.transportFailure(ctx)
		if !errors.Is(r.err, cause) || r.Valid || len(r.Issues) != 0 {
			t.Fatalf("%+v err=%v", r, r.err)
		}
	}
}

func TestOutputPathWorkCancellation(t *testing.T) {
	c := schemaCompile(t, `{"properties":{"a":{"type":"string"}}}`, schemaLimits())
	value := `{"a":0}`
	witness := &schemaStepContext{Context: context.Background(), remaining: 10000, cause: context.Canceled}
	if _, e := decodeValue(witness, value, c.limits.Value); e != nil {
		t.Fatal(e)
	}
	consumed := 10000 - witness.remaining
	// Four ordinary visits, then two preflight and two rendering visits.
	ctx := &schemaStepContext{Context: context.Background(), remaining: consumed + 1 + 8, cause: context.Canceled}
	r := c.Validate(ctx, Snapshot{encoded: value})
	if !errors.Is(r.err, context.Canceled) || r.Valid || len(r.Issues) != 0 {
		t.Fatalf("%+v err=%v", r, r.err)
	}
	// Exercise the shared producer with exactly one less than its four path
	// visits available: exhaustion cannot leave a successful validation outcome.
	w := c.newWalk(context.Background())
	w.remaining = 3
	p := propertyPath(nil, "a")
	w.issue(&p, "type", "string")
	if !w.exhausted || w.result.Valid || len(w.result.Issues) != 0 {
		t.Fatalf("%+v exhausted=%v", w.result, w.exhausted)
	}
}
func TestOutputOversizePathNoScan(t *testing.T) {
	c := schemaCompile(t, `{}`, schemaLimits())
	w := c.newWalk(context.Background())
	w.remaining = 1
	p := propertyPath(nil, strings.Repeat("x", 60000))
	w.issue(&p, "required", "property")
	if w.result.Valid || len(w.result.Issues) != 0 || w.remaining != 1 || w.exhausted || w.err != nil {
		t.Fatalf("%+v remaining=%d", w.result, w.remaining)
	}
}
func TestOutputLazyPathTraversal(t *testing.T) {
	c := schemaCompile(t, `{}`, schemaLimits())
	value := `{"` + strings.Repeat("x", 60000) + `":[` + strings.Repeat(`0,`, 1999) + `0]}`
	witness := &schemaStepContext{Context: context.Background(), remaining: 1000000, cause: context.Canceled}
	v, e := decodeValue(witness, value, c.limits.Value)
	if e != nil {
		t.Fatal(e)
	}
	consumed := 1000000 - witness.remaining
	ctx := &schemaStepContext{Context: context.Background(), remaining: consumed + 1000, cause: context.Canceled}
	r := c.Validate(ctx, Snapshot{encoded: value})
	if !errors.Is(r.err, context.Canceled) || r.Valid || len(r.Issues) != 0 {
		t.Fatalf("%+v err=%v", r, r.err)
	}
	// Same admitted host value, direct walk: unconstrained descendants consume
	// node/item work even though no issues or strings are rendered.
	w := c.newWalk(context.Background())
	w.remaining = 1000
	w.walk(c.root, v, nil)
	if !w.exhausted || w.err != nil {
		t.Fatalf("remaining=%d exhausted=%v err=%v", w.remaining, w.exhausted, w.err)
	}
}

func TestOutputNestedOversizePathNoScan(t *testing.T) {
	c := schemaCompile(t, `{}`, schemaLimits())
	parent := propertyPath(nil, strings.Repeat("x", 60000))
	for _, p := range []outputPath{propertyPath(&parent, "missing"), itemPath(&parent, 12)} {
		w := c.newWalk(context.Background())
		w.remaining = 1
		w.issue(&p, "type", "string")
		if w.result.Valid || len(w.result.Issues) != 0 || w.remaining != 1 || w.exhausted {
			t.Fatalf("%+v remaining=%d", w.result, w.remaining)
		}
	}
}
func TestOutputPointerIndex(t *testing.T) {
	c := schemaCompile(t, `{"items":{"type":"string"}}`, schemaLimits())
	r := c.Validate(context.Background(), Snapshot{encoded: `[` + strings.Repeat(`0,`, 12) + `0]`})
	if r.err != nil || r.Valid || len(r.Issues) != 13 || r.Issues[12] != (ValidationIssue{Path: "/12", Keyword: "type", Expected: "string"}) {
		t.Fatalf("%+v err=%v", r, r.err)
	}
}
func TestOutputIssueCountExact(t *testing.T) {
	for _, s := range []string{`{"required":["a","b"]}`, `{"required":["a","b","c"]}`} {
		l := schemaLimits()
		l.MaxValidationIssues = 2
		schemaResult(t, schemaCompile(t, s, l), `{}`, false, ValidationIssue{Path: "/a", Keyword: "required", Expected: "property"}, ValidationIssue{Path: "/b", Keyword: "required", Expected: "property"})
	}
}
func TestOutputCrossKindRelevance(t *testing.T) {
	for _, tc := range []struct {
		s      string
		values []string
	}{
		{`{"minLength":9}`, []string{`1`, `[]`, `{}`, `true`, `null`}},
		{`{"minItems":9}`, []string{`1`, `"x"`, `{}`, `true`, `null`}},
		{`{"minimum":9}`, []string{`"x"`, `[]`, `{}`, `true`, `null`}},
		{`{"required":["x"],"additionalProperties":false}`, []string{`1`, `"x"`, `[]`, `true`, `null`}},
	} {
		c := schemaCompile(t, tc.s, schemaLimits())
		for _, v := range tc.values {
			schemaResult(t, c, v, true)
		}
	}
}

func TestOutputEncodedPathByteCap(t *testing.T) {
	for _, tc := range []struct{ cap, count int }{{52, 0}, {57, 1}} {
		l := schemaLimits()
		l.MaxFeedbackBytes = tc.cap
		c := schemaCompile(t, `{"properties":{"&":{"type":"string"}}}`, l)
		r := c.Validate(context.Background(), Snapshot{encoded: `{"&":0}`})
		if r.err != nil || r.Valid || len(r.Issues) != tc.count {
			t.Fatalf("cap %d: %+v err=%v", tc.cap, r, r.err)
		}
		if tc.count > 0 {
			b, e := json.Marshal(r.Issues)
			if e != nil || len(b) != 57 || r.Issues[0] != (ValidationIssue{Path: "/&", Keyword: "type", Expected: "string"}) {
				t.Fatalf("%s %v", b, e)
			}
		}
	}
}
