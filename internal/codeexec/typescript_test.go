package codeexec

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/core"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

const promSchema = `{"type":"object","properties":{"q":{"type":"string","description":"PromQL expression."},"step":{"type":"string","description":"Step size, e.g. \"1m\".","default":"1m"}},"required":["q"]}`

func promTool() tsTool {
	return tsTool{
		Ident:       "prom_query",
		Description: "Query Prom for a time series.\nMore detail.",
		Schema:      json.RawMessage(promSchema),
		Validated:   true,
	}
}

func TestRenderSignatureProm(t *testing.T) {
	want := "prom_query(args: { q: string; step?: string }): Promise<unknown>"
	if got := renderSignature(promTool()); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestRenderDeclarationPromFull(t *testing.T) {
	want := `declare namespace tools {
  /**
   * Query Prom for a time series.
   * More detail.
   */
  function prom_query(args: {
    /** PromQL expression. */
    q: string;
    /**
     * Step size, e.g. "1m".
     * @default "1m"
     */
    step?: string;
  }): Promise<unknown>;
}`
	if got := renderDeclaration([]tsTool{promTool()}, tsFull); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderDeclarationPromSummary(t *testing.T) {
	want := `declare namespace tools {
  /** Query Prom for a time series. */
  function prom_query(args: {
    q: string;
    step?: string;
  }): Promise<unknown>;
}`
	if got := renderDeclaration([]tsTool{promTool()}, tsSummary); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderDeclarationSeparatesToolsWithBlankLine(t *testing.T) {
	a := tsTool{Ident: "a", Description: "A.", Validated: true}
	b := tsTool{Ident: "b", Description: "B.", Validated: true}
	want := `declare namespace tools {
  /** A. */
  function a(args?: object): Promise<unknown>;

  /** B. */
  function b(args?: object): Promise<unknown>;
}`
	if got := renderDeclaration([]tsTool{a, b}, tsSummary); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderSignatureSchemas(t *testing.T) {
	cases := []struct{ schema, want string }{
		{``, `t(args?: object): Promise<unknown>`},
		{`{"type":"object"}`, `t(args?: Record<string, unknown>): Promise<unknown>`},
		{`{"type":"object","additionalProperties":false}`, `t(args?: {}): Promise<unknown>`},
		{`{"type":"object","properties":{"n":{"type":["integer","null"]}},"required":["n"]}`, `t(args: { n: number | null }): Promise<unknown>`},
		{`{"type":"object","properties":{"s":{"enum":["open","closed"]}},"required":["s"]}`, `t(args: { s: "open" | "closed" }): Promise<unknown>`},
		{`{"type":"object","properties":{"k":{"const":"x"}}}`, `t(args?: { k?: "x" }): Promise<unknown>`},
		{`{"type":"object","properties":{"ids":{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"number"}]}}}}`, `t(args?: { ids?: (string | number)[] }): Promise<unknown>`},
		{`{"type":"object","properties":{"m":{"type":"object","additionalProperties":{"type":"string"}}}}`, `t(args?: { m?: { [key: string]: string } }): Promise<unknown>`},
		{`{"type":"object","properties":{"a-b":{"type":"string"}}}`, `t(args?: { "a-b"?: string }): Promise<unknown>`},
		{`{"type":"object","properties":{"x":{"allOf":[{"type":"string"}]}}}`, `t(args?: { x?: unknown }): Promise<unknown>`},
		{`{"type":"object","properties":{"a":{"$ref":"#/$defs/A"}},"$defs":{"A":{"type":"string"}}}`, `t(args?: { a?: string }): Promise<unknown>`},
		{`{"type":"object","properties":{"n":{"$ref":"#/$defs/N"}},"$defs":{"N":{"type":"object","properties":{"next":{"$ref":"#/$defs/N"}}}}}`, `t(args?: { n?: { next?: unknown } }): Promise<unknown>`},
		{`{"$ref":"#/$defs/A","$defs":{"A":{"type":"object","properties":{"x":{"type":"string"}}}}}`, `t(args?: { x?: string }): Promise<unknown>`},
		{`{"type":["object","null"],"properties":{"x":{"type":"string"}}}`, `t(args?: { x?: string } | null): Promise<unknown>`},
		{`{"$ref":"#/$defs/A","$defs":{"A":{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}}}`, `t(args: { x: string }): Promise<unknown>`},
	}
	for _, c := range cases {
		got := renderSignature(tsTool{Ident: "t", Schema: json.RawMessage(c.schema), Validated: true})
		if got != c.want {
			t.Errorf("schema %s\ngot  %q\nwant %q", c.schema, got, c.want)
		}
	}
}

func TestRenderSignatureUnvalidated(t *testing.T) {
	got := renderSignature(tsTool{Ident: "t", Schema: json.RawMessage(`{"type":"object"}`)})
	if want := "t(args: unknown): Promise<unknown>"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRenderDeclarationEscaping(t *testing.T) {
	tool := tsTool{Ident: "t", Description: "ends */ here\x07", Validated: true}
	got := renderDeclaration([]tsTool{tool}, tsFull)
	if !strings.Contains(got, "ends *\\/ here") {
		t.Errorf("comment terminator not escaped:\n%s", got)
	}
	if strings.Contains(got, "\x07") {
		t.Errorf("control character not dropped:\n%s", got)
	}
}

func TestRenderDeclarationPropertyDescriptionCap(t *testing.T) {
	desc := strings.Repeat("é", 400)
	schema, _ := json.Marshal(map[string]any{
		"type":       "object",
		"properties": map[string]any{"p": map[string]any{"type": "string", "description": desc}},
	})
	got := renderDeclaration([]tsTool{{Ident: "t", Schema: schema, Validated: true}}, tsFull)
	want := "/** " + strings.Repeat("é", 300) + "… */"
	if !strings.Contains(got, want) {
		t.Fatalf("property description not capped at 300 runes:\n%s", got)
	}
}

func TestRenderDeclarationToolDescriptionCap(t *testing.T) {
	desc := strings.Repeat("é", 3000)
	got := renderDeclaration([]tsTool{{Ident: "t", Description: desc, Validated: true}}, tsFull)
	want := "/** " + strings.Repeat("é", 2000) + "… */"
	if !strings.Contains(got, want) {
		t.Fatalf("tool description not capped at 2000 runes:\n%s", got)
	}
}

func TestRenderDeterministicSourceOrder(t *testing.T) {
	tool := tsTool{Ident: "t", Schema: json.RawMessage(`{"properties":{"z":{"type":"string"},"a":{"type":"number"}}}`), Validated: true}
	first := renderDeclaration([]tsTool{tool}, tsFull)
	if second := renderDeclaration([]tsTool{tool}, tsFull); first != second {
		t.Fatalf("renders differ:\n%s\n---\n%s", first, second)
	}
	if got, want := renderSignature(tool), "t(args?: { z?: string; a?: number }): Promise<unknown>"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRenderDeclarationGolden(t *testing.T) {
	type invopopArgs struct {
		Service string   `json:"service" jsonschema:"description=Service name"`
		Limit   int      `json:"limit,omitempty"`
		Tags    []string `json:"tags,omitempty"`
	}
	dir := filepath.Join("testdata", "typescript")
	corpus := map[string][]byte{
		"invopop_struct": core.NewTool("invopop_struct", "Struct-derived schema.",
			func(context.Context, invopopArgs) (string, error) { return "", nil }).Schema(),
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		corpus[strings.TrimSuffix(filepath.Base(f), ".json")] = data
	}
	if len(corpus) < 3 {
		t.Fatalf("golden corpus has %d entries, want at least 3", len(corpus))
	}
	for name, schema := range corpus {
		t.Run(name, func(t *testing.T) {
			tool := tsTool{Ident: jsIdent(name), Description: "Golden corpus tool " + name + ".\nSecond line.", Schema: schema, Validated: true}
			got := renderDeclaration([]tsTool{tool}, tsFull) + "\n"
			path := filepath.Join(dir, name+".golden")
			if *updateGolden {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("golden mismatch for %s:\ngot:\n%s\nwant:\n%s", name, got, want)
			}
		})
	}
}

func TestRenderDeclarationSummaryCapsFirstLine(t *testing.T) {
	tool := tsTool{Ident: "t", Description: strings.Repeat("é", 5000), Validated: true}
	summary := renderDeclaration([]tsTool{tool}, tsSummary)
	full := renderDeclaration([]tsTool{tool}, tsFull)
	if len(summary) > len(full) {
		t.Fatalf("summary is %d bytes, full is %d", len(summary), len(full))
	}
}

func TestRenderDeclarationRefPropertyDoc(t *testing.T) {
	schema := `{"type":"object","$defs":{"I":{"type":"string","format":"date-time","description":"Target doc."}},` +
		`"properties":{"a":{"$ref":"#/$defs/I"},"b":{"$ref":"#/$defs/I","description":"Own doc."}}}`
	got := renderDeclaration([]tsTool{{Ident: "t", Schema: json.RawMessage(schema), Validated: true}}, tsFull)
	want := `declare namespace tools {
  function t(args?: {
    /**
     * Target doc.
     * @format date-time
     */
    a?: string;
    /** Own doc. */
    b?: string;
  }): Promise<unknown>;
}`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
