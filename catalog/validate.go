package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/nickethier/agentkit/core"
)

// maxValidationErrorBytes caps ValidationError messages; the library can
// echo large parts of the rejected instance.
const maxValidationErrorBytes = 512

// ValidationError reports tool input that does not match the tool's schema.
type ValidationError struct {
	Tool string
	Err  error
}

// Error returns "invalid input for tool <Tool>: <Err>" ("invalid input for
// tool <Tool>" when Err is nil), with the whole message capped at 512 bytes
// including the 3-byte "…" suffix (cut on a UTF-8 boundary).
func (e *ValidationError) Error() string {
	msg := "invalid input for tool " + e.Tool
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	if len(msg) <= maxValidationErrorBytes {
		return msg
	}
	const ellipsis = "…"
	cut := maxValidationErrorBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + ellipsis
}

func (e *ValidationError) Unwrap() error { return e.Err }

// Unvalidated lists visible tools whose input is not validated, sorted.
func (c *Catalog) Unvalidated() []string {
	var out []string
	for _, t := range c.tools {
		if t.unvalidated {
			out = append(out, t.info.Name)
		}
	}
	slices.Sort(out)
	return out
}

// supportedDrafts maps each accepted $schema value to the form the
// validator recognizes. Other drafts resolve but fail at validation time, so
// they are rejected up front; fragment-less draft-07 URIs are canonicalized
// because the validator only accepts them with the trailing "#".
var supportedDrafts = map[string]string{
	"": "",
	"https://json-schema.org/draft/2020-12/schema": "https://json-schema.org/draft/2020-12/schema",
	"http://json-schema.org/draft-07/schema#":      "http://json-schema.org/draft-07/schema#",
	"http://json-schema.org/draft-07/schema":       "http://json-schema.org/draft-07/schema#",
	"https://json-schema.org/draft-07/schema#":     "https://json-schema.org/draft-07/schema#",
	"https://json-schema.org/draft-07/schema":      "https://json-schema.org/draft-07/schema#",
}

// compileSchema returns nil, nil for an empty schema (no validation).
// It returns an error when the schema does not unmarshal into
// jsonschema.Schema, declares a $schema other than the supported drafts,
// or fails Resolve(nil).
func compileSchema(schema json.RawMessage) (*jsonschema.Resolved, error) {
	if len(bytes.TrimSpace(schema)) == 0 {
		return nil, nil
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(schema, &s); err != nil {
		return nil, err
	}
	canonical, ok := supportedDrafts[s.Schema]
	if !ok {
		return nil, fmt.Errorf("unsupported $schema %q", s.Schema)
	}
	s.Schema = canonical
	return s.Resolve(nil)
}

// validateInput checks input against rs. Empty input validates as {}.
func validateInput(name string, rs *jsonschema.Resolved, input json.RawMessage) error {
	if rs == nil {
		return nil
	}
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	// Plain Unmarshal, not UseNumber: the library treats json.Number as a
	// string and would fail every integer check.
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return &ValidationError{Tool: name, Err: errors.New("input is not valid JSON")}
	}
	if err := rs.Validate(v); err != nil {
		return &ValidationError{Tool: name, Err: err}
	}
	return nil
}

// wrap returns a core.Tool that validates input with rs (nil = no
// validation) and declares effects.
func wrap(t core.Tool, rs *jsonschema.Resolved, effects core.ToolEffects) core.Tool {
	return &validatingTool{Tool: t, rs: rs, effects: effects}
}

// validatingTool embeds the core.Tool interface and implements
// core.EffectfulTool reporting the effects read at registration; the zero
// value declares none.
type validatingTool struct {
	core.Tool
	rs      *jsonschema.Resolved
	effects core.ToolEffects
}

func (t *validatingTool) Effects() core.ToolEffects { return t.effects }

func (t *validatingTool) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	if err := validateInput(t.Name(), t.rs, input); err != nil {
		return "", err
	}
	return t.Tool.Execute(ctx, input)
}
