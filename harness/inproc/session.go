package inproc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/internal/modelturn"
	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/state"
)

// phase is what the session does next, derived from the last acted-on event.
type phase int

const (
	phaseIdle           phase = iota // created or turn.committed: request the next turn
	phaseModelPending                // model.requested without commit: reissue
	phaseModelCommitted              // model.committed ok: classify
	phaseModelFailed                 // model.committed failed: fail the execution
	phaseCode                        // code.started: run the turn's script
)

// Sanitized modelCommitted.ErrorCode values.
const (
	errorCodeProvider        = "PROVIDER_ERROR"
	errorCodeInvalidResponse = "INVALID_RESPONSE"
	// errorCodeWallTime marks a call cut off by the execution's wall-time
	// deadline; the execution then fails with EXECUTION_TIMEOUT.
	errorCodeWallTime = "WALL_TIME_EXCEEDED"
	// errorCodeCancelled marks a call cut off by Cancel.
	errorCodeCancelled = "CANCELLED"
)

// errCancelRequested is the cause of a model call context cut off by Cancel.
var errCancelRequested = errors.New("inproc: cancel requested")

// turnRecord is one committed turn as the transcript replays it.
type turnRecord struct {
	response core.CompleteResponse
	feedback string
	executed bool
	isError  bool
}

// fold is session state rebuilt purely from the session stream.
type fold struct {
	head      uint64
	createdAt time.Time
	created   sessionCreated
	request   harness.Request
	// session is the journaled session configuration with defaults filled.
	session sessionSettings

	phase       phase
	turn        int // turn of the latest model request
	attempt     int // attempt of the latest model request in the current turn
	turns       []turnRecord
	corrections int
	committed   modelCommitted // latest commit in the current turn
	committedAt time.Time      // when committed was journaled
	code        codeStarted    // the current turn's script manifest
	// codeIDs lists every turn's code execution ID in turn order; their
	// code streams hold the script ops' admission facts.
	codeIDs []string

	// Model attempts by operation ID, for the usage rebuild: each requested
	// attempt is charged its committed charge, or its reservation if it has
	// none.
	reservations map[string]int64
	charges      map[string]int64
	usage        harness.Usage
	// Model attempts by operation ID, for MaxInputTokens: each requested
	// attempt counts its input estimate until its commit decides its input
	// (see attemptInput).
	inputEstimates map[string]int64
	inputs         map[string]int64
	reissued       int

	// Sticky facts that override the last event.
	cancel   *cancelRequested
	terminal *journal.Event
}

// apply folds one record. Records must arrive in sequence order.
func (f *fold) apply(r journal.Record) error {
	if r.Seq != f.head+1 {
		return fmt.Errorf("%w: session record %d after %d", journal.ErrCorrupt, r.Seq, f.head)
	}
	for _, e := range r.Events {
		if err := f.applyEvent(e); err != nil {
			return fmt.Errorf("%w: %s: %w", journal.ErrCorrupt, e.Kind, err)
		}
	}
	f.head = r.Seq
	return nil
}

