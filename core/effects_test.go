package core

import (
	"context"
	"testing"
)

func TestWithEffects(t *testing.T) {
	type in struct{}
	plain := NewTool("plain", "Plain.", func(context.Context, in) (string, error) { return "", nil })

	if got := EffectsOf(plain); got != (ToolEffects{}) {
		t.Fatalf("undeclared effects = %+v", got)
	}
	fx := ToolEffects{ReadOnly: true}
	w := WithEffects(plain, fx)
	if got := EffectsOf(w); got != fx {
		t.Fatalf("effects = %+v, want %+v", got, fx)
	}
	if got := EffectsOf(WithEffects(w, ToolEffects{Idempotent: true})); got != (ToolEffects{Idempotent: true}) {
		t.Fatalf("redeclared effects = %+v", got)
	}
	if w.Name() != plain.Name() {
		t.Fatalf("name = %q", w.Name())
	}
}
