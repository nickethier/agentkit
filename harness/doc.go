// Package harness is the agent-execution contract: a caller hands a Harness
// an Request and later collects an Result or an
// *ExecutionError. The contract assumes nothing about how an
// implementation runs the agent; it may be in-process, backed by a workflow
// engine, or a remote session.
//
// A durable parent may use a Harness as its child harness only if the
// implementation meets two rules:
//
//  1. Start is idempotent by ExecutionID. The parent derives the child ID
//     deterministically from its dispatch operation with ChildExecutionID.
//  2. A terminal result stays retrievable by ID after the parent restarts.
//
// An implementation that cannot meet these (e.g. a session without
// persistence) is still a valid top-level harness. A durable parent that
// loses such a child on recovery moves to StateNeedsReconciliation instead of
// re-spawning it.
package harness
