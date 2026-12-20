package core

// ToolEffects declares what calling a tool does to its environment, so a
// host can tell which interrupted calls are safe to run again. The zero
// value declares nothing and means the tool may be an unsafe write.
type ToolEffects struct {
	// ReadOnly declares that the tool does not modify its environment.
	ReadOnly bool `json:"readOnly"`
	// Idempotent declares that repeating a call with the same arguments has
	// no further effect. A host retries such a call with the same arguments
	// and, in codemode, the same operation ID.
	Idempotent bool `json:"idempotent"`
}

// EffectfulTool is a Tool that declares its effects. Tools that do not
// implement it declare none.
type EffectfulTool interface {
	Tool
	Effects() ToolEffects
}

// EffectsOf returns the effects t declares, or the zero value when it
// declares none.
func EffectsOf(t Tool) ToolEffects {
	if et, ok := t.(EffectfulTool); ok {
		return et.Effects()
	}
	return ToolEffects{}
}

// WithEffects returns t declaring effects instead of whatever t declares.
// It is how a host marks a tool it trusts as safe to retry.
func WithEffects(t Tool, effects ToolEffects) Tool {
	return &effectsTool{Tool: t, effects: effects}
}

type effectsTool struct {
	Tool
	effects ToolEffects
}

func (t *effectsTool) Effects() ToolEffects { return t.effects }
