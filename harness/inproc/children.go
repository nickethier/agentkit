package inproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// ChildConfig enables agents.* for the executions a Harness runs.
type ChildConfig struct {
	// Harness runs child executions; nil means the parent's own Harness. It
	// must meet the child-harness rules in harness/doc.go: Start is
	// idempotent by ExecutionID, and a terminal result stays retrievable
	// by ID after a restart. A foreign harness's
	// children count toward the parent's child limits, but their model
	// usage counts only if it shares the parent's budget tree.
	Harness harness.Harness
	// Delegable is the host delegation policy: a parent can delegate only
	// the tools it is granted for which Delegable returns true. nil allows
	// every granted tool.
	Delegable func(core.Tool) bool
}

// defaultChildLimits are the structural limits of the internal budget tree
// used when Config.Budget is nil.
var defaultChildLimits = budget.Limits{MaxDepth: 2, MaxActiveChildrenPerParent: 4, MaxActiveChildren: 8, MaxChildren: 24}

// maxDispatchBytes bounds a dispatch's task and context together.
const maxDispatchBytes = 256 << 10

// Spawn and await rejection codes scripts see as e.code.
const (
	codeInvalidDispatch    = "INVALID_DISPATCH_REQUEST"
	codeToolNotDelegable   = "TOOL_NOT_DELEGABLE"
	codeUnsupported        = "UNSUPPORTED"
	codeMaxRecursionDepth  = "MAX_RECURSION_DEPTH"
	codeTooManyChildren    = "TOO_MANY_CHILDREN"
	codeUnknownChild       = "UNKNOWN_CHILD"
	codeChildFailed        = "CHILD_FAILED"
	codeChildCancelled     = "CHILD_CANCELLED"
	codeResultTooLarge     = "RESULT_TOO_LARGE"
	msgNotDelegable        = "a requested tool cannot be delegated"
	defaultChildCancelNote = "cancelled by parent"
)

// children is a session's view of the children its current script may
// address: every child a spawn op of the script created. It is rebuilt from
// the code stream when a script starts, so a resumed script can await
// children spawned before the restart.
type children struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (c *children) reset(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ids = make(map[string]bool, len(ids))
	for _, id := range ids {
		c.ids[id] = true
	}
}

func (c *children) add(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ids == nil {
		c.ids = map[string]bool{}
	}
	c.ids[id] = true
}

func (c *children) has(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ids[id]
}

// childHarness is the harness children run on.
func (s *session) childHarness() harness.Harness { return childHarnessOf(s.h) }

// childHarnessOf is the harness h's executions run children on.
func childHarnessOf(h *Harness) harness.Harness {
	if c := h.cfg.Children; c != nil && c.Harness != nil {
		return c.Harness
	}
	return h
}

// Reasons recorded when a parent cancels its children.
const (
	reapScriptEnded    = "parent script ended"
	reapParentCanceled = "parent cancelled"
)