func (f *fold) applyEvent(e journal.Event) error {
	if f.head == 0 && e.Kind != kindCreated {
		return errors.New("session does not start with agent.created")
	}
	switch e.Kind {
	case kindCreated:
		if f.head != 0 {
			return errors.New("duplicate agent.created")
		}
		if err := json.Unmarshal(e.Payload, &f.created); err != nil {
			return err
		}
		if err := json.Unmarshal(f.created.Request, &f.request); err != nil {
			return err
		}
		f.request.Context = nonNull(f.request.Context)
		f.request.Output.Schema = nonNull(f.request.Output.Schema)
		f.createdAt = e.At
		f.session = f.created.Session.withDefaults()
		f.reservations = map[string]int64{}
		f.charges = map[string]int64{}
		f.inputEstimates = map[string]int64{}
		f.inputs = map[string]int64{}
		f.phase = phaseIdle
	case kindModelRequested:
		var p modelRequested
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		f.reservations[e.OperationID] = p.Reservation
		f.inputEstimates[e.OperationID] = p.InputEstimate
		f.usage.ModelCalls++
		if p.Reissue {
			f.reissued++
		}
		f.turn, f.attempt, f.phase = p.Turn, p.Attempt, phaseModelPending
	case kindModelCommitted:
		var p modelCommitted
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		f.charges[e.OperationID] = p.Charge.Units
		f.inputs[e.OperationID] = attemptInput(int64(p.Usage.InputTokens), f.inputEstimates[e.OperationID], p.Status == modelStatusOK)
		f.usage.InputTokens += int64(p.Usage.InputTokens)
		f.usage.OutputTokens += int64(p.Usage.OutputTokens)
		f.committed, f.committedAt = p, e.At
		f.phase = phaseModelCommitted
		if p.Status != modelStatusOK {
			f.phase = phaseModelFailed
		}
	case kindCodeStarted:
		if err := json.Unmarshal(e.Payload, &f.code); err != nil {
			return err
		}
		f.codeIDs = append(f.codeIDs, f.code.CodeExecutionID)
		f.phase = phaseCode
	case kindTurnCommitted:
		var p turnCommitted
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		f.turns = append(f.turns, turnRecord{response: f.committed.ToResponse(), feedback: p.Feedback, executed: p.Executed, isError: p.IsError})
		if p.IsError {
			f.corrections++
		}
		f.attempt, f.phase = 0, phaseIdle
	case kindCancelRequested:
		var p cancelRequested
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		f.cancel = &p
	case kindCompleted, kindFailed, kindCancelled:
		if f.terminal == nil {
			f.terminal = &e
		}
	default:
		return errors.New("unknown session event kind")
	}
	return nil
}

func nonNull(m json.RawMessage) json.RawMessage {
	if string(m) == "null" {
		return nil
	}
	return m
}

// charged is the rebuilt ledger figure for this execution's model calls;
// restoreLedger adds its script ops.
func (f *fold) charged() int64 {
	var total int64
	for op, reserved := range f.reservations {
		units := reserved
		if c, ok := f.charges[op]; ok {
			units = c
		}
		if units < 0 || total > math.MaxInt64-units {
			return math.MaxInt64
		}
		total += units
	}
	return total
}

// limitInput is what the execution's model attempts count against
// MaxInputTokens: each committed attempt its attemptInput, and each attempt
// without a commit, interrupted or abandoned, its input estimate, since it
// may have been served.
func (f *fold) limitInput() int64 {
	var total int64
	for op, estimate := range f.inputEstimates {
		in, ok := f.inputs[op]
		if !ok {
			in = estimate
		}
		total = saturatingAdd(total, in)
	}
	return total
}

// committedPastDeadline reports whether the latest model call committed
// after the absolute wall-time deadline. It reads only the journal, so the
// live path and every resume of the same prefix decide alike.
func (f *fold) committedPastDeadline() bool {
	deadline, ok := f.wallDeadline()
	return ok && f.committedAt.After(deadline)
}

func (f *fold) wallDeadline() (time.Time, bool) {
	if d := f.created.Limits.MaxWallTime; d > 0 {
		return f.createdAt.Add(d), true
	}
	return time.Time{}, false
}

// status reports the folded state; a non-terminal fold reports RUNNING.
func (f *fold) status(id string) harness.Status {
	st := harness.Status{ExecutionID: id, State: harness.StateRunning, Turn: f.turn, Usage: f.usage}
	if f.terminal == nil {
		return st
	}
	switch f.terminal.Kind {
	case kindCompleted:
		st.State = harness.StateCompleted
	case kindFailed:
		st.State = harness.StateFailed
		var p failed
		if json.Unmarshal(f.terminal.Payload, &p) == nil && p.Code == harness.CodeNeedsReconciliation {
			st.State = harness.StateNeedsReconciliation
		}
	case kindCancelled:
		st.State = harness.StateCancelled
		var p cancelled
		_ = json.Unmarshal(f.terminal.Payload, &p)
		st.UncertainOps = p.UncertainOps
	}
	_, err := f.outcome(id)
	errors.As(err, &st.Err)
	return st
}

