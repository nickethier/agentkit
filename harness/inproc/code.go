package inproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/harness"
	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/internal/modelturn"
	"github.com/nickethier/agentkit/journal"
)

// outputSchemaLimits bounds compiling a request's output schema and
// validating completions against it. They are fixed so an execution's
// schema compiles the same on every resume.
var outputSchemaLimits = codeexec.SchemaLimits{
	MaxSchemaBytes:      64 << 10,
	MaxSchemaDepth:      32,
	MaxSchemaNodes:      4096,
	MaxValidationIssues: 16,
	Value:               codeexec.DefaultValueLimits,
}

// compileOutputSchema compiles a request's output schema; nil without one.
func compileOutputSchema(ctx context.Context, schema json.RawMessage) (*codeexec.OutputSchema, error) {
	if len(schema) == 0 || string(schema) == "null" {
		return nil, nil
	}
	return codeexec.CompileOutputSchema(ctx, schema, outputSchemaLimits)
}

// scriptEnv is what every script of an execution runs against: the granted
// tools, classify when a Decider is configured, and the output schema.
type scriptEnv struct {
	bindings []codeexec.Binding
	// catalog is the granted catalog view behind discovery; nil without a
	// configured catalog.
	catalog *catalog.Catalog
	output  *codeexec.OutputSchema
}

// newScriptEnv binds the tools the request grants. A script can call only
// these bindings, which is where the ToolGrant is enforced.
func (s *session) newScriptEnv(ctx context.Context) (scriptEnv, error) {
	var env scriptEnv
	var tools []core.Tool
	if s.cfg.Catalog != nil {
		env.catalog = grantedView(s.cfg.Catalog, s.fold.request.Tools)
		tools = env.catalog.Tools()
	}
	bindings, err := codeexec.ToolBindings(tools)
	if err != nil {
		return scriptEnv{}, err
	}
	if s.cfg.Decider != nil {
		bindings = append(bindings, s.classifyBinding())
	}
	if s.agentsOptions() != nil {
		bindings = append(bindings, s.agentBindings()...)
	}
	env.bindings = bindings
	if env.output, err = compileOutputSchema(ctx, s.fold.request.Output.Schema); err != nil {
		return scriptEnv{}, err
	}
	return env, nil
}

// classifyBinding exposes Config.Decider as classify(). Each call is
// admitted against the execution's own limits (see admitLocal), then
// against its budget tree, with the decision estimate, and charged the
// usage the Decider reports, on failure as well as success.
func (s *session) classifyBinding() codeexec.Binding {
	acct, tree, id := s.cfg.Accounting, s.tree, s.id
	b := codeexec.ClassifyBinding(s.cfg.Decider, func(ctx context.Context, in core.DecisionInput) (codeexec.Admission, error) {
		estimate, err := acct.EstimateDecision(in)
		if err != nil || estimate < 0 {
			return codeexec.Admission{}, budget.ErrExceeded
		}
		op := codeexec.OperationID(ctx)
		if err := s.limits.admit(op, estimate); err != nil {
			return codeexec.Admission{}, err
		}
		res, err := tree.Admit(ctx, id, estimate)
		if err != nil {
			s.limits.refuse(op)
			return codeexec.Admission{}, err
		}
		return codeexec.Admission{Reservation: res.Units(), Finish: func(c budget.Charge) {
			res.Finish(c)
			s.limits.finish(op)
		}}, nil
	})
	decide := b.Call
	b.Call = func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
		// Every return is charged: a failed call is incomplete, so it keeps
		// at least its reservation, and more when the Decider reported more.
		out, err := decide(ctx, args)
		s.limits.report(codeexec.OperationID(ctx), out.Usage, err)
		charge := acct.Decision(out.Usage, err)
		if err != nil {
			charge.Complete = false
		}
		out.Charge = &charge
		return out, err
	}
	return b
}