// reapChildren makes every child the turn's script may have created
// terminal, in spawn order: it cancels each that is not, and waits for it.
// It returns the spawn ops of lost children, those whose spawn delivered
// an ID but which the child harness does not know. A spawn that never
// delivered may not have created its child, so a missing child is not
// lost then. Reaping is idempotent, so a parent resumed before it commits
// reaps again.
func reapChildren(ctx context.Context, h *Harness, codeExecutionID, reason string) ([]harness.OpRef, error) {
	c, err := readCodeStream(ctx, &h.cfg, codeExecutionID)
	if err != nil {
		return nil, err
	}
	ch := childHarnessOf(h)
	var lost []harness.OpRef
	for _, n := range c.spawns {
		id := harness.ChildExecutionID(fmt.Sprintf("%s#%d", codeExecutionID, n))
		st, err := ch.Status(ctx, id)
		switch {
		case errors.Is(err, harness.ErrNotFound):
			if c.spawned[n] {
				o := c.spawnOps[n]
				lost = append(lost, opRef(codeExecutionID, codeexec.OpSummary{Ordinal: n, Kind: o.Kind, Target: o.Target, ArgsHash: o.ArgsHash}))
			}
			continue
		case err != nil:
			return nil, err
		case st.State != harness.StateRunning && st.State != harness.StateInterrupted:
			continue
		}
		if err := ch.Cancel(ctx, id, reason); err != nil {
			return nil, err
		}
		exec, err := ch.Resume(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, err := exec.Wait(ctx); !terminalOutcome(err) {
			return nil, err
		}
	}
	return lost, nil
}

// lostChildObserved reports whether the script saw a child as lost: a
// result() or cancel() that rejected NEEDS_RECONCILIATION.
func lostChildObserved(ops []codeexec.OpSummary) bool {
	for _, o := range ops {
		if (o.Kind == codeexec.KindAgentResult || o.Kind == codeexec.KindAgentCancel) && o.ErrorCode == string(harness.CodeNeedsReconciliation) {
			return true
		}
	}
	return false
}

// agentsOptions reports whether this execution may spawn children and, if
// so, what its description says about the tree's limits.
func (s *session) agentsOptions() *codeexec.AgentsOptions {
	if s.cfg.Children == nil {
		return nil
	}
	l := s.tree.Limits()
	depth := s.tree.Depth(s.id)
	if l.MaxDepth > 0 && depth >= l.MaxDepth {
		return nil
	}
	o := &codeexec.AgentsOptions{MaxActivePerParent: l.MaxActiveChildrenPerParent}
	if l.MaxDepth > 0 {
		o.MaxDepthRemaining = l.MaxDepth - depth
	}
	return o
}

// agentBindings are the bindings behind agents.*.
func (s *session) agentBindings() []codeexec.Binding {
	return codeexec.AgentBindings(s.spawnChild, s.childResult, s.cancelChild)
}

// dispatchRequest is the script's agents.spawn argument.
type dispatchRequest struct {
	Task    string          `json:"task"`
	Context json.RawMessage `json:"context"`
	Tools   json.RawMessage `json:"tools"`
	Output  *struct {
		Schema            json.RawMessage `json:"schema"`
		RequiredArtifacts json.RawMessage `json:"requiredArtifacts"`
	} `json:"output"`
	Limits *struct {
		MaxTurns      int   `json:"maxTurns"`
		MaxModelCalls int   `json:"maxModelCalls"`
		TimeoutMs     int64 `json:"timeoutMs"`
	} `json:"limits"`
}

func bindingError(code, msg string) error { return &codeexec.BindingError{Code: code, Message: msg} }

// spawnChild creates, or after a restart reattaches, the child of the
// calling spawn op. Its ID is derived from the op ID, so a retried op
// reaches the same child; the child's request is derived only from the
// op's arguments and the parent's journaled request, so the retry's Start
// is equivalent and reattaches.
func (s *session) spawnChild(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
	opID := codeexec.OperationID(ctx)
	id := harness.ChildExecutionID(opID)
	ch := s.childHarness()
	// A retried spawn whose child exists reattaches it as created, before
	// anything about the host's current policy is consulted: the ID
	// belongs to this op, whose arguments replay verified.
	switch exec, err := ch.Resume(ctx, id); {
	case err == nil:
		return s.spawned(ctx, exec)
	case !errors.Is(err, harness.ErrNotFound):
		return codeexec.Outcome{}, s.abortScript(ctx, err)
	}
	req, err := s.childRequest(ctx, opID, args)
	if err != nil {
		return codeexec.Outcome{}, err
	}
	switch err := s.tree.AdmitChild(s.id, id); {
	case errors.Is(err, budget.ErrMaxDepth):
		return codeexec.Outcome{}, bindingError(codeMaxRecursionDepth, "the subagent depth limit is reached")
	case err != nil:
		return codeexec.Outcome{}, bindingError(codeTooManyChildren, "too many subagents")
	}
	exec, err := ch.Start(ctx, req)
	if errors.Is(err, harness.ErrExecutionConflict) {
		// Created concurrently since the Resume above; keep its request.
		exec, err = ch.Resume(ctx, id)
	}
	var ae *harness.ExecutionError
	switch {
	case err == nil:
	case errors.As(err, &ae) && ae.Code == harness.CodeInvalidRequest:
		s.tree.ReleaseChild(id)
		return codeexec.Outcome{}, bindingError(codeInvalidDispatch, "the subagent request was refused: "+ae.Message)
	case errors.Is(err, harness.ErrUnsupported):
		s.tree.ReleaseChild(id)
		return codeexec.Outcome{}, bindingError(codeUnsupported, "the subagent request uses an unsupported feature")
	default:
		return codeexec.Outcome{}, s.abortScript(ctx, err)
	}
	return s.spawned(ctx, exec)
}

// spawned registers a created or reattached child with the script and the
// tree, and delivers its handle.
func (s *session) spawned(ctx context.Context, exec harness.Execution) (codeexec.Outcome, error) {
	id := exec.ID()
	if s.tree.Depth(id) == 0 {
		// Reattached before the tree knew it (a fresh process restores
		// only children whose spawns delivered): register it as it is.
		st, err := s.childHarness().Status(ctx, id)
		if err != nil {
			return codeexec.Outcome{}, s.abortScript(ctx, err)
		}
		s.tree.RestoreChild(s.id, id, st.State == harness.StateRunning || st.State == harness.StateInterrupted)
	}
	s.kids.add(id)
	s.watchChild(exec)
	value, err := json.Marshal(map[string]string{"id": id})
	if err != nil {
		return codeexec.Outcome{}, err
	}
	return codeexec.Outcome{Value: value}, nil
}

// reattachChildren resumes every non-terminal child in ids and watches it.
// A child the harness does not know is left to the script's result() and
// to reaping, which decide deterministically whether it was lost.
func (s *session) reattachChildren(ctx context.Context, ids []string) error {
	ch := s.childHarness()
	for _, id := range ids {
		st, err := ch.Status(ctx, id)
		switch {
		case errors.Is(err, harness.ErrNotFound):
			continue
		case err != nil:
			return err
		case st.State != harness.StateRunning && st.State != harness.StateInterrupted:
			continue
		}
		exec, err := ch.Resume(ctx, id)
		if err != nil {
			return err
		}
		s.watchChild(exec)
	}
	return nil
}

// watchChild frees the child's active slot in the tree once it is terminal.
// It stops, without freeing the slot, if the harness stops first. A child
// already watched in this harness is not watched twice.
func (s *session) watchChild(exec harness.Execution) {
	h, id := s.h, exec.ID()
	h.watchMu.Lock()
	if h.watched[id] {
		h.watchMu.Unlock()
		return
	}
	h.watched[id] = true
	h.watchMu.Unlock()
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer func() {
			h.watchMu.Lock()
			delete(h.watched, id)
			h.watchMu.Unlock()
		}()
		_, err := exec.Wait(h.base)
		if terminalOutcome(err) {
			s.tree.EndChild(exec.ID())
		}
	}()
}

