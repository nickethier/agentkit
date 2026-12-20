package codemode_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/codemode"
	"github.com/nickethier/agentkit/core"
)

func TestNewAndExecute(t *testing.T) {
	type addInput struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	add := core.NewTool("add", "Add two integers.", func(_ context.Context, in addInput) (string, error) {
		b, err := json.Marshal(map[string]int{"sum": in.A + in.B})
		return string(b), err
	})

	cm, err := codemode.New([]core.Tool{add}, codemode.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if cm.Name() != codemode.DefaultName {
		t.Fatalf("Name() = %q, want %q", cm.Name(), codemode.DefaultName)
	}

	raw, err := json.Marshal(map[string]string{
		"code": `const r = await tools.add({a: 2, b: 3}); return r.sum;`,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := cm.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "\n5") {
		t.Fatalf("Execute output = %q, want suffix %q", out, "\n5")
	}

	desc, err := codemode.Description([]core.Tool{add}, codemode.Options{})
	if err != nil {
		t.Fatalf("Description: %v", err)
	}
	if !strings.Contains(desc, "tools.add") && !strings.Contains(desc, "add") {
		t.Fatalf("Description missing add tool:\n%s", desc)
	}
}