// outcome is the stored terminal result of a terminal fold.
func (f *fold) outcome(id string) (harness.Result, error) {
	switch f.terminal.Kind {
	case kindCompleted:
		var p completed
		if err := json.Unmarshal(f.terminal.Payload, &p); err != nil {
			return harness.Result{}, fmt.Errorf("%w: %w", journal.ErrCorrupt, err)
		}
		return harness.Result{Output: p.Output, Metadata: p.Metadata}, nil
	case kindCancelled:
		var p cancelled
		if err := json.Unmarshal(f.terminal.Payload, &p); err != nil {
			return harness.Result{}, fmt.Errorf("%w: %w", journal.ErrCorrupt, err)
		}
		return harness.Result{}, &harness.ExecutionError{ExecutionID: id, Code: harness.CodeCancelled, Message: p.Reason}
	default:
		var p failed
		if err := json.Unmarshal(f.terminal.Payload, &p); err != nil {
			return harness.Result{}, fmt.Errorf("%w: %w", journal.ErrCorrupt, err)
		}
		return harness.Result{}, &harness.ExecutionError{ExecutionID: id, Code: p.Code, Message: p.Message, Retryable: p.Retryable}
	}
}

// session is an execution's owner. It is the only writer of the session
// stream while the execution runs in this process, and each step acts on
// the fold and appends the result.
type session struct {
	cfg  *Config
	h    *Harness
	id   string
	fold *fold
	exec *execution
	tree *budget.Tree
	// contract is the model-facing codemode contract for the granted tools.
	contract string
	// env is what every script of this execution runs against.
	env scriptEnv
	// kv and blobs are the execution's state scope; nil without
	// Config.State.
	kv    state.KV
	blobs state.Blobs
	// scripts is what the scripts journaled so far used of the execution's
	// own limits; limits enforces them on a running script's classify calls.
	scripts limitUsage
	limits  *executionLimits
	// kids are the children the current script may address.
	kids children
	// abortRun ends the running script's context; abortCause is the host
	// failure that ended it, reported instead of the context error.
	abortMu    sync.Mutex
	abortRun   context.CancelFunc
	abortCause error
}

// used is what the execution has used of its own limits, rebuilt from the
// session stream and the code streams of its scripts.
func (s *session) used() limitUsage {
	u := s.fold.usage
	return limitUsage{calls: u.ModelCalls, input: s.fold.limitInput(), output: u.OutputTokens}.add(s.scripts)
}

// run drives the execution until it is terminal or ctx ends. Ending ctx
// writes nothing, leaving the execution INTERRUPTED.
func (s *session) run(ctx context.Context) (harness.Result, error) {
	var err error
	if s.scripts, err = restoreLedger(ctx, s.cfg, s.tree, s.id, s.fold); err != nil {
		return harness.Result{}, err
	}
	s.limits = &executionLimits{limits: s.fold.created.Limits}
	// An unavailable store decides nothing: the execution stays resumable.
	if err = s.openState(ctx); err != nil {
		return harness.Result{}, err
	}
	// Wall time is checked before each model request and, for a committed
	// call, from its journaled commit time, never from the resuming clock.
	if s.contract, err = toolContract(s.cfg, s.fold.request.Tools, s.agentsOptions(), s.kv, s.blobs); err != nil {
		err = s.fail(ctx, harness.CodeInvalidRequest, "granted tools cannot be bound", false)
	} else if s.env, err = s.newScriptEnv(ctx); err != nil {
		err = s.fail(ctx, harness.CodeInvalidRequest, "granted tools or output schema cannot be bound", false)
	}
	for err == nil && s.fold.terminal == nil {
		err = s.step(ctx)
	}
	if s.fold.terminal != nil {
		return s.fold.outcome(s.id)
	}
	if ctx.Err() != nil {
		return harness.Result{}, ErrClosed
	}
	return harness.Result{}, err
}

// openState opens the execution's state scope when Config.State is set.
func (s *session) openState(ctx context.Context) error {
	if s.cfg.State == nil {
		return nil
	}
	var err error
	if s.kv, err = s.cfg.State.KV(ctx, s.id); err != nil {
		return err
	}
	s.blobs, err = s.cfg.State.Blobs(ctx, s.id)
	return err
}