// terminalOutcome reports whether err from Wait means the execution is
// terminal: success, or a structured execution failure.
func terminalOutcome(err error) bool {
	var ae *harness.ExecutionError
	return err == nil || errors.As(err, &ae)
}

// abortScript stops the running script as a crash would, so a host failure
// is never journaled as an outcome the script observed: the run's context
// ends, codemode writes nothing more, and the execution stays INTERRUPTED.
// If ctx already ended, the script or host is stopping anyway.
func (s *session) abortScript(ctx context.Context, cause error) error {
	if ctx.Err() == nil {
		s.abortMu.Lock()
		if s.abortCause == nil {
			s.abortCause = cause
		}
		stop := s.abortRun
		s.abortMu.Unlock()
		if stop != nil {
			stop()
		}
	}
	return context.Cause(ctx)
}

// childRequest derives the child's Request from the spawn op's
// arguments and this execution's journaled request. It must be a pure
// function of those, so a retried spawn reproduces the same request.
func (s *session) childRequest(ctx context.Context, opID string, args json.RawMessage) (harness.Request, error) {
	var d dispatchRequest
	if err := decodeStrict(args, &d); err != nil {
		return harness.Request{}, bindingError(codeInvalidDispatch, "the request has an unknown field or a value of the wrong type")
	}
	if strings.TrimSpace(d.Task) == "" {
		return harness.Request{}, bindingError(codeInvalidDispatch, "task is required")
	}
	if len(d.Task)+len(d.Context) > maxDispatchBytes {
		return harness.Request{}, bindingError(codeInvalidDispatch, "task and context exceed 256 KiB")
	}
	req := harness.Request{
		ExecutionID:       harness.ChildExecutionID(opID),
		ParentExecutionID: s.id,
		Task:              d.Task,
	}
	if len(d.Context) > 0 && string(d.Context) != "null" {
		c, err := codeexec.CanonicalJSON(ctx, d.Context, requestValueLimits)
		if err != nil {
			return harness.Request{}, bindingError(codeInvalidDispatch, "context is not a supported JSON value")
		}
		req.Context = c
	}
	names, err := s.delegatedTools(d.Tools)
	if err != nil {
		return harness.Request{}, err
	}
	req.Tools = harness.ToolGrant{Names: names}
	if o := d.Output; o != nil {
		if len(o.RequiredArtifacts) > 0 && string(o.RequiredArtifacts) != "null" {
			return harness.Request{}, bindingError(codeUnsupported, "required artifacts are not supported yet")
		}
		if len(o.Schema) > 0 && string(o.Schema) != "null" {
			if _, err := compileOutputSchema(ctx, o.Schema); err != nil {
				return harness.Request{}, bindingError(codeInvalidDispatch, "output schema is invalid or unsupported")
			}
			req.Output.Schema = o.Schema
		}
	}
	if l := d.Limits; l != nil {
		if l.MaxTurns < 0 || l.MaxModelCalls < 0 || l.TimeoutMs < 0 || l.TimeoutMs > int64(time.Duration(1<<62)/time.Millisecond) {
			return harness.Request{}, bindingError(codeInvalidDispatch, "limits must be non-negative integers")
		}
		req.Limits = harness.Limits{MaxTurns: l.MaxTurns, MaxModelCalls: l.MaxModelCalls, MaxWallTime: time.Duration(l.TimeoutMs) * time.Millisecond}
	}
	return req, nil
}

