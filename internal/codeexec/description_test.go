package codeexec

import (
	"context"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/state"
)

func TestBuildDescriptionListsToolsInOrder(t *testing.T) {
	d := buildDescription("codemode", bind(t, sleepTool(nil), rawTool{}), 3000)
	if !strings.HasPrefix(d, "Run a JavaScript script that calls other tools.") {
		t.Fatalf("description starts %q", d[:60])
	}
	if !strings.Contains(d, "codemode cannot call itself.") {
		t.Fatal("contract does not name the tool")
	}
	sleep := strings.Index(d, "\n- tools.sleep: Sleep then echo.\n")
	echo := strings.Index(d, "\n- tools.echo_args: Echoes its input.\n")
	if sleep < 0 || echo < 0 || sleep > echo {
		t.Fatalf("tool lines missing or out of order:\n%s", d)
	}
	if strings.Contains(d, "Second line.") {
		t.Fatal("description includes more than the first line")
	}
	if strings.Count(d, "\n  input schema: ") != 2 || strings.Contains(d, "call describeTool(name) for it") {
		t.Fatalf("expected both schemas inline:\n%s", d)
	}
}

func TestBuildDescriptionInlineBudget(t *testing.T) {
	small := namedTool{name: "small", description: "s", schema: `{"type":"object"}`} // 17 chars: 5 tokens
	big := namedTool{name: "big", description: "b", schema: `{"type":"object","x":"` + strings.Repeat("y", 100) + `"}`}
	after := namedTool{name: "after", description: "a", schema: `{"type":"object"}`}
	d := buildDescription("codemode", bind(t, small, big, after), 10)
	if !strings.Contains(d, "- tools.small: s\n  input schema: {\"type\":\"object\"}") {
		t.Fatalf("small schema not inlined:\n%s", d)
	}
	if strings.Contains(d, strings.Repeat("y", 100)) {
		t.Fatal("big schema inlined past the budget")
	}
	if !strings.HasSuffix(d, "- tools.big: b\n- tools.after: a\n\nTools listed without an input schema: call describeTool(name) for it.") {
		t.Fatalf("tools after the budget should have no schema:\n%s", d)
	}
}

func TestBuildDescriptionExactBudgetFits(t *testing.T) {
	tool := namedTool{name: "t", description: "d", schema: `{"type":"object"}`} // 17 chars: 5 tokens
	d := buildDescription("codemode", bind(t, tool), 5)
	if !strings.Contains(d, "input schema:") || strings.Contains(d, "describeTool(name) for it") {
		t.Fatalf("schema of exactly the budget should be inlined:\n%s", d)
	}
}

// toolModeOnly are promises of the codemode tool that AgentMode scripts do
// not keep: script options, printed return values and cancellation of every
// pending call.
var toolModeOnly = []string{"@options", "timeout_ms", "max_output_tokens", "return value: adds value like text()", "Calls still running when the script ends are cancelled."}

func TestDescriptionModes(t *testing.T) {
	decider := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		return core.DecisionResult{}, nil
	})
	c, err := catalog.New([]catalog.Group{{Name: "k8s", Description: "Kubernetes.", Tools: []core.Tool{plainTool()}}})
	if err != nil {
		t.Fatal(err)
	}
	kv, err := state.NewMemory().KV(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := state.NewMemory().Blobs(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		tools []core.Tool
		opts  Options
	}{
		{name: "eager", tools: []core.Tool{plainTool()}},
		{name: "eager_classify", tools: []core.Tool{plainTool()}, opts: Options{Decider: decider}},
		{name: "catalog_classify", opts: Options{Catalog: c, Decider: decider}},
		{name: "eager_kv", tools: []core.Tool{plainTool()}, opts: Options{KV: kv}},
		{name: "eager_kv_blobs", tools: []core.Tool{plainTool()}, opts: Options{KV: kv, Blobs: blobs}},
		{name: "catalog_blobs", opts: Options{Catalog: c, Blobs: blobs}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toolMode, err := Description(tc.tools, tc.opts, ToolMode)
			if err != nil {
				t.Fatal(err)
			}
			if want := newTool(t, tc.opts, tc.tools...).Description(); toolMode != want {
				t.Fatalf("ToolMode description differs from the tool's:\n%s\nwant:\n%s", toolMode, want)
			}
			agent, err := Description(tc.tools, tc.opts, AgentMode)
			if err != nil {
				t.Fatal(err)
			}
			for _, absent := range toolModeOnly {
				if strings.Contains(agent, absent) {
					t.Errorf("AgentMode description promises %q:\n%s", absent, agent)
				}
			}
			for _, want := range []string{
				"return value: records value as the script's result. It is not printed; you see it in the next turn.",
				"Effectful calls still pending when the script ends are awaited and fail the script; read-only calls still pending are cancelled.",
				"codemode cannot call itself.",
			} {
				if !strings.Contains(agent, want) {
					t.Errorf("AgentMode description lacks %q:\n%s", want, agent)
				}
			}
			// The tool list, discovery and classify sections are shared.
			_, toolSections, _ := strings.Cut(toolMode, "codemode cannot call itself.")
			_, agentSections, _ := strings.Cut(agent, "codemode cannot call itself.")
			if toolSections != agentSections {
				t.Errorf("sections after the contract differ:\n%s\nwant:\n%s", agentSections, toolSections)
			}
			if tc.opts.Decider != nil && !strings.Contains(agent, "only through tools and classify.") {
				t.Errorf("AgentMode description does not mention classify in the sandbox rule:\n%s", agent)
			}
		})
	}
}