func (s *session) step(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f := s.fold
	if f.cancel == nil {
		if _, ok := s.exec.cancelRequest(); ok {
			if err := s.recordCancel(ctx); err != nil {
				return err
			}
			s.exec.ackCancel()
			return nil
		}
	}
	// Once cancel_requested is journaled the session only finishes the
	// cancel: it never calls the model, classifies or runs a script.
	if f.cancel != nil {
		return s.finishCancel(ctx)
	}
	switch f.phase {
	case phaseIdle:
		return s.requestModel(ctx, false)
	case phaseModelPending:
		return s.requestModel(ctx, true)
	case phaseModelFailed:
		if f.committedPastDeadline() || f.committed.ErrorCode == errorCodeWallTime {
			return s.fail(ctx, harness.CodeTimeout, "wall-time limit reached", false)
		}
		return s.fail(ctx, harness.CodeModelProviderFailed, "model provider failed ("+f.committed.ErrorCode+")", true)
	case phaseModelCommitted:
		// A response committed after the deadline is never classified.
		if f.committedPastDeadline() {
			return s.fail(ctx, harness.CodeTimeout, "wall-time limit reached", false)
		}
		return s.classify(ctx)
	default:
		return s.runCode(ctx)
	}
}

// recordCancel journals agent.cancel_requested for a Cancel delivered to
// this owner; from then on the fold is in cancel mode. The caller acks the
// Cancel once it has handed the request to whatever is running, so Cancel
// returns only after the running call or script has it.
func (s *session) recordCancel(ctx context.Context) error {
	reason, _ := s.exec.cancelRequest()
	return s.append(ctx, "", kindCancelRequested, cancelRequested{Reason: reason, GraceDeadline: s.cfg.Clock().Add(s.cfg.CancelGrace)})
}

// graceDeadline converts the journaled grace deadline, measured by
// Config.Clock, into the real-time deadline that bounds started calls. Time
// spent journaling the request counts against the grace, and a deadline
// already passed grants none. Without a recorded request there is no grace.
func (s *session) graceDeadline() time.Time {
	now := time.Now()
	if s.fold.cancel == nil {
		return now
	}
	return now.Add(max(s.fold.cancel.GraceDeadline.Sub(s.cfg.Clock()), 0))
}

// finishCancel ends a cancelled execution without running a script: it
// cancels the running script's children, closes the current turn's code
// stream if a script was running (§6.4) and reports the calls whose outcome
// is unknown, including the spawn of any child that was lost.
func (s *session) finishCancel(ctx context.Context) error {
	var lost []harness.OpRef
	if s.fold.phase == phaseCode {
		var err error
		if lost, err = reapChildren(ctx, s.h, s.fold.code.CodeExecutionID, reapParentCanceled); err != nil {
			return err
		}
	}
	uncertain, err := closeCodeStream(ctx, s.cfg, s.fold)
	if err != nil {
		return err
	}
	// A cancel always ends CANCELLED; a lost child's outcome is unknown.
	uncertain = append(uncertain, lost...)
	return s.append(ctx, "", kindCancelled, cancelled{Reason: s.fold.cancel.Reason, UncertainOps: uncertain})
}

// checkWallTime fails the execution once its absolute wall-time deadline
// has passed.
func (s *session) checkWallTime(ctx context.Context) error {
	if s.pastWallDeadline() {
		return s.fail(ctx, harness.CodeTimeout, "wall-time limit reached", false)
	}
	return nil
}

