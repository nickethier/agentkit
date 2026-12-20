package codeexec_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/internal/codeexec"
)

// stackChildEnv marks a test binary re-run by runInChild.
const stackChildEnv = "CODEMODE_STACK_CHILD"

// runInChild re-runs the calling test in a child test binary, so a script
// that overflows the Go stack kills the child rather than the whole suite.
// It returns true in the child, which then runs the test body; the parent
// fails unless the child exits cleanly.
func runInChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(stackChildEnv) == "1" {
		return true
	}
	cmd := exec.CommandContext(executeContext(t), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), stackChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > 4096 {
			tail = tail[:4096]
		}
		t.Fatalf("child process: %v\n%s", err, tail)
	}
	return false
}

const unboundedRecursion = `function f(){ return f(); }`

// recurseDeep is a recursive function that counts its own depth.
const recurseDeep = `function down(n){ return n === 0 ? 0 : 1 + down(n - 1); }`

func TestToolModeUnboundedRecursionThrowsStackOverflow(t *testing.T) {
	if !runInChild(t) {
		return
	}
	out, err := runToolScript(t, unboundedRecursion+` try { f(); } catch (e) { return e instanceof InternalError && e.message === "stack overflow"; }`)
	if err != nil || !strings.HasSuffix(out, "\ntrue") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestAgentModeUnboundedRecursionThrowsStackOverflow(t *testing.T) {
	if !runInChild(t) {
		return
	}
	r := execute(t, executeContext(t), agentScript(unboundedRecursion+` let caught; try { f(); } catch (e) { caught = e instanceof InternalError && e.message === "stack overflow"; } return agent.complete(caught);`))
	if !r.OK || string(r.Completion) != "true" {
		t.Fatalf("result = %+v", r)
	}
}

func TestUncaughtUnboundedRecursionFailsScript(t *testing.T) {
	if !runInChild(t) {
		return
	}
	_, err := runToolScript(t, unboundedRecursion+` f();`)
	if err == nil || !strings.Contains(err.Error(), "InternalError: stack overflow") {
		t.Fatalf("tool mode err = %v", err)
	}
	r := execute(t, executeContext(t), agentScript(unboundedRecursion+` f();`))
	if r.OK || !strings.Contains(r.Error, "InternalError: stack overflow") {
		t.Fatalf("agent mode result = %+v", r)
	}
}

func TestDeepRecursionSucceeds(t *testing.T) {
	if !runInChild(t) {
		return
	}
	out, err := runToolScript(t, recurseDeep+` return down(2000);`)
	if err != nil || !strings.HasSuffix(out, "\n2000") {
		t.Fatalf("tool mode out = %q, err = %v", out, err)
	}
	r := execute(t, executeContext(t), agentScript(recurseDeep+` return agent.complete(down(2000));`))
	if !r.OK || string(r.Completion) != "2000" {
		t.Fatalf("agent mode result = %+v", r)
	}
	var n int
	if err := json.Unmarshal(r.Return, &n); err != nil || n != 2000 {
		t.Fatalf("agent mode return = %s, err = %v", r.Return, err)
	}
}

// runToolScript runs code through the codemode tool over no tools.
func runToolScript(t *testing.T, code string) (string, error) {
	t.Helper()
	cm, err := codeexec.New(nil, codeexec.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	in, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Execute(executeContext(t), in)
}
