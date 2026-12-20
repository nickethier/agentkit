package core

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/invopop/jsonschema"
)

// Tool is the interface that the agentic loop works with.
type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	Execute(ctx context.Context, input json.RawMessage) (string, error)
}

// NewTool creates a Tool from a typed function. The JSON Schema is generated
// from T via reflection, and input is unmarshaled into T before calling fn.
func NewTool[T any](name, description string, fn func(context.Context, T) (string, error)) Tool {
	schema := generateSchema[T]()
	return &funcTool{
		name:        name,
		description: description,
		schema:      schema,
		execute: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var input T
			if err := json.Unmarshal(raw, &input); err != nil {
				return "", err
			}
			return fn(ctx, input)
		},
	}
}

type funcTool struct {
	name        string
	description string
	schema      json.RawMessage
	execute     func(context.Context, json.RawMessage) (string, error)
}

func (t *funcTool) Name() string            { return t.name }
func (t *funcTool) Description() string     { return t.description }
func (t *funcTool) Schema() json.RawMessage { return t.schema }
func (t *funcTool) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	return t.execute(ctx, input)
}

func generateSchema[T any]() json.RawMessage {
	r := &jsonschema.Reflector{
		DoNotReference: true,
	}
	schema := r.ReflectFromType(reflect.TypeFor[T]())
	data, err := json.Marshal(schema)
	if err != nil {
		panic("core: failed to generate schema: " + err.Error())
	}
	return data
}
