package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Binding kinds behind agents.*, as recorded in an op's kind; each binding's
// Target equals its Kind.
const (
	// KindAgentSpawn creates or reattaches a child execution. Its value is
	// {"id": childExecutionID}.
	KindAgentSpawn = "agent.spawn"
	// KindAgentResult waits for a child's outcome. Its value is
	// {"result": AgentResult} or {"error": {code, message, childId,
	// childCode}}; a rejection means the host could not tell the outcome.
	KindAgentResult = "agent.result"
	// KindAgentCancel cancels a child and waits until it is terminal.
	KindAgentCancel = "agent.cancel"
)

// agentsNamespace is where the agent bindings are installed; the AgentMode
// prelude captures it and removes it from the global object, so scripts
// reach the bindings only through agents.* and handles.
const agentsNamespace = "__agents"

// AgentBindings returns the bindings behind agents.spawn, agents.dispatch
// and handles, each running the given function as its Call. spawn and
// cancel are idempotent and result is read-only, so recovery retries an
// interrupted call under its original operation ID: spawn must reattach
// the child that operation created, and result must wait for that child
// again. The bindings work only in AgentMode and only as a complete set.
func AgentBindings(spawn, result, cancel func(ctx context.Context, args json.RawMessage) (Outcome, error)) []Binding {
	b := func(name, kind string, effects Effects, call func(ctx context.Context, args json.RawMessage) (Outcome, error)) Binding {
		return Binding{Path: agentsNamespace + "." + name, Kind: kind, Target: kind, Effects: effects, Call: call}
	}
	return []Binding{
		b("spawn", KindAgentSpawn, Effects{Idempotent: true}, spawn),
		b("result", KindAgentResult, Effects{ReadOnly: true}, result),
		b("cancel", KindAgentCancel, Effects{Idempotent: true}, cancel),
	}
}

// agentPaths is the path each agent binding kind must be installed at.
var agentPaths = map[string]string{
	KindAgentSpawn:  agentsNamespace + ".spawn",
	KindAgentResult: agentsNamespace + ".result",
	KindAgentCancel: agentsNamespace + ".cancel",
}

// validateAgentBindings checks that agent bindings appear only in AgentMode,
// as the complete set from AgentBindings.
func validateAgentBindings(mode Mode, bindings []Binding) error {
	found := 0
	for _, b := range bindings {
		path, ok := agentPaths[b.Kind]
		if !ok {
			continue
		}
		if b.Path != path {
			return fmt.Errorf("codemode: %s binding must be at %q, not %q", b.Kind, path, b.Path)
		}
		found++
	}
	switch {
	case found == 0:
		return nil
	case mode != AgentMode:
		return errors.New("codemode: agent bindings need AgentMode")
	case found != len(agentPaths):
		return errors.New("codemode: agent bindings must be the complete set from AgentBindings")
	}
	return nil
}

// AgentsOptions adds agents.* to an AgentMode description. The caller
// installs AgentBindings in every script the description covers.
type AgentsOptions struct {
	// MaxDepthRemaining is how many more levels of children may be created
	// below the agent; 0 means unlimited.
	MaxDepthRemaining int
	// MaxActivePerParent bounds the agent's children running at once; 0
	// means unlimited.
	MaxActivePerParent int
}

// agentsDescription documents agents.* for the model.
func agentsDescription(o AgentsOptions) string {
	depth, active := "Subagents may nest without a depth limit", "unlimited active children"
	if o.MaxDepthRemaining > 0 {
		depth = fmt.Sprintf("Subagents may nest up to %d levels below you", o.MaxDepthRemaining)
	}
	if o.MaxActivePerParent > 0 {
		active = fmt.Sprintf("%d active children", o.MaxActivePerParent)
	}
	return `

Subagents:
agents.spawn starts a child agent that works on its own task concurrently with you and returns a handle; agents.dispatch starts one and waits for its result.

interface AgentDispatchRequest {
  task: string;                     // what the child must accomplish
  context?: unknown;                // JSON data the child sees as untrusted input
  tools?: string[] | "all";         // tool names or ids from your own tools; omitted means none, "all" means all of yours
  output?: { schema?: object };     // JSON Schema the child's agent.complete value must satisfy
  limits?: { maxTurns?: number; maxModelCalls?: number; timeoutMs?: number };
}
interface AgentResult<T = unknown> {
  output?: T;                       // the child's agent.complete value
  artifacts: Record<string, unknown>;
  metadata: { executionId: string; parentExecutionId: string; startedAt: string; completedAt: string; durationMs: number; turns: number; reissuedModelCalls: number; usage: { modelCalls: number; inputTokens: number; outputTokens: number } };
}
interface AgentHandle<T = unknown> {
  readonly id: string;
  result(): Promise<AgentResult<T>>;     // rejects with e.code CHILD_FAILED or CHILD_CANCELLED, e.childId and e.childCode
  cancel(reason?: string): Promise<void>; // resolves once the child has stopped
}
declare const agents: {
  spawn<T = unknown>(request: AgentDispatchRequest): Promise<AgentHandle<T>>;
  dispatch<T = unknown>(request: AgentDispatchRequest): Promise<AgentResult<T>>;
};

- A child starts with a fresh conversation: put everything it needs in task and context. It can use only the tools you delegate, plus the intrinsics.
- Await result() or call cancel() on every handle before the script ends; otherwise the script fails with CHILDREN_PENDING and the children are cancelled. Children do not outlive the script: pass what a later turn needs through your return value. Call agent.complete only after every child has finished.
- Spawning fails with e.code INVALID_DISPATCH_REQUEST, TOOL_NOT_DELEGABLE (a tool you cannot delegate), MAX_RECURSION_DEPTH or TOO_MANY_CHILDREN. ` + depth + `; you may run ` + active + ` at once.`
}