// requestModel admits, journals and performs one model call for the
// current turn; reissue re-sends an attempt that never committed.
func (s *session) requestModel(ctx context.Context, reissue bool) error {
	f := s.fold
	if err := s.checkWallTime(ctx); err != nil || f.terminal != nil {
		return err
	}
	// The execution's own limits hold whatever the shared tree allows.
	limits, used := f.created.Limits, s.used()
	if msg := exceededLimit(limits, used, 0); msg != "" {
		return s.fail(ctx, harness.CodeBudgetExceeded, msg, false)
	}
	maxTokens := int64(f.session.MaxResponseTokens)
	if m := limits.MaxOutputTokens; m > 0 {
		maxTokens = min(maxTokens, m-used.output)
	}
	turn, attempt := len(f.turns)+1, 1
	if reissue {
		attempt = f.attempt + 1
	}
	params, err := assemble(f, s.cfg.Model, s.cfg.ReasoningEffort, s.contract, s.kv != nil)
	if err != nil {
		return s.fail(ctx, harness.CodeContextLimit, "turn feedback exceeds limits", false)
	}
	params.MaxTokens = int(maxTokens)
	encoded, err := json.Marshal(params)
	if err != nil || len(encoded) > f.session.MaxConversationBytes {
		return s.fail(ctx, harness.CodeContextLimit, "conversation exceeds limit", false)
	}
	estimate, err := s.cfg.Accounting.EstimateCompletion(params)
	if err != nil {
		return s.fail(ctx, harness.CodeBudgetExceeded, "model request could not be estimated", false)
	}
	if msg := exceededLimit(limits, used, estimate); msg != "" {
		return s.fail(ctx, harness.CodeBudgetExceeded, msg, false)
	}
	// The reservation covers the output cap too, because the call may
	// spend it before usage is known.
	inputEstimate := estimate
	estimate, ok := addEstimate(estimate, int64(params.MaxTokens))
	if !ok {
		return s.fail(ctx, harness.CodeBudgetExceeded, "model request could not be estimated", false)
	}
	res, err := s.tree.Admit(ctx, s.id, estimate)
	if errors.Is(err, budget.ErrExceeded) {
		return s.fail(ctx, harness.CodeBudgetExceeded, "model budget exhausted", false)
	}
	if err != nil {
		return err
	}
	op := fmt.Sprintf("t%d.m%d", turn, attempt)
	requested := modelRequested{Turn: turn, Attempt: attempt, RequestHash: hashBytes(encoded), Reissue: reissue, Reservation: res.Units(), InputEstimate: inputEstimate}
	if err := s.append(ctx, op, kindModelRequested, requested); err != nil {
		res.Finish(budget.Charge{Complete: true})
		return err
	}
	committed, err := s.awaitModel(ctx, params, res)
	if err != nil || committed == nil {
		return err
	}
	// append stamps the commit from Config.Clock now that the call and its
	// accounting have finished; that time alone decides a timeout, and a
	// late response is journaled as it arrived.
	return s.append(ctx, op, kindModelCommitted, committed)
}

// awaitModel performs the model call while watching for Cancel. On Cancel
// it journals cancel_requested before cutting off the call, then waits until
// the recorded grace deadline for the call to end; a call still running then
// is abandoned
// and nil is returned, leaving its reservation charged on rebuild.
func (s *session) awaitModel(ctx context.Context, params core.CompleteParams, res *budget.Reservation) (*modelCommitted, error) {
	wallCtx, cancelWall := s.modelContext(ctx)
	defer cancelWall()
	callCtx, cancelCall := context.WithCancelCause(wallCtx)
	defer cancelCall(nil)
	type outcome struct {
		committed modelCommitted
		err       error
	}
	done := make(chan outcome, 1)
	limit := s.fold.session.MaxResponseBytes
	go func() {
		c, err := s.callModel(ctx, callCtx, params, res, limit)
		done <- outcome{c, err}
	}()
	var out outcome
	select {
	case out = <-done:
	case <-s.exec.cancelled:
		err := s.recordCancel(ctx)
		cancelCall(errCancelRequested)
		if err != nil {
			return nil, err
		}
		s.exec.ackCancel()
		grace := time.NewTimer(time.Until(s.graceDeadline()))
		defer grace.Stop()
		select {
		case out = <-done:
		case <-grace.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if out.err != nil {
		return nil, out.err
	}
	return &out.committed, nil
}

// pastWallDeadline reports whether the execution's absolute wall-time
// deadline has passed by Config.Clock.
func (s *session) pastWallDeadline() bool {
	deadline, ok := s.fold.wallDeadline()
	return ok && !s.cfg.Clock().Before(deadline)
}

// addEstimate adds a non-negative output allowance to a non-negative
// admission estimate, reporting false for a negative operand or overflow so
// malformed accounting is refused rather than masked by the allowance.
func addEstimate(estimate, allowance int64) (int64, bool) {
	if estimate < 0 || allowance < 0 || estimate > math.MaxInt64-allowance {
		return 0, false
	}
	return estimate + allowance, true
}

// modelContext bounds a model call by the execution's absolute wall-time
// deadline, measured with Config.Clock.
func (s *session) modelContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := s.fold.wallDeadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, deadline.Sub(s.cfg.Clock()))
}