// delegatedTools resolves a dispatch's tools selection against what this
// execution may delegate: its granted tools that the delegation policy
// allows. Omitted is none and "all" is every delegable tool. A name may be
// a catalog name or a script identifier. Any name outside the delegable
// set refuses the whole spawn with the same error, so a refusal does not
// reveal whether the tool exists.
func (s *session) delegatedTools(sel json.RawMessage) ([]string, error) {
	byRef := map[string]string{}
	var all []string
	if s.cfg.Catalog != nil {
		for _, t := range grantedView(s.cfg.Catalog, s.fold.request.Tools).Tools() {
			if p := s.cfg.Children.Delegable; p != nil && !p(t) {
				continue
			}
			name := t.Name()
			all = append(all, name)
			byRef[name] = name
			byRef[codeexec.ToolID(name)] = name
		}
	}
	var refs []string
	var word string
	switch {
	case len(sel) == 0 || string(sel) == "null":
		return nil, nil
	case json.Unmarshal(sel, &word) == nil && word == "all":
		slices.Sort(all)
		return all, nil
	case json.Unmarshal(sel, &refs) != nil:
		return nil, bindingError(codeInvalidDispatch, `tools must be an array of tool names or "all"`)
	}
	var names []string
	for _, r := range refs {
		name, ok := byRef[r]
		if !ok {
			return nil, bindingError(codeToolNotDelegable, msgNotDelegable)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// childArgs is the argument of a handle's result() and cancel().
type childArgs struct {
	ID     string  `json:"id"`
	Reason *string `json:"reason"`
}

// child decodes a handle call's arguments and checks that they name a
// child of the current script.
func (s *session) child(args json.RawMessage) (childArgs, error) {
	var a childArgs
	if err := decodeStrict(args, &a); err != nil || !s.kids.has(a.ID) {
		return childArgs{}, bindingError(codeUnknownChild, "not a subagent of this script")
	}
	return a, nil
}

// childResult waits for a child and delivers its outcome: {"result":
// envelope} when it completed, {"error": ...} when it failed or was
// cancelled. A child the harness no longer knows was lost; the parent then
// needs reconciliation.
func (s *session) childResult(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
	a, err := s.child(args)
	if err != nil {
		return codeexec.Outcome{}, err
	}
	res, err := s.waitChild(ctx, a.ID)
	var ae *harness.ExecutionError
	var value any
	switch {
	case err == nil:
		value = map[string]any{"result": envelope(res)}
	case errors.As(err, &ae):
		code := codeChildFailed
		if ae.Code == harness.CodeCancelled {
			code = codeChildCancelled
		}
		value = map[string]any{"error": childErrorValue(code, ae.Message, a.ID, string(ae.Code))}
	default:
		return codeexec.Outcome{}, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return codeexec.Outcome{}, err
	}
	if len(data) > s.maxResultBytes() {
		data, err = json.Marshal(map[string]any{"error": childErrorValue(codeResultTooLarge, "the subagent's result exceeds the result size limit", a.ID, "")})
		if err != nil {
			return codeexec.Outcome{}, err
		}
	}
	return codeexec.Outcome{Value: data}, nil
}

func childErrorValue(code, msg, id, childCode string) map[string]string {
	return map[string]string{"code": code, "message": msg, "childId": id, "childCode": childCode}
}

// cancelChild cancels a child and waits until it is terminal.
func (s *session) cancelChild(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
	a, err := s.child(args)
	if err != nil {
		return codeexec.Outcome{}, err
	}
	reason := defaultChildCancelNote
	if a.Reason != nil {
		reason = *a.Reason
	}
	switch err := s.childHarness().Cancel(ctx, a.ID, reason); {
	case errors.Is(err, harness.ErrNotFound):
		return codeexec.Outcome{}, lostChild(a.ID)
	case err != nil:
		return codeexec.Outcome{}, s.abortScript(ctx, err)
	}
	var ae *harness.ExecutionError
	if _, err := s.waitChild(ctx, a.ID); err != nil && !errors.As(err, &ae) {
		return codeexec.Outcome{}, err
	}
	return codeexec.Outcome{Value: json.RawMessage(`null`)}, nil
}

// waitChild reattaches child id and waits for its outcome. It returns the
// result, a structured execution failure, or a binding error; a host
// failure aborts the script.
func (s *session) waitChild(ctx context.Context, id string) (harness.Result, error) {
	exec, err := s.childHarness().Resume(ctx, id)
	switch {
	case errors.Is(err, harness.ErrNotFound):
		return harness.Result{}, lostChild(id)
	case err != nil:
		return harness.Result{}, s.abortScript(ctx, err)
	}
	res, err := exec.Wait(ctx)
	if terminalOutcome(err) {
		return res, err
	}
	return harness.Result{}, s.abortScript(ctx, err)
}

func lostChild(id string) error {
	return bindingError(string(harness.CodeNeedsReconciliation), "subagent "+id+" was lost")
}

// maxResultBytes is the runtime's op result limit.
func (s *session) maxResultBytes() int {
	if n := s.cfg.Runtime.MaxOpResultBytes; n > 0 {
		return n
	}
	return codeexec.DefaultMaxOpResultBytes
}

// envelope is the script-facing Result.
func envelope(r harness.Result) map[string]any {
	m := r.Metadata
	artifacts := map[string]any{}
	for name, a := range r.Artifacts {
		artifacts[name] = map[string]any{"id": a.ID, "name": a.Name, "mediaType": a.MediaType, "size": a.Size, "digest": a.Digest}
	}
	env := map[string]any{
		"artifacts": artifacts,
		"metadata": map[string]any{
			"executionId":        m.ExecutionID,
			"parentExecutionId":  m.ParentExecutionID,
			"startedAt":          m.StartedAt.UTC().Format(time.RFC3339Nano),
			"completedAt":        m.CompletedAt.UTC().Format(time.RFC3339Nano),
			"durationMs":         m.CompletedAt.Sub(m.StartedAt).Milliseconds(),
			"turns":              m.Turns,
			"reissuedModelCalls": m.ReissuedModelCalls,
			"usage": map[string]any{
				"modelCalls":   m.Usage.ModelCalls,
				"inputTokens":  m.Usage.InputTokens,
				"outputTokens": m.Usage.OutputTokens,
			},
		},
	}
	if len(r.Output) > 0 {
		env["output"] = r.Output
	}
	return env
}

// decodeStrict decodes one JSON value into v, refusing unknown fields and
// trailing data.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
