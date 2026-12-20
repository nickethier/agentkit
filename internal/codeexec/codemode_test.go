package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
)

func newTool(t *testing.T, opts Options, tools ...core.Tool) core.Tool {
	t.Helper()
	cm, err := New(tools, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return cm
}

func execute(t *testing.T, ctx context.Context, cm core.Tool, code string) (string, error) {
	t.Helper()
	in, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Execute(ctx, in)
}

func TestNewDefaults(t *testing.T) {
	cm := newTool(t, Options{}, plainTool())
	if cm.Name() != "codemode" {
		t.Errorf("Name = %q", cm.Name())
	}
	var schema map[string]any
	if err := json.Unmarshal(cm.Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	if req, _ := schema["required"].([]any); len(req) != 1 || req[0] != "code" {
		t.Errorf("schema = %s", cm.Schema())
	}
	if !strings.Contains(cm.Description(), "- tools.plain: Returns plain text.\n  input schema: ") {
		t.Errorf("description = %s", cm.Description())
	}
}

func TestNewCustomName(t *testing.T) {
	cm := newTool(t, Options{Name: "script"}, plainTool())
	if cm.Name() != "script" || !strings.Contains(cm.Description(), "script cannot call itself.") {
		t.Fatalf("name = %q, description = %s", cm.Name(), cm.Description())
	}
}

func TestNewRejectsCollision(t *testing.T) {
	if _, err := New([]core.Tool{namedTool{name: "a-b"}, namedTool{name: "a_b"}}, Options{}); err == nil {
		t.Fatal("expected collision error")
	}
}

func TestNewRejectsToolWithOwnName(t *testing.T) {
	_, err := New([]core.Tool{plainTool(), namedTool{name: "codemode"}}, Options{})
	if err == nil || !strings.Contains(err.Error(), `tool "codemode" has the codemode tool's own name`) {
		t.Fatalf("default name: err = %v", err)
	}
	_, err = New([]core.Tool{namedTool{name: "script"}}, Options{Name: "script"})
	if err == nil || !strings.Contains(err.Error(), `tool "script" has the codemode tool's own name`) {
		t.Fatalf("custom name: err = %v", err)
	}
	if _, err := New([]core.Tool{namedTool{name: "codemode"}}, Options{Name: "script"}); err != nil {
		t.Fatalf("different name: err = %v", err)
	}
}

func TestExecuteSuccess(t *testing.T) {
	cm := newTool(t, Options{}, sleepTool(nil))
	out, err := execute(t, context.Background(), cm, `const r = await tools.sleep({ms: 1, value: "hi"}); return r.echo;`)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !strings.HasPrefix(out, "Script completed in ") || !strings.HasSuffix(out, "\nhi") {
		t.Fatalf("out = %q", out)
	}
}

func TestExecuteFailureCarriesWholeResult(t *testing.T) {
	cm := newTool(t, Options{}, failTool())
	out, err := execute(t, context.Background(), cm, `text("partial"); await tools.fail({});`)
	if out != "" || err == nil {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "Script failed in ") || !strings.HasSuffix(msg, "\npartial\nScript error: Error: tool exploded") {
		t.Fatalf("err = %q", msg)
	}
}

func TestExecuteErrorMessageUsesOutputCap(t *testing.T) {
	_, err := execute(t, context.Background(), newTool(t, Options{}), "// @options: {\"max_output_tokens\": 5}\nthrow \"a\".repeat(10) + \"m\".repeat(100) + \"z\".repeat(10);")
	want := "\nScript error: " + strings.Repeat("a", 10) + "\n[... 100 characters omitted ...]\n" + strings.Repeat("z", 10)
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("err = %v", err)
	}
}

func TestExecuteEmptyThrowIsFailure(t *testing.T) {
	_, err := execute(t, context.Background(), newTool(t, Options{}), `text("partial"); throw "";`)
	if err == nil || !strings.HasPrefix(err.Error(), "Script failed in ") || !strings.HasSuffix(err.Error(), "\npartial\nScript error: script threw a value with no message") {
		t.Fatalf("err = %v", err)
	}
}

func TestExecuteInvalidInput(t *testing.T) {
	cm := newTool(t, Options{})
	if _, err := cm.Execute(context.Background(), json.RawMessage(`{"code": 5}`)); err == nil || !strings.Contains(err.Error(), "invalid codemode input") {
		t.Fatalf("err = %v", err)
	}
}

func TestExecuteMissingCode(t *testing.T) {
	cm := newTool(t, Options{})
	for _, in := range []string{`{}`, `{"code": null}`} {
		if _, err := cm.Execute(context.Background(), json.RawMessage(in)); err == nil || err.Error() != "invalid codemode input: missing code" {
			t.Fatalf("input %s: err = %v", in, err)
		}
	}
}

func TestExecuteInvalidOptions(t *testing.T) {
	cm := newTool(t, Options{})
	_, err := execute(t, context.Background(), cm, "// @options: {\"bogus\": 1}\nreturn 1;")
	if err == nil || !strings.HasPrefix(err.Error(), "Script failed in ") || !strings.Contains(err.Error(), "Script error: invalid @options line") {
		t.Fatalf("err = %v", err)
	}
}

func TestExecuteInvalidOptionsErrorUsesOutputCap(t *testing.T) {
	cm := newTool(t, Options{MaxOutputTokens: 5})
	_, err := execute(t, context.Background(), cm, "// @options: {\""+strings.Repeat("k", 100000)+"\": 1}\nreturn 1;")
	if err == nil || !strings.HasPrefix(err.Error(), "Script failed in ") || !strings.Contains(err.Error(), "characters omitted") || len(err.Error()) >= 300 {
		t.Fatalf("error length = %d, failed = %t, omitted = %t", len(fmt.Sprint(err)), err != nil && strings.HasPrefix(err.Error(), "Script failed in "), err != nil && strings.Contains(err.Error(), "characters omitted"))
	}
}

func TestExecuteTimeoutOption(t *testing.T) {
	cm := newTool(t, Options{})
	start := time.Now()
	_, err := execute(t, context.Background(), cm, "// @options: {\"timeout_ms\": 200}\ntext(\"started\"); while (true) {}")
	if err == nil || !strings.HasSuffix(err.Error(), "\nstarted\nScript error: script timed out") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestExecuteLargestTimeoutOption(t *testing.T) {
	out, err := execute(t, context.Background(), newTool(t, Options{}), "// @options: {\"timeout_ms\": 9223372036854}\nreturn 1;")
	if err != nil || !strings.HasSuffix(out, "\n1") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestExecuteMaxOutputTokensDefaultAndOption(t *testing.T) {
	cm := newTool(t, Options{MaxOutputTokens: 5}, plainTool())
	out, err := execute(t, context.Background(), cm, `text("a".repeat(10) + "m".repeat(100) + "z".repeat(10));`)
	if err != nil || !strings.HasSuffix(out, "\n"+strings.Repeat("a", 10)+"\n[... 100 characters omitted ...]\n"+strings.Repeat("z", 10)) {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	out, err = execute(t, context.Background(), cm, "// @options: {\"max_output_tokens\": 100}\ntext(\"a\".repeat(10) + \"m\".repeat(100) + \"z\".repeat(10));")
	if err != nil || strings.Contains(out, "omitted") {
		t.Fatalf("option did not raise the cap: out = %q, err = %v", out, err)
	}
}

func TestExecuteMemoryLimit(t *testing.T) {
	// About 64 MiB of strings: within the default limit, over a 32 MiB one.
	const code = `const a = []; for (let i = 0; i < 64; i++) a.push("x".repeat(1 << 20) + i); return a.length;`
	out, err := execute(t, context.Background(), newTool(t, Options{}), code)
	if err != nil || !strings.HasSuffix(out, "\n64") {
		t.Fatalf("default limit: out = %q, err = %v", out, err)
	}
	_, err = execute(t, context.Background(), newTool(t, Options{MemoryLimit: 32 << 20}), code)
	if err == nil || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("32 MiB limit: err = %v", err)
	}
}

func TestExecuteMaxOutputTokensLimit(t *testing.T) {
	out, err := execute(t, context.Background(), newTool(t, Options{}), "// @options: {\"max_output_tokens\": 2097152}\ntext(\"ok\");")
	if err != nil || !strings.HasSuffix(out, "\nok") {
		t.Fatalf("largest option: out = %q, err = %v", out, err)
	}
	cm := newTool(t, Options{MaxOutputTokens: 1 << 62}).(*codemodeTool)
	if cm.opts.MaxOutputTokens != 2097152 {
		t.Fatalf("MaxOutputTokens = %d", cm.opts.MaxOutputTokens)
	}
	out, err = execute(t, context.Background(), cm, `text("ok");`)
	if err != nil || !strings.HasSuffix(out, "\nok") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestExecuteDefaultOutputCap(t *testing.T) {
	out, err := execute(t, context.Background(), newTool(t, Options{}), `text("x".repeat(50000));`)
	if err != nil || !strings.Contains(out, "\n[... 10000 characters omitted ...]\n") {
		t.Fatalf("err = %v, out has %d bytes", err, len(out))
	}
}

func TestClassificationConfiguration(t *testing.T) {
	fields := []func(int) ClassificationLimits{
		func(n int) ClassificationLimits { return ClassificationLimits{MaxActive: n} },
		func(n int) ClassificationLimits { return ClassificationLimits{MaxCalls: n} },
		func(n int) ClassificationLimits { return ClassificationLimits{MaxQuestions: n} },
		func(n int) ClassificationLimits { return ClassificationLimits{MaxInputBytes: n} },
		func(n int) ClassificationLimits { return ClassificationLimits{MaxResultBytes: n} },
	}
	defaults := []int{4, 64, 32, 1 << 20, 2 << 20}
	for i, set := range fields {
		for _, n := range []int{-1, defaults[i] + 1} {
			if _, err := New(nil, Options{ClassificationLimits: set(n)}); err == nil {
				t.Errorf("field %d value %d accepted", i, n)
			}
		}
	}
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return simpleResult(in), nil
	})
	cm := newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1, MaxCalls: 2, MaxQuestions: 1, MaxInputBytes: 100, MaxResultBytes: 200}})
	desc := cm.Description()
	for _, want := range []string{"tools and classify", "16 tool and classification calls", "classify(", "choice", "score", "noul", "model", "usage", "1 active", "2 admitted", "1 questions", "100 bytes", "200 bytes", "cannot select"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description missing %q", want)
		}
	}
	out, err := execute(t, context.Background(), cm, `// @options: {"MaxCalls":100}
return true;`)
	if err == nil || out != "" {
		t.Fatal("script raised trusted cap")
	}
}

func TestClassificationDescriptionPreservesTrustedDuplicates(t *testing.T) {
	const outside = "There is no fetch, require, file system, network, or timers; the script reaches the outside world only through tools."
	const shared = "At most 16 tool calls run at once; more wait their turn, and more than 1024 pending calls reject."
	duplicate := outside + " " + shared
	tool := namedTool{name: "echo", description: duplicate}
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return simpleResult(in), nil
	})
	enabled := newTool(t, Options{Name: duplicate, Decider: d}, tool)
	for _, want := range []string{
		"There is no fetch, require, file system, network, or timers; the script reaches the outside world only through tools and classify.",
		"At most 16 tool and classification calls run at once in total; more wait their turn, and more than 1024 pending calls reject.",
		"- tools.echo: " + duplicate,
		duplicate + " cannot call itself.",
	} {
		if !strings.Contains(enabled.Description(), want) {
			t.Errorf("enabled description lost %q", want)
		}
	}
	disabled := newTool(t, Options{Name: duplicate}, tool)
	if disabled.Description() != buildDescription(duplicate, bind(t, tool), DefaultInlineBudget) {
		t.Fatal("disabled description changed")
	}
}
