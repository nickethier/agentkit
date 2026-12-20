package codeexec_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/internal/codeexec"
)

var generousLimits = codeexec.ValueLimits{Bytes: 1 << 20, Depth: 64, Nodes: 10000, Properties: 10000, Items: 10000, Work: 1 << 22}

var defaultSchemaLimits = codeexec.SchemaLimits{
	MaxSchemaBytes: 64 << 10, MaxSchemaDepth: 32, MaxSchemaNodes: 4096, MaxValidationIssues: 16,
	Value: generousLimits,
}

// vectorNames lists the <name>.in.json / <name>.out.json pairs under testdata/jcs.
func vectorNames(t *testing.T) []string {
	t.Helper()
	ins, err := filepath.Glob(filepath.Join("testdata", "jcs", "*.in.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) == 0 {
		t.Fatal("no JCS vectors")
	}
	names := make([]string, 0, len(ins))
	for _, in := range ins {
		names = append(names, strings.TrimSuffix(filepath.Base(in), ".in.json"))
	}
	sort.Strings(names)
	return names
}

func readVector(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "jcs", file))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCanonicalJSONVectors(t *testing.T) {
	ctx := context.Background()
	for _, name := range vectorNames(t) {
		t.Run(name, func(t *testing.T) {
			got, err := codeexec.CanonicalJSON(ctx, readVector(t, name+".in.json"), generousLimits)
			if err != nil {
				t.Fatal(err)
			}
			if want := readVector(t, name+".out.json"); !bytes.Equal(got, want) {
				t.Fatalf("canonical mismatch\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

func TestArgsHashIgnoresKeyOrderAndWhitespace(t *testing.T) {
	ctx := context.Background()
	a, err := codeexec.ArgsHash(ctx, json.RawMessage(`{"b":1,"a":[1,2]}`), generousLimits)
	if err != nil {
		t.Fatal(err)
	}
	b, err := codeexec.ArgsHash(ctx, json.RawMessage(` { "a" : [1, 2], "b" : 1.0 } `), generousLimits)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("hashes differ: %s vs %s", a, b)
	}
	digest, ok := strings.CutPrefix(a, "sha256:")
	if !ok || len(digest) != 64 || strings.ToLower(digest) != digest {
		t.Fatalf("bad hash format %q", a)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		t.Fatalf("bad hex %q", a)
	}
	c, err := codeexec.ArgsHash(ctx, json.RawMessage(`{"b":2,"a":[1,2]}`), generousLimits)
	if err != nil || c == a {
		t.Fatalf("different args share hash %s (err %v)", c, err)
	}
}

func TestCanonicalJSONRejectsOverLimit(t *testing.T) {
	ctx := context.Background()
	l := generousLimits
	l.Depth = 3 // every value, scalars included, occupies one level
	if _, err := codeexec.CanonicalJSON(ctx, json.RawMessage(`[[1]]`), l); err != nil {
		t.Fatalf("depth 3 refused: %v", err)
	}
	if _, err := codeexec.CanonicalJSON(ctx, json.RawMessage(`[[[1]]]`), l); !errors.Is(err, codeexec.ErrInvalidValue) {
		t.Fatalf("depth 4: want ErrInvalidValue, got %v", err)
	}
	if _, err := codeexec.ArgsHash(ctx, json.RawMessage(`[[[1]]]`), l); !errors.Is(err, codeexec.ErrInvalidValue) {
		t.Fatalf("hash depth 4: want ErrInvalidValue, got %v", err)
	}
	for _, bad := range []string{``, `{"a":1,"a":2}`, `[1,]`, `"\ud800"`, `NaN`, `1e400`} {
		if _, err := codeexec.CanonicalJSON(ctx, json.RawMessage(bad), generousLimits); !errors.Is(err, codeexec.ErrInvalidValue) {
			t.Fatalf("%q: want ErrInvalidValue, got %v", bad, err)
		}
	}
}

func TestCompiledOutputSchemaValidates(t *testing.T) {
	ctx := context.Background()
	s, err := codeexec.CompileOutputSchema(ctx, json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`), defaultSchemaLimits)
	if err != nil {
		t.Fatal(err)
	}
	if r := s.Validate(ctx, json.RawMessage(`{"n":1}`)); !r.Valid || len(r.Issues) != 0 {
		t.Fatalf("valid value rejected: %+v", r)
	}
	r := s.Validate(ctx, json.RawMessage(`{"n":"x"}`))
	if r.Valid || len(r.Issues) != 1 || r.Issues[0].Path != "/n" || r.Issues[0].Keyword != "type" {
		t.Fatalf("type issue: %+v", r)
	}
	if want := `{"additionalProperties":false,"properties":{"n":{"type":"integer"}},"required":["n"],"type":"object"}`; string(s.Schema()) != want {
		t.Fatalf("schema %s", s.Schema())
	}
	if _, err := codeexec.CompileOutputSchema(ctx, json.RawMessage(`{"type":"nope"}`), defaultSchemaLimits); !errors.Is(err, codeexec.ErrInvalidSchema) {
		t.Fatalf("want ErrInvalidSchema, got %v", err)
	}
	tight := defaultSchemaLimits
	tight.MaxSchemaDepth = 1
	if _, err := codeexec.CompileOutputSchema(ctx, json.RawMessage(`{"properties":{"n":{}}}`), tight); !errors.Is(err, codeexec.ErrInvalidSchema) {
		t.Fatalf("over-depth schema: want ErrInvalidSchema, got %v", err)
	}
}

// Canonical encoding can lengthen a schema (1e-6 becomes 0.000001); admission
// limits apply to the caller's document, never to the encoder's output.
func TestOutputSchemaAdmitsBeforeCanonicalizing(t *testing.T) {
	ctx := context.Background()
	expanding := json.RawMessage(`{"minimum":1e-6}`) // canonical form is 20 bytes
	stable := json.RawMessage(`{"minimum":1000}`)    // same length, already canonical
	if len(expanding) != 16 || len(stable) != 16 {
		t.Fatal("fixture lengths changed")
	}

	atBytes := defaultSchemaLimits
	atBytes.MaxSchemaBytes = len(expanding)
	s, err := codeexec.CompileOutputSchema(ctx, expanding, atBytes)
	if err != nil {
		t.Fatalf("schema at byte limit refused: %v", err)
	}
	if want := `{"minimum":0.000001}`; string(s.Schema()) != want {
		t.Fatalf("schema %s, want %s", s.Schema(), want)
	}
	if r := s.Validate(ctx, json.RawMessage(`0.000001`)); !r.Valid {
		t.Fatalf("value at minimum rejected: %+v", r)
	}
	if r := s.Validate(ctx, json.RawMessage(`0`)); r.Valid {
		t.Fatal("value below minimum accepted")
	}
	atBytes.MaxSchemaBytes--
	if _, err := codeexec.CompileOutputSchema(ctx, expanding, atBytes); !errors.Is(err, codeexec.ErrInvalidSchema) {
		t.Fatalf("schema over byte limit: want ErrInvalidSchema, got %v", err)
	}

	// Equal-length documents of the same shape need the same work budget,
	// whether or not canonicalization lengthens them.
	minWork := func(schema json.RawMessage) int {
		for w := 1; w <= 1000; w++ {
			l := defaultSchemaLimits
			l.Value.Work = w
			if _, err := codeexec.CompileOutputSchema(ctx, schema, l); err == nil {
				return w
			} else if !errors.Is(err, codeexec.ErrInvalidSchema) {
				t.Fatalf("work %d: %v", w, err)
			}
		}
		t.Fatalf("schema %s never compiled", schema)
		return 0
	}
	if got, want := minWork(expanding), minWork(stable); got != want {
		t.Fatalf("expanding schema needs work %d, equal-length canonical schema needs %d", got, want)
	}
}