// callModel streams one response of at most limit bytes on callCtx and
// settles its reservation. It returns ctx's error, writing nothing, if ctx
// ended during the call; a call that failed because Cancel cut off callCtx
// commits as failed with errorCodeCancelled, and one that reached the
// wall-time deadline with errorCodeWallTime. It runs off the owner
// goroutine, so it must not read the fold.
func (s *session) callModel(ctx, callCtx context.Context, params core.CompleteParams, res *budget.Reservation, limit int) (modelCommitted, error) {
	iter, err := s.cfg.Completer.Stream(callCtx, params)
	var resp core.CompleteResponse
	oversize := false
	if iter != nil {
		deltas, size := 0, 0
		for iter.Next() {
			deltas++
			switch v := iter.Value().(type) {
			case *core.StreamTextDelta:
				if v != nil {
					size += len(v.Text)
				}
			case *core.StreamThinkingDelta:
				if v != nil {
					size += len(v.Text)
				}
			}
			// The delta count shares the byte budget so one knob bounds
			// both payload size and stream length.
			if size > limit || deltas > limit {
				oversize = true
				break
			}
		}
		resp = iter.Response()
		if err == nil {
			err = iter.Err()
		}
	} else if err == nil {
		err = errors.New("completer returned no stream")
	}
	charge := s.cfg.Accounting.Completion(resp.Usage, err)
	if ctx.Err() != nil {
		charge.Complete = false
		res.Finish(effectiveCharge(charge, res.Units()))
		return modelCommitted{}, ctx.Err()
	}
	c := modelCommitted{Status: modelStatusOK, Content: []wireBlock{}, StopReason: resp.StopReason, Usage: resp.Usage}
	content, contentErr := fromResponse(resp)
	switch {
	case err != nil && errors.Is(context.Cause(callCtx), errCancelRequested):
		c.Status, c.ErrorCode, charge.Complete = modelStatusFailed, errorCodeCancelled, false
	case err != nil && callCtx.Err() != nil:
		c.Status, c.ErrorCode, charge.Complete = modelStatusFailed, errorCodeWallTime, false
	case err != nil:
		c.Status, c.ErrorCode, charge.Complete = modelStatusFailed, errorCodeProvider, false
	case contentErr != nil:
		c.Status, c.ErrorCode = modelStatusFailed, errorCodeInvalidResponse
	}
	if oversize || modelturn.ResponseSize(resp, limit) {
		// Oversized content is never journaled; the synthetic stop reason
		// makes classification ask for a smaller response.
		charge.Complete = false
		if c.Status == modelStatusOK {
			c.StopReason = modelturn.StopResponseSizeExceeded
		}
	} else if contentErr == nil {
		c.Content = content
	}
	c.Charge = effectiveCharge(charge, res.Units())
	res.Finish(c.Charge)
	return c, nil
}

// hashBytes renders a sha256 digest as "sha256:" + lowercase hex.
func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// effectiveCharge is the charge the ledger retains: an incomplete or
// malformed charge never falls below the reservation, because the provider
// may have billed more than it reported.
func effectiveCharge(c budget.Charge, reserved int64) budget.Charge {
	if c.Units < 0 {
		c.Units = reserved
	}
	if !c.Complete {
		c.Units = max(c.Units, reserved)
	}
	return c
}

// Stop reasons a classifiable response may carry; any other stop (refusal,
// content filter, unknown) fails the execution.
var classifiableStops = map[string]bool{
	"": true, "stop": true, "end_turn": true, "tool_use": true, "tool_calls": true,
	"length": true, "max_tokens": true, modelturn.StopResponseSizeExceeded: true,
}

