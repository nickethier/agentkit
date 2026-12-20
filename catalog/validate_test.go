package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/core"
)

const numberSchema = `{"type":"object","properties":{"n":{"type":"integer"},"secret":{"type":"string"}},"required":["n"],"additionalProperties":false}`

func validatingCatalog(t *testing.T, tools ...core.Tool) *Catalog {
	t.Helper()
	return mustNew(t, []Group{{Name: "g", Description: "group", Tools: tools}})
}

func TestValidInputReachesToolUnchanged(t *testing.T) {
	calls := 0
	c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: numberSchema, calls: &calls})
	tl, _ := c.Lookup("t")
	in := `{"n": 9007199254740993}`
	out, err := tl.Execute(context.Background(), json.RawMessage(in))
	if err != nil || out != "t:"+in || calls != 1 {
		t.Fatalf("out=%q err=%v calls=%d", out, err, calls)
	}
}

func TestInvalidInputRejectedBeforeTool(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"missing required": {`{"secret":"hunter2"}`, `missing properties: ["n"]`},
		"wrong type":       {`{"n":"x","secret":"hunter2"}`, `/properties/n`},
		"extra property":   {`{"n":1,"bogus":1}`, `unexpected additional properties ["bogus"]`},
		"fraction":         {`{"n":1.5}`, `want "integer"`},
		"not JSON":         {`{"n":`, `input is not valid JSON`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: numberSchema, calls: &calls})
			tl, _ := c.Lookup("t")
			_, err := tl.Execute(context.Background(), json.RawMessage(tc.in))
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Tool != "t" {
				t.Fatalf("err = %v, want *ValidationError", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "invalid input for tool t: ") {
				t.Fatalf("err = %q, want it to contain %q", err, tc.want)
			}
			if calls != 0 {
				t.Fatal("tool ran on invalid input")
			}
		})
	}
}

func TestNestedValidationErrorOmitsSiblingValues(t *testing.T) {
	c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: numberSchema})
	tl, _ := c.Lookup("t")
	_, err := tl.Execute(context.Background(), json.RawMessage(`{"n":"x","secret":"hunter2"}`))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v leaks a sibling value", err)
	}
}

func TestValidationErrorCapped(t *testing.T) {
	c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: `{"type":"object"}`})
	tl, _ := c.Lookup("t")
	_, err := tl.Execute(context.Background(), json.RawMessage(`["`+strings.Repeat("x", 5000)+`"]`))
	if err == nil || len(err.Error()) > 512 {
		t.Fatalf("len(err) = %d", len(err.Error()))
	}
}

func TestEmptyInputValidatesAsEmptyObject(t *testing.T) {
	c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: `{"type":"object","properties":{"n":{"type":"integer"}}}`})
	tl, _ := c.Lookup("t")
	if _, err := tl.Execute(context.Background(), nil); err != nil {
		t.Fatalf("empty input: %v", err)
	}
}

func TestUnvalidatedToolsStillRun(t *testing.T) {
	c := validatingCatalog(t,
		fakeTool{name: "draft4", description: "d", schema: `{"$schema":"http://json-schema.org/draft-04/schema#","type":"object"}`},
		fakeTool{name: "remote", description: "d", schema: `{"$ref":"https://example.com/s.json"}`},
		fakeTool{name: "empty", description: "d"},
		fakeTool{name: "ok", description: "d", schema: `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`},
	)
	if got := strings.Join(c.Unvalidated(), ","); got != "draft4,empty,remote" {
		t.Fatalf("Unvalidated = %s", got)
	}
	for _, n := range []string{"draft4", "remote", "empty"} {
		tl, _ := c.Lookup(n)
		if _, err := tl.Execute(context.Background(), json.RawMessage(`[1]`)); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if got := c.Filter(InGroups("none")).Unvalidated(); len(got) != 0 {
		t.Fatalf("view Unvalidated = %v", got)
	}
}

func TestEverySupportedDraftValidates(t *testing.T) {
	for draft := range supportedDrafts {
		t.Run(draft, func(t *testing.T) {
			schema := `{"type":"object"}`
			if draft != "" {
				schema = `{"$schema":"` + draft + `","type":"object"}`
			}
			c := validatingCatalog(t, fakeTool{name: "t", description: "d", schema: schema})
			if got := c.Unvalidated(); len(got) != 0 {
				t.Fatalf("Unvalidated = %v", got)
			}
			tl, _ := c.Lookup("t")
			if _, err := tl.Execute(context.Background(), json.RawMessage(`{}`)); err != nil {
				t.Fatalf("valid input rejected: %v", err)
			}
			_, err := tl.Execute(context.Background(), json.RawMessage(`[1]`))
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want *ValidationError", err)
			}
		})
	}
}

func TestLocalRefsValidate(t *testing.T) {
	c := validatingCatalog(t, fakeTool{name: "t", description: "d",
		schema: `{"type":"object","properties":{"a":{"$ref":"#/$defs/A"}},"$defs":{"A":{"type":"string"}}}`})
	tl, _ := c.Lookup("t")
	if _, err := tl.Execute(context.Background(), json.RawMessage(`{"a":1}`)); err == nil {
		t.Fatal("ref constraint not enforced")
	}
}

func TestValidationErrorNilErr(t *testing.T) {
	e := &ValidationError{Tool: "t"}
	if got := e.Error(); got != "invalid input for tool t" {
		t.Fatalf("Error() = %q", got)
	}
}