// startCode journals the turn's script manifest; the next step runs it.
// The manifest's clock start is the event's own timestamp, and its
// deadline is in Config.Clock time. The script reads the KV at its head
// now; a failure to read the head leaves the execution resumable.
func (s *session) startCode(ctx context.Context, code string) error {
	id := fmt.Sprintf("%s/t%d", s.id, s.fold.turn)
	st := codeexec.ManifestState{KV: s.kv != nil, Blobs: s.blobs != nil}
	if s.kv != nil {
		rev, err := s.kv.Head(ctx)
		if err != nil {
			return &codeexec.StateError{Op: "head", Err: err}
		}
		st.Revision = rev
	}
	at := s.cfg.Clock()
	m := codeexec.NewManifest(id, code, s.env.bindings, s.env.catalog, st, s.cfg.Seed(), at, s.codeDeadline(at), toCodeexecLimits(s.cfg.Runtime))
	return s.appendAt(ctx, id, kindCodeStarted, codeStarted{Manifest: m}, at)
}

// runCode runs the journaled script on the turn's code stream and commits
// its outcome. A stream that already holds records is resumed by codemode:
// a closed one returns its recorded outcome and an open one is replayed,
// with ops interrupted at its end recovered. A Cancel delivered while it
// runs is journaled, then passed to the runtime, which lets started calls
// run until the recorded grace deadline; the execution then ends CANCELLED
// whatever the script did. A Cancel that stops a replay leaves the stream
// open, and finishCancel closes it.
func (s *session) runCode(ctx context.Context) error {
	f := s.fold
	cancel := make(chan codeexec.CancelRequest, 1)
	m := f.code.Manifest
	m.Deadline = s.scriptDeadline()
	sc := codeexec.Script{
		Manifest: m,
		Mode:     codeexec.AgentMode,
		Bindings: s.env.bindings,
		Catalog:  s.env.catalog,
		Output:   s.env.output,
		KV:       s.kv,
		Blobs:    s.blobs,
		Cancel:   cancel,
		Journal:  markedJournal{s.cfg.Journal},
		Stream:   codeStream(f.code.CodeExecutionID),
		Clock:    s.cfg.Clock,
	}
	type outcome struct {
		result codeexec.Result
		err    error
	}
	s.limits.reset(s.used())
	spawned, err := spawnedChildren(ctx, s.cfg, f.code.CodeExecutionID)
	if err != nil {
		return err
	}
	s.kids.reset(spawned)
	// A resumed script's children keep running while it replays, instead
	// of waiting until the script reaches their result().
	if err := s.reattachChildren(ctx, spawned); err != nil {
		return err
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	s.abortMu.Lock()
	s.abortRun, s.abortCause = stop, nil
	s.abortMu.Unlock()
	defer func() {
		s.abortMu.Lock()
		s.abortRun = nil
		s.abortMu.Unlock()
	}()
	done := make(chan outcome, 1)
	go func() {
		r, err := codeexec.Execute(runCtx, sc)
		done <- outcome{r, err}
	}()
	var out outcome
	select {
	case out = <-done:
	case <-s.exec.cancelled:
		if err := s.recordCancel(ctx); err != nil {
			// The cancel is not durable, so the script must not record
			// one either: stop it as a crash would.
			stop()
			<-done
			return err
		}
		cancel <- codeexec.CancelRequest{GraceDeadline: s.graceDeadline()}
		s.exec.ackCancel()
		out = <-done
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.abortMu.Lock()
	cause := s.abortCause
	s.abortMu.Unlock()
	if cause != nil {
		// A host failure stopped the script before anything about it was
		// journaled; the execution stays resumable.
		return cause
	}
	// The script's admissions and usage are now in its code stream, which
	// later admissions count from, as a resume would.
	_, scripts, err := scriptLedger(ctx, s.cfg, f)
	if err != nil {
		return err
	}
	s.scripts = scripts
	if f.cancel != nil {
		// The code stream says how the script ended; finishCancel closes it
		// if the runtime could not.
		return s.finishCancel(ctx)
	}
	if out.err != nil && resumable(out.err) {
		return out.err
	}
	// Children do not outlive their script. The turn's verdict is fixed by
	// the closed code stream, so reaping cannot change it.
	lost, err := reapChildren(ctx, s.h, f.code.CodeExecutionID, reapScriptEnded)
	if err != nil {
		return err
	}
	if len(lost) > 0 || (out.err == nil && lostChildObserved(out.result.Ops)) {
		return s.fail(ctx, harness.CodeNeedsReconciliation, "a subagent's outcome was lost", false)
	}
	var replay *codeexec.ReplayError
	switch {
	case out.err == nil:
		return s.commitCode(ctx, out.result)
	case errors.As(out.err, &replay) && replay.Code == codeexec.ReplayIncompatible:
		// The turn's ops stay in the journal; the next script runs on the
		// current tools.
		return s.commitTurn(ctx, turnScriptError, feedbackReplayIncompatible, true, nil)
	case errors.As(out.err, &replay):
		return s.fail(ctx, harness.CodeReplayDiverged, "the script's journaled history cannot be replayed", false)
	case resumable(out.err):
		// Infrastructure failed, not the script: nothing is decided, so the
		// execution stays resumable.
		return out.err
	default:
		// A deterministic host fault, such as pinned limits the runtime
		// rejects, would fail every resume the same way.
		return s.fail(ctx, harness.CodeInternal, "the script could not be run by this host", false)
	}
}

// resumable reports whether a script run failed for a reason a later
// resume can outlive: its context ended, or the journal or a state store
// failed.
func resumable(err error) bool {
	var je *journalError
	var se *codeexec.StateError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &je) || errors.As(err, &se)
}

// journalError marks an error returned by the journal, so a script run
// failing through it can be told from a host fault.
type journalError struct{ err error }

func (e *journalError) Error() string { return e.err.Error() }
func (e *journalError) Unwrap() error { return e.err }

// markedJournal wraps every error of the journal it carries in
// *journalError.
type markedJournal struct{ journal.Journal }

func (j markedJournal) Append(ctx context.Context, stream string, expected uint64, events []journal.Event) (journal.Record, error) {
	r, err := j.Journal.Append(ctx, stream, expected, events)
	if err != nil {
		err = &journalError{err}
	}
	return r, err
}

func (j markedJournal) Range(ctx context.Context, stream string, after uint64, limit int) ([]journal.Record, error) {
	r, err := j.Journal.Range(ctx, stream, after, limit)
	if err != nil {
		err = &journalError{err}
	}
	return r, err
}

// opRef identifies a script op by its host operation ID.
func opRef(codeExecutionID string, o codeexec.OpSummary) harness.OpRef {
	return harness.OpRef{ID: fmt.Sprintf("%s#%d", codeExecutionID, o.Ordinal), Kind: o.Kind, Target: o.Target, ArgsHash: o.ArgsHash}
}

// codeDeadline is the earlier of the script-duration deadline of a script
// started at start and the wall-time deadline, both in Config.Clock time.
// Zero means none.
func (s *session) codeDeadline(start time.Time) time.Time {
	f := s.fold
	var deadline time.Time
	if d := f.created.Limits.MaxScriptDuration; d > 0 {
		deadline = start.Add(d)
	}
	if wall, ok := f.wallDeadline(); ok && (deadline.IsZero() || wall.Before(deadline)) {
		deadline = wall
	}
	return deadline
}

// scriptDeadline converts the journaled manifest deadline, in Config.Clock
// time, to the real-time deadline the runtime enforces. Zero means none.
func (s *session) scriptDeadline() time.Time {
	deadline := s.fold.code.Deadline
	if deadline.IsZero() {
		return deadline
	}
	return time.Now().Add(deadline.Sub(s.cfg.Clock()))
}

// commitCode decides the turn from how the script ended (§6.1): a valid
// completion ends the execution; anything else becomes the turn's feedback.
func (s *session) commitCode(ctx context.Context, r codeexec.Result) error {
	f := s.fold
	kind := turnObservation
	var issues []codeexec.ValidationIssue
	switch {
	case !r.OK:
		kind = turnScriptError
	case r.Completion != nil:
		v := codeexec.ValidationResult{Valid: true}
		if s.env.output != nil {
			v = s.env.output.Validate(ctx, r.Completion)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if v.Valid {
			return s.complete(ctx, r.Completion)
		}
		kind, issues = turnValidation, v.Issues
	}
	isError := kind != turnObservation
	l := f.created.Limits
	turnsLeft, correctionsLeft := "unlimited", "unlimited"
	if l.MaxTurns > 0 {
		turnsLeft = fmt.Sprint(max(l.MaxTurns-f.turn, 0))
	}
	if l.MaxCorrections > 0 {
		used := f.corrections
		if isError {
			used++
		}
		correctionsLeft = fmt.Sprint(max(l.MaxCorrections-used, 0))
	}
	feedback := observation(kind, r, issues, turnsLeft, correctionsLeft)
	if limit := f.session.MaxObservationBytes; len(feedback) > limit {
		kind, isError = turnCorrection, true
		feedback = fmt.Sprintf(feedbackObservationSize, len(feedback), limit)
	}
	return s.commitTurn(ctx, kind, feedback, isError, decisionUsage(r.Ops))
}

// commitTurn journals an executed turn's feedback, or ends the execution
// when the turn exhausts its limits or the feedback cannot fit.
func (s *session) commitTurn(ctx context.Context, kind, feedback string, isError bool, usage *core.DecisionUsage) error {
	f := s.fold
	tl := turnLimits(f.created.Limits, f.session.SessionLimits)
	if err := modelturn.NextTurnError(isError, f.turn, f.corrections, tl); err != nil {
		switch {
		case errors.Is(err, modelturn.ErrTurnsExceeded):
			return s.fail(ctx, harness.CodeTurnsExceeded, "turn limit reached", false)
		case kind == turnValidation:
			return s.fail(ctx, harness.CodeOutputValidation, "output never satisfied the schema", false)
		default:
			return s.fail(ctx, harness.CodeCorrectionsExceeded, "correction limit reached", false)
		}
	}
	if modelturn.NormalizedFeedback(f.committed.ToResponse(), feedback, true, isError, tl) == nil {
		return s.fail(ctx, harness.CodeContextLimit, "turn feedback exceeds limits", false)
	}
	return s.append(ctx, fmt.Sprintf("t%d", f.turn), kindTurnCommitted, turnCommitted{
		Kind:          kind,
		Feedback:      feedback,
		IsError:       isError,
		Executed:      true,
		DecisionUsage: usage,
	})
}

// complete ends the execution with output.
func (s *session) complete(ctx context.Context, output json.RawMessage) error {
	f := s.fold
	return s.append(ctx, "", kindCompleted, completed{Output: output, Metadata: harness.Metadata{
		ExecutionID:        s.id,
		ParentExecutionID:  f.request.ParentExecutionID,
		StartedAt:          f.createdAt,
		CompletedAt:        s.cfg.Clock(),
		Turns:              f.turn,
		Usage:              f.usage,
		ReissuedModelCalls: f.reissued,
	}})
}

// decisionUsage totals the classify usage a script's ops reported; nil if
// none did.
func decisionUsage(ops []codeexec.OpSummary) *core.DecisionUsage {
	var total *core.DecisionUsage
	for _, o := range ops {
		if o.Usage == nil {
			continue
		}
		if total == nil {
			total = &core.DecisionUsage{}
		}
		total.InputTokens += o.Usage.InputTokens
		total.OutputTokens += o.Usage.OutputTokens
	}
	return total
}

// spawnedChildren returns the IDs of the children the spawn ops of a code
// stream may have created.
func spawnedChildren(ctx context.Context, cfg *Config, codeExecutionID string) ([]string, error) {
	c, err := readCodeStream(ctx, cfg, codeExecutionID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(c.spawns))
	for i, n := range c.spawns {
		ids[i] = harness.ChildExecutionID(fmt.Sprintf("%s#%d", codeExecutionID, n))
	}
	return ids, nil
}

// codeStream is the journal stream of a code execution's script ops.
func codeStream(codeExecutionID string) string { return codeExecutionID + "/code" }

// restoreLedger sets execution id's figures in tree to those rebuilt from
// its journal (§3.5): every admitted model attempt and every admitted
// script op attempt, each charged its recorded charge or, without one, its
// reservation. Restore sets rather than adds, so restoring again in the
// same process never double counts. It reads code streams only, never
// running a script, and returns what the scripts used of the execution's
// own limits.
func restoreLedger(ctx context.Context, cfg *Config, tree *budget.Tree, id string, f *fold) (limitUsage, error) {
	charged, scripts, err := scriptLedger(ctx, cfg, f)
	if err != nil {
		return limitUsage{}, err
	}
	tree.Restore(id, saturatingAdd(f.charged(), charged), int(saturatingAdd(f.usage.ModelCalls, scripts.calls)))
	return scripts, nil
}

// scriptLedger folds every turn's code stream: the units its admitted op
// attempts are charged, and what they used of the execution's own limits.
func scriptLedger(ctx context.Context, cfg *Config, f *fold) (int64, limitUsage, error) {
	var charged int64
	var used limitUsage
	for _, codeID := range f.codeIDs {
		c, err := readCodeStream(ctx, cfg, codeID)
		if err != nil {
			return 0, limitUsage{}, err
		}
		charged = saturatingAdd(charged, c.charged())
		used = used.add(c.limitUsage())
	}
	return charged, used, nil
}

// codeStreamFold is what the harness reads from a code stream without
// running its script: the admission facts for the usage rebuild, the ops
// started and not yet resolved, and how the stream was closed.
type codeStreamFold struct {
	head uint64
	// used counts admitted op attempts, the output settled ops reported,
	// and the input of attempts already resolved or superseded (see
	// limitUsage).
	used limitUsage
	// attempts holds each op's latest admitted attempt; done holds the
	// units of attempts already superseded or charged.
	attempts map[int]*admittedAttempt
	done     int64
	// open holds ops started with no settled or abandoned event yet.
	open map[int]codeexec.OpStarted
	// spawns holds the ordinal of every agent.spawn op started, in order;
	// spawned marks those that delivered a child ID.
	spawns    []int
	spawned   map[int]bool
	spawnOps  map[int]codeexec.OpStarted
	completed bool
	cancelled *codeexec.CodeCancelled
}

// admittedAttempt is one admitted op attempt and its charge, once known.
// counted reports that its input is already in used.
type admittedAttempt struct {
	reservation int64
	charge      *int64
	counted     bool
}

// units is the attempt's charge, or its reservation if it has none: the
// call may have been billed.
func (a *admittedAttempt) units() int64 {
	if a.charge != nil {
		return *a.charge
	}
	return a.reservation
}

// readCodeStream folds a code stream; an empty stream folds to nothing.
func readCodeStream(ctx context.Context, cfg *Config, codeExecutionID string) (*codeStreamFold, error) {
	records, err := cfg.Journal.Range(ctx, codeStream(codeExecutionID), 0, 0)
	if err != nil {
		return nil, err
	}
	c := &codeStreamFold{attempts: map[int]*admittedAttempt{}, open: map[int]codeexec.OpStarted{}, spawned: map[int]bool{}, spawnOps: map[int]codeexec.OpStarted{}}
	for _, r := range records {
		for _, e := range r.Events {
			if err := c.apply(e); err != nil {
				return nil, fmt.Errorf("%w: %s: %s: %w", journal.ErrCorrupt, codeStream(codeExecutionID), e.Kind, err)
			}
		}
		c.head = r.Seq
	}
	return c, nil
}

func (c *codeStreamFold) apply(e journal.Event) error {
	switch e.Kind {
	case codeexec.KindOpStarted:
		var p codeexec.OpStarted
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		c.open[p.Ordinal] = p
		if p.Kind == codeexec.KindAgentSpawn && !slices.Contains(c.spawns, p.Ordinal) {
			c.spawns = append(c.spawns, p.Ordinal)
			c.spawnOps[p.Ordinal] = p
		}
		if prev := c.attempts[p.Ordinal]; prev != nil {
			// A retry supersedes an attempt that recovery left uncharged.
			c.done = saturatingAdd(c.done, prev.units())
			c.countInput(prev, prev.reservation)
			delete(c.attempts, p.Ordinal)
		}
		if p.Reservation != nil {
			c.used.calls = saturatingAdd(c.used.calls, 1)
			c.attempts[p.Ordinal] = &admittedAttempt{reservation: *p.Reservation}
		}
	case codeexec.KindOpSettled:
		var p codeexec.OpSettled
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		c.charge(p.Ordinal, p.Charge)
		input := reportedInput(p.Usage)
		if a := c.attempts[p.Ordinal]; a != nil {
			c.countInput(a, attemptInput(input, a.reservation, p.OK && p.Usage != nil))
		} else {
			c.used.input = saturatingAdd(c.used.input, input)
		}
		c.used.output = saturatingAdd(c.used.output, reportedOutput(p.Usage))
		if p.OK && c.open[p.Ordinal].Kind == codeexec.KindAgentSpawn {
			c.spawned[p.Ordinal] = true
		}
		delete(c.open, p.Ordinal)
	case codeexec.KindOpAbandoned:
		var p codeexec.OpAbandoned
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		c.charge(p.Ordinal, p.Charge)
		if a := c.attempts[p.Ordinal]; a != nil && p.Reason == codeexec.AbandonNotLaunched {
			// Its binding never ran.
			c.countInput(a, 0)
		}
		delete(c.open, p.Ordinal)
	case codeexec.KindCodeCancelled:
		var p codeexec.CodeCancelled
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		for _, ch := range p.Charges {
			c.charge(ch.Ordinal, &ch.Charge)
		}
		c.cancelled = &p
	case codeexec.KindCodeCompleted:
		c.completed = true
	case codeexec.KindOpDenied, codeexec.KindRecovery:
	default:
		return errors.New("unknown code stream event kind")
	}
	return nil
}

// countInput adds input to used for attempt a unless its input is counted.
func (c *codeStreamFold) countInput(a *admittedAttempt, input int64) {
	if !a.counted {
		a.counted = true
		c.used.input = saturatingAdd(c.used.input, input)
	}
}

// limitUsage is what the stream used of the execution's own limits: every
// admitted attempt, the output settled ops reported, and each attempt's
// input. An attempt that settled counts attemptInput; one abandoned before
// launch counts none; any other, abandoned while running, cancelled,
// superseded or still open, counts its reservation, which for classify is
// its input estimate, since it may have run.
func (c *codeStreamFold) limitUsage() limitUsage {
	u := c.used
	for _, a := range c.attempts {
		if !a.counted {
			u.input = saturatingAdd(u.input, a.reservation)
		}
	}
	return u
}

// charge records the charge of an op's current attempt, if it was admitted.
func (c *codeStreamFold) charge(ordinal int, units *int64) {
	if a := c.attempts[ordinal]; a != nil && units != nil && a.charge == nil {
		v := *units
		a.charge = &v
	}
}

// charged totals every admitted attempt's charge, saturating.
func (c *codeStreamFold) charged() int64 {
	total := c.done
	for _, a := range c.attempts {
		total = saturatingAdd(total, a.units())
	}
	return total
}

// closeCodeStream finishes the current turn's code stream after a cancel
// without running its script (§6.4) and returns the calls whose outcome is
// unknown. A stream closed by code.completed reports none, and one closed
// by code.cancelled its unsettled ops. On an open stream every started op
// without a settled or abandoned event is unsettled, including ops never
// launched, and code.cancelled records them with each admitted one's
// reservation as its charge. Without a running turn there is nothing to
// close.
func closeCodeStream(ctx context.Context, cfg *Config, f *fold) ([]harness.OpRef, error) {
	uncertain := []harness.OpRef{}
	if f.phase != phaseCode {
		return uncertain, nil
	}
	id := f.code.CodeExecutionID
	c, err := readCodeStream(ctx, cfg, id)
	if err != nil {
		return nil, err
	}
	if c.completed {
		return uncertain, nil
	}
	cancelled := c.cancelled
	if cancelled == nil {
		cancelled = &codeexec.CodeCancelled{Unsettled: []codeexec.OpReport{}, Charges: []codeexec.OpCharge{}}
		for _, ordinal := range slices.Sorted(maps.Keys(c.open)) {
			o := c.open[ordinal]
			cancelled.Unsettled = append(cancelled.Unsettled, codeexec.OpReport{Ordinal: o.Ordinal, Kind: o.Kind, Target: o.Target, ArgsHash: o.ArgsHash, Status: opStatusUnknown})
			if a := c.attempts[ordinal]; a != nil {
				cancelled.Charges = append(cancelled.Charges, codeexec.OpCharge{Ordinal: ordinal, Charge: a.reservation})
			}
		}
		payload, err := json.Marshal(cancelled)
		if err != nil {
			return nil, err
		}
		ev := journal.Event{Kind: codeexec.KindCodeCancelled, At: cfg.Clock(), Payload: payload}
		if _, err := cfg.Journal.Append(ctx, codeStream(id), c.head, []journal.Event{ev}); err != nil {
			return nil, err
		}
	}
	for _, u := range cancelled.Unsettled {
		uncertain = append(uncertain, opRef(id, codeexec.OpSummary(u)))
	}
	return uncertain, nil
}

// opStatusUnknown is the OpSummary status of an op whose outcome is
// unknown, as codemode reports unsettled ops.
const opStatusUnknown = "unknown"

// saturatingAdd adds non-negative units, clamping at the maximum; a negative
// operand fails closed to the maximum.
func saturatingAdd(a, b int64) int64 {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