// classify decides the committed response's turn. It is a pure function of
// the journaled response and the recorded limits, so resume decides as the
// live path did.
func (s *session) classify(ctx context.Context) error {
	f := s.fold
	l := turnLimits(f.created.Limits, f.session.SessionLimits)
	r := f.committed.ToResponse()
	if modelturn.ValidateResponseIDs(r, l) != nil {
		return s.fail(ctx, harness.CodeModelProviderFailed, "model response has unusable tool-call IDs", false)
	}
	if !classifiableStops[r.StopReason] {
		return s.fail(ctx, harness.CodeModelProviderFailed, "model stopped without a usable response", false)
	}
	feedback, code, valid := classifyResponse(r, f.session.SessionLimits)
	if valid {
		return s.startCode(ctx, code)
	}
	if err := modelturn.NextTurnError(true, f.turn, f.corrections, l); err != nil {
		if errors.Is(err, modelturn.ErrTurnsExceeded) {
			return s.fail(ctx, harness.CodeTurnsExceeded, "turn limit reached", false)
		}
		return s.fail(ctx, harness.CodeCorrectionsExceeded, "correction limit reached", false)
	}
	if modelturn.NormalizedFeedback(r, feedback, false, true, l) == nil {
		return s.fail(ctx, harness.CodeContextLimit, "correction feedback exceeds limits", false)
	}
	return s.append(ctx, fmt.Sprintf("t%d", f.turn), kindTurnCommitted, turnCommitted{Kind: turnCorrection, Feedback: feedback, IsError: true})
}

// classifyResponse returns the correction feedback for an invalid response,
// or the script source of a valid single codemode call. Prose never
// completes.
func classifyResponse(r core.CompleteResponse, s SessionLimits) (feedback, code string, valid bool) {
	if r.StopReason == modelturn.StopResponseSizeExceeded || modelturn.ResponseSize(r, s.MaxResponseBytes) {
		return feedbackResponseSize, "", false
	}
	if r.StopReason == "length" || r.StopReason == "max_tokens" {
		return feedbackTruncated, "", false
	}
	var calls []*core.ToolCallBlock
	for _, b := range r.Content {
		if c, ok := b.(*core.ToolCallBlock); ok {
			calls = append(calls, c)
		}
	}
	switch {
	case len(calls) == 0:
		return feedbackNoCall, "", false
	case len(calls) > 1:
		return feedbackCallCount, "", false
	case calls[0].Name != codemodeToolName:
		return feedbackWrongTool, "", false
	}
	code, ok := modelturn.ProtocolCode(calls[0].Input)
	switch {
	case !ok:
		return feedbackInvalidInput, "", false
	case !modelturn.AssistantCallsFit([]core.ContentBlock{calls[0]}, s.MaxResponseBytes):
		return feedbackResponseSize, "", false
	case len(code) > s.MaxSourceBytes:
		return feedbackSourceSize, "", false
	}
	return "", code, true
}

// fail appends the terminal agent.failed event.
func (s *session) fail(ctx context.Context, code harness.ErrorCode, msg string, retryable bool) error {
	return s.append(ctx, "", kindFailed, failed{Code: code, Message: msg, Retryable: retryable})
}

// append writes one event at the fold's head, folds the stored record and
// publishes the new status.
func (s *session) append(ctx context.Context, op, kind string, payload any) error {
	return s.appendAt(ctx, op, kind, payload, s.cfg.Clock())
}

// appendAt is append with the event stamped at, for payloads that carry
// their own timestamp.
func (s *session) appendAt(ctx context.Context, op, kind string, payload any, at time.Time) error {
	if err := appendEventAt(ctx, s.cfg, s.id, s.fold, op, kind, payload, at); err != nil {
		return err
	}
	s.exec.setStatus(s.fold.status(s.id))
	return nil
}

// appendEvent writes one event to id's session stream at f's head, stamped
// by cfg.Clock, and folds the stored record into f. A concurrent writer
// makes it fail with journal.ErrConflict.
func appendEvent(ctx context.Context, cfg *Config, id string, f *fold, op, kind string, payload any) error {
	return appendEventAt(ctx, cfg, id, f, op, kind, payload, cfg.Clock())
}

// appendEventAt is appendEvent with the event stamped at.
func appendEventAt(ctx context.Context, cfg *Config, id string, f *fold, op, kind string, payload any, at time.Time) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ev := journal.Event{Kind: kind, OperationID: op, At: at, Payload: data}
	rec, err := cfg.Journal.Append(ctx, sessionStream(id), f.head, []journal.Event{ev})
	if err != nil {
		return err
	}
	return f.apply(rec)
}
