package codeexec

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"modernc.org/quickjs"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/journal"
)

// CancelRequest asks a running AgentMode script to stop. Calls still running
// at GraceDeadline are reported as unsettled.
type CancelRequest struct{ GraceDeadline time.Time }

// CancelledError is the error Execute returns for a cancelled AgentMode
// script. Unsettled lists the calls that were running and had not returned
// by the grace deadline; their effects are unknown.
type CancelledError struct{ Unsettled []OpSummary }

// Error reports the cancellation and the calls left unsettled.
func (e *CancelledError) Error() string {
	if len(e.Unsettled) == 0 {
		return "codemode: script cancelled"
	}
	parts := make([]string, len(e.Unsettled))
	for i, o := range e.Unsettled {
		parts[i] = o.Target + " (#" + strconv.Itoa(o.Ordinal) + ")"
	}
	return "codemode: script cancelled with calls unsettled: " + strings.Join(parts, ", ")
}

// codeCompletionAlreadyRequested is the e.code of a second agent.complete
// and of async host calls made after the first.
const codeCompletionAlreadyRequested = "COMPLETION_ALREADY_REQUESTED"

// completionRequestedMessage is the message of host calls rejected after
// agent.complete.
const completionRequestedMessage = "agent.complete was already called"

// agentSource is the AgentMode prelude; see agentmode.js.
//
//go:embed agentmode.js
var agentSource string

// determinismSource is the AgentMode determinism prelude; see
// determinism.js.
//
//go:embed determinism.js
var determinismSource string

// agentReturn is the AgentMode return handler the script wrapper calls.
const agentReturn = "__agentReturn"

// phase is where an AgentMode run is in its lifecycle.
type phase uint8

const (
	// phaseRunning: the script is running; ops are admitted, launched and
	// delivered.
	phaseRunning phase = iota
	// phaseTerminal: the script has settled; nothing is admitted, launched or
	// delivered, and effectful ops still running are waited on.
	phaseTerminal
	// phaseCancelling: a CancelRequest arrived; launched ops are cancelled
	// and waited on until the grace deadline.
	phaseCancelling
)

// latchedOp is an op the script was still waiting on when it ended: queued,
// or started and not yet delivered.
type latchedOp struct {
	ordinal   int
	path      string
	effectful bool
}

// agentPrelude returns the source that installs the agent.* intrinsics over
// a transport codec bounded by the script's value limits.
func (s *scriptState) agentPrelude() (string, error) {
	limits, err := json.Marshal(s.limits.Value)
	if err != nil {
		return "", fmt.Errorf("encode value limits: %w", err)
	}
	return "(" + agentSource + ")(" + transportSource + "," + string(limits) + ");", nil
}

// determinismPrelude returns the source that pins Date to the virtual clock
// and UTC, seeds Math.random from seed, and removes WeakRef and
// FinalizationRegistry. The seed is passed as four little-endian uint32
// words, sfc32's state.
func determinismPrelude(seed [16]byte) string {
	words := make([]string, 4)
	for i := range words {
		words[i] = strconv.FormatUint(uint64(binary.LittleEndian.Uint32(seed[4*i:])), 10)
	}
	return "(" + determinismSource + ")([" + strings.Join(words, ",") + "]);"
}

// virtualNow is the virtual clock reading Date sees, in Unix milliseconds.
func (s *scriptState) virtualNow() float64 {
	return float64(s.now.UnixMilli())
}

// advanceClock moves the virtual clock to at, never backwards.
func (s *scriptState) advanceClock(at time.Time) {
	if at.After(s.now) {
		s.now = at
	}
}

// completed reports whether agent.complete has recorded an intent.
func (s *scriptState) completed() bool { return s.completion != nil }

// complete records encoded as the completion intent. It reports false when
// an intent already exists or the script has settled.
func (s *scriptState) complete(encoded string) bool {
	if s.completion != nil || s.settled {
		return false
	}
	s.completion = json.RawMessage(encoded)
	return true
}

// recordReturn records the script's encoded return value, unless the
// script already settled, and settles it successfully.
func (s *scriptState) recordReturn(encoded string, defined bool) {
	if s.settled {
		return
	}
	if defined {
		s.returned = json.RawMessage(encoded)
	}
	s.settle(true, "")
}

// validate checks an encoded value against the output schema and returns
// the ValidationResult as JSON. Without a schema every value is valid.
func (s *scriptState) validate(encoded string) string {
	r := ValidationResult{Valid: true}
	if s.schema != nil {
		r = s.schema.Validate(s.ctx, json.RawMessage(encoded))
	}
	if r.Issues == nil {
		r.Issues = []ValidationIssue{}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return `{"valid":false,"issues":[]}`
	}
	return string(b)
}

// outputSchema returns the output schema's canonical JSON, or "" without one.
func (s *scriptState) outputSchema() string {
	if s.schema == nil {
		return ""
	}
	return string(s.schema.Schema())
}

// runAgent is the AgentMode state machine. evalErr is the outcome of
// evaluating the script wrapper. Each iteration builds the next code stream
// record for the current phase, commits it, applies its bookkeeping and,
// while RUNNING, delivers its outcomes and launches its starts; see
// runningStep, terminalStep and cancellingStep. Every state change is
// committed before it is observable: a start before its binding is
// invoked, an outcome before the script sees it, and the script's end
// before Execute returns it. records, the code stream already written, is
// replayed first (see replay) without the script deadline, and the run
// continues live from its end under it (see goLive), after recovering the
// ops interrupted there (see recoverFrontier).
// When it returns an error (a cancellation, the parent context ending, a
// journal failure or a divergent stream), the runResult still reports the
// console output and every op's summary.
func (s *scriptState) runAgent(evalErr error, records []journal.Record) (runResult, error) {
	if evalErr != nil {
		s.failOrCancel(evalErr)
	} else if err := s.drain(s.ctx); err != nil {
		s.failOrCancel(err)
	}
	s.terminalTransition()
	if len(records) > 0 {
		if s.cancelReq != nil {
			// A CancelRequest interrupted the replayed first evaluation.
			return s.interrupted(), ErrReplayCancelled
		}
		res, done, err := s.replay(records)
		if err == nil && s.cancelReq != nil {
			err = ErrReplayCancelled
		}
		if err != nil {
			return s.interrupted(), err
		}
		if done {
			return res, nil
		}
		s.goLive()
		res, done, err = s.recoverFrontier()
		if err != nil {
			return s.interrupted(), err
		}
		if done {
			return res, nil
		}
	}
	for {
		if err := s.parent.Err(); err != nil {
			return s.interruptedBy(err)
		}
		var (
			done bool
			res  runResult
			err  error
		)
		switch s.phase {
		case phaseRunning:
			err = s.runningStep()
		case phaseTerminal:
			res, done, err = s.terminalStep()
		case phaseCancelling:
			done, err = s.cancellingStep()
			res = s.interrupted()
		}
		if err != nil {
			return s.interrupted(), err
		}
		if done {
			return res, nil
		}
	}
}

// runningStep builds and applies one RUNNING record: the dequeue events of
// every eligible queued op in ordinal order, then the settlements that
// arrived for ops already launched, in arrival order. With nothing to record
// it waits for a settlement, a CancelRequest or ctx instead. A script
// deadline that has passed ends the script at the boundary instead of a
// dequeue. After the commit a waiting CancelRequest wins: nothing in the
// record is delivered or launched. Otherwise the record's outcomes are
// delivered in record order, each followed by a drain and the terminal
// transition, and if the script is still running the record's starts are
// launched (see launchStarts).
func (s *scriptState) runningStep() error {
	if s.takeCancel() {
		s.enterCancelling()
		return nil
	}
	if s.deadlinePassed() {
		s.timeOut()
		return nil
	}
	entries, starts := s.dequeue()
	entries = s.appendSettled(entries)
	if len(entries) == 0 {
		switch {
		case s.cancelReq != nil:
			s.enterCancelling()
		case len(s.ops) == 0:
			s.fail(errNeverSettles)
			s.terminalTransition()
		default:
			s.wait()
		}
		return nil
	}
	if err := s.commit(entries); err != nil {
		return err
	}
	if s.takeCancel() {
		s.enterCancelling()
		return nil
	}
	s.deliverRecord(entries)
	s.launchStarts(starts)
	return nil
}

// launchStarts invokes the bindings of a committed record's starts while
// the script runs, each under a context the script deadline ends. A
// deadline that passed while the record was built ends the script at this
// boundary instead, so no binding is invoked after it.
func (s *scriptState) launchStarts(starts []*op) {
	if s.deadlinePassed() {
		s.timeOut()
	}
	if s.phase != phaseRunning {
		return
	}
	for _, o := range starts {
		o.launched = true
		ctx := o.ctx
		if !s.deadline.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, s.deadline)
			release := o.cancel
			o.cancel = func() {
				cancel()
				release()
			}
		}
		go s.launch(ctx, o.summary.Ordinal, o.binding, o.args)
	}
}

// deadlinePassed reports whether the live run's script deadline has passed
// while its caller's context has not ended. Replay runs without the
// deadline, so it never reports true there.
func (s *scriptState) deadlinePassed() bool {
	return s.parent.Err() == nil && s.ctx.Err() != nil
}

// timeOut ends a running script as a deadline expiry: it fails with
// timedOutMessage and enters TERMINAL.
func (s *scriptState) timeOut() {
	s.settle(false, timedOutMessage)
	s.terminalTransition()
}

// terminalStep builds and applies one TERMINAL record. The first carries
// terminal cleanup; every record carries the settlements that arrived for
// the unresolved effectful ops; the record that leaves none unresolved, or
// is built after the deadline, ends with code.completed. With nothing to
// record it waits for a settlement, a CancelRequest or the deadline. A
// CancelRequest waiting at the boundary, including one taken while idle,
// enters CANCELLING before another record is built. It reports the
// script's result once code.completed is committed.
func (s *scriptState) terminalStep() (runResult, bool, error) {
	if s.takeCancel() {
		s.enterCancelling()
		return runResult{}, false, nil
	}
	var entries []entry
	if !s.cleanedUp {
		s.cleanedUp = true
		entries = s.cleanup()
	}
	entries = s.appendSettled(entries)
	var res runResult
	end := len(s.unresolved()) == 0 || s.ctx.Err() != nil
	if end {
		res = s.agentResult()
		if err := s.commitKV(s.parent, &res); err != nil {
			return runResult{}, false, err
		}
		entries = append(entries, entry{kind: KindCodeCompleted, payload: codeCompleted(res.result())})
	}
	if len(entries) == 0 {
		s.wait()
		return runResult{}, false, nil
	}
	if err := s.commit(entries); err != nil {
		return runResult{}, false, err
	}
	s.releaseResolved()
	return res, end, nil
}

// cancellingStep builds and applies one CANCELLING record: not_launched
// abandonments for committed starts that were never launched (first record
// only), then the settlements that arrived for launched ops, then, once no
// launched op is unresolved or the grace deadline has passed,
// code.cancelled listing the ones still unresolved. The grace deadline is
// checked at every record boundary: once it has passed, nothing more is
// settled, so a call returning after it stays unsettled even if it
// returned while an append was in flight. It reports done, with the
// *CancelledError, once code.cancelled is committed.
func (s *scriptState) cancellingStep() (bool, error) {
	if !s.graceExpired && !time.Now().Before(s.cancelReq.GraceDeadline) {
		s.graceExpired = true
	}
	var entries []entry
	if !s.cancelCleanedUp {
		s.cancelCleanedUp = true
		s.releaseResolved()
		for _, o := range s.liveOps() {
			if o.state == opStarted && !o.launched {
				entries = append(entries, s.abandonedEntry(o, AbandonNotLaunched))
			}
		}
	}
	if s.graceExpired {
		s.arrivals = nil
	} else {
		entries = s.appendSettled(entries)
	}
	unsettled := s.unresolved()
	end := len(unsettled) == 0 || s.graceExpired
	var cancelled *CancelledError
	if end {
		payload := CodeCancelled{Unsettled: []OpReport{}, Charges: []OpCharge{}}
		cancelled = &CancelledError{Unsettled: []OpSummary{}}
		for _, o := range unsettled {
			sum := o.summary
			sum.Status = opUnknown
			cancelled.Unsettled = append(cancelled.Unsettled, sum)
			payload.Unsettled = append(payload.Unsettled, OpReport(sum))
			if o.admission != nil {
				payload.Charges = append(payload.Charges, OpCharge{Ordinal: sum.Ordinal, Charge: o.admission.Reservation})
			}
		}
		entries = append(entries, entry{kind: KindCodeCancelled, payload: payload})
	}
	if len(entries) == 0 {
		select {
		case r := <-s.results:
			s.arrivals = append(s.arrivals, r)
		case <-s.grace.C:
			s.graceExpired = true
		case <-s.parent.Done():
		}
		return false, nil
	}
	if err := s.commit(entries); err != nil {
		return false, err
	}
	s.releaseResolved()
	if end {
		// Unsettled admissions keep their reservation, as journaled.
		for _, o := range unsettled {
			if o.admission != nil {
				s.finish(o, budget.Charge{Units: o.admission.Reservation})
			}
		}
		return true, cancelled
	}
	return false, nil
}

// takeCancel reports whether a CancelRequest is waiting, taking one from
// the channel if none was taken yet.
func (s *scriptState) takeCancel() bool {
	if s.cancelReq == nil {
		if r, ok := s.cancelWaiting(); ok {
			s.cancelReq = &r
		}
	}
	return s.cancelReq != nil
}

// wait blocks until a settlement arrives, a CancelRequest is waiting, or
// ctx ends. The deadline fails a running script; in TERMINAL the next
// record then ends the stream.
func (s *scriptState) wait() {
	cancel := s.cancel
	if s.cancelReq != nil {
		cancel = nil
	}
	select {
	case r := <-s.results:
		s.arrivals = append(s.arrivals, r)
	case r := <-cancel:
		s.cancelReq = &r
	case <-s.ctx.Done():
		if s.parent.Err() == nil && s.phase == phaseRunning {
			s.fail(s.ctx.Err())
			s.terminalTransition()
		}
	}
}

// dequeue runs the incremental dequeue: in ordinal order, each eligible
// queued op is admitted, taking a slot and yielding a started event, or
// denied, taking none and yielding a denied event. It stops when no queued
// op is eligible or a CancelRequest is waiting before an admission. It
// returns the events and the started ops.
func (s *scriptState) dequeue() ([]entry, []*op) {
	var entries []entry
	var starts []*op
	for {
		i := s.nextEligible()
		if i < 0 || s.takeCancel() {
			return entries, starts
		}
		q := s.queue[i]
		s.queue = slices.Delete(s.queue, i, i+1)
		o := s.ops[q.id]
		s.prepare(o)
		started := OpStarted{
			Ordinal: q.id, Kind: o.binding.Kind, Target: o.binding.Target, ArgsHash: o.summary.ArgsHash,
			Args: o.canonical, Effects: o.binding.Effects, Attempt: 1,
		}
		o.canonical = nil
		o.attempt = 1
		if o.binding.Admit != nil {
			a, err := o.binding.Admit(o.ctx, o.args)
			if err != nil {
				rj := denial(err, s.limits.MaxOpResultBytes)
				denyOp(o, rj)
				entries = append(entries, entry{kind: KindOpDenied, o: o, payload: OpDenied{
					Ordinal: q.id, Kind: o.binding.Kind, Target: o.binding.Target, ArgsHash: o.summary.ArgsHash,
					Error: OpError{Code: rj.code, Message: rj.message}, Truncated: rj.truncated, OriginalBytes: rj.original,
				}})
				continue
			}
			o.admission = &a
			started.Reservation = &a.Reservation
		}
		s.takeSlot(o)
		entries = append(entries, entry{kind: KindOpStarted, o: o, payload: started})
		starts = append(starts, o)
	}
}

// appendSettled appends a settled event for every settlement that arrived
// for a launched, unresolved op, in arrival order. Settlements for ops
// already resolved, e.g. abandoned, are discarded, and so is everything
// arriving after the script deadline outside CANCELLING: the deadline
// cancelled those calls, so their outcome is reported as unknown.
func (s *scriptState) appendSettled(entries []entry) []entry {
	for {
		select {
		case r := <-s.results:
			s.arrivals = append(s.arrivals, r)
			continue
		default:
		}
		break
	}
	if s.ctx.Err() != nil && s.phase != phaseCancelling {
		s.arrivals = nil
	}
	for _, r := range s.arrivals {
		o, ok := s.ops[r.ordinal]
		if !ok || !o.launched || o.resolved {
			continue
		}
		entries = append(entries, s.settledEntry(o, r))
	}
	s.arrivals = nil
	return entries
}

// settledEntry resolves o with settlement r and returns its settled event.
// The admission is finished with the binding's charge, or with the
// reservation as an incomplete charge when the binding reported none.
func (s *scriptState) settledEntry(o *op, r settlement) entry {
	settleOp(o, r)
	p := OpSettled{Ordinal: r.ordinal, OK: r.rejection == "", Usage: r.usage, Truncated: r.truncated, OriginalBytes: r.original}
	if p.OK {
		if s.rec.durable() && r.external != nil {
			// The value stays out of the journal; replay resolves the
			// locator and checks it against the digest and length.
			v := r.resolved[len(tagJSON):]
			p.External, p.ValueSha256, p.ValueBytes = r.external, sha256Hex([]byte(v)), len(v)
		} else if s.rec.durable() {
			v, err := settledValue(r)
			if err != nil {
				v = json.RawMessage(`null`)
			}
			p.Value = v
		}
	} else {
		var rej OpError
		if err := json.Unmarshal([]byte(r.rejection), &rej); err != nil {
			rej = OpError{Code: r.code, Message: "tool call failed"}
		}
		p.Error = &rej
	}
	e := entry{kind: KindOpSettled, o: o, payload: &p}
	if o.admission != nil {
		e.charge = budget.Charge{Units: o.admission.Reservation}
		if r.charge != nil {
			e.charge = *r.charge
		}
		units := effectiveUnits(o.admission.Reservation, e.charge)
		p.Charge = &units
	}
	return e
}

// takeSlot marks o started, holding an execution slot.
func (s *scriptState) takeSlot(o *op) {
	o.state, o.slot = opStarted, true
	s.inFlight++
	if o.kind == classificationCall {
		s.classificationActive++
	}
}

// denyOp resolves o as denied admission with rj, the rejection the script
// receives.
func denyOp(o *op, rj rejection) {
	o.state, o.resolved = opDeniedState, true
	o.outcome = settlement{ordinal: o.summary.Ordinal, rejection: encodeRejection(rj.message, rj.code)}
	o.summary.Status, o.summary.ErrorCode = opDenied, rj.code
	o.summary.Truncated, o.summary.OriginalBytes = rj.truncated, rj.original
}

// settleOp resolves o with settlement r, the outcome the script receives,
// and reports it in o's summary.
func settleOp(o *op, r settlement) {
	o.resolved, o.outcome = true, r
	o.summary.Usage = r.usage
	o.summary.Truncated, o.summary.OriginalBytes = r.truncated, r.original
	if r.rejection == "" {
		o.summary.Status = opSettledOK
	} else {
		o.summary.Status, o.summary.ErrorCode = opSettledError, r.code
	}
}

// abandonedEntry resolves o as abandoned for reason and returns its event.
// A not-launched op ran nothing and is charged zero; a read-only op
// abandoned at script end keeps its reservation.
func (s *scriptState) abandonedEntry(o *op, reason string) entry {
	o.resolved = true
	o.summary.Status = opAbandoned
	if reason == AbandonNotLaunched {
		o.summary.Status = opDropped
	}
	p := OpAbandoned{Ordinal: o.summary.Ordinal, Reason: reason}
	e := entry{kind: KindOpAbandoned, o: o, payload: &p}
	if o.admission != nil {
		e.charge = budget.Charge{Complete: true}
		if reason == AbandonScriptEnded {
			e.charge = budget.Charge{Units: o.admission.Reservation}
		}
		units := effectiveUnits(o.admission.Reservation, e.charge)
		p.Charge = &units
	}
	return e
}

// commit appends entries as one record and applies its bookkeeping: every
// op with a terminal op event in the record gives up its slot and has its
// admission finished with the charge journaled on that event; a read-only
// op abandoned at script end also has its context cancelled. Bookkeeping
// never touches the VM.
func (s *scriptState) commit(entries []entry) error {
	at, err := s.rec.commit(s.parent, entries)
	if err != nil {
		return err
	}
	s.recordAt = at
	for _, e := range entries {
		switch e.kind {
		case KindOpSettled, KindOpAbandoned:
			s.freeSlot(e.o)
			s.finish(e.o, e.charge)
			if e.o.cancel != nil {
				e.o.cancel()
			}
		}
	}
	return nil
}

// freeSlot releases o's execution slot, if it holds one.
func (s *scriptState) freeSlot(o *op) {
	if !o.slot {
		return
	}
	o.slot = false
	s.inFlight--
	if o.kind == classificationCall {
		s.classificationActive--
	}
}

// deliverRecord delivers the record's denied and settled outcomes to the script
// in record order, each followed by a drain and the terminal transition.
// Before each delivery the virtual clock advances to the record's stamp, so
// the continuation reads the time its outcome was recorded. Once the script
// has ended, the rest stay undelivered. Replaying the stream's last record,
// the run goes live before the drain after its last outcome: the live run
// built the next record only after each drain finished, so that drain is
// the only replayed JavaScript not known to have finished, and it runs
// under the script deadline.
func (s *scriptState) deliverRecord(entries []entry) {
	last := -1
	for i, e := range entries {
		if e.kind == KindOpDenied || e.kind == KindOpSettled {
			last = i
		}
	}
	for i, e := range entries {
		if e.kind != KindOpDenied && e.kind != KindOpSettled {
			continue
		}
		if s.phase != phaseRunning {
			return
		}
		if i == last && s.replayFrontier {
			s.goLive()
		}
		s.advanceClock(s.recordAt)
		o := e.o
		if o.outcome.rejection != "" {
			_, _ = o.pc.Reject.Call(quickjs.UndefinedValue, o.outcome.rejection)
		} else {
			_, _ = o.pc.Resolve.Call(quickjs.UndefinedValue, o.outcome.resolved)
		}
		s.release(o)
		if err := s.drain(s.ctx); err != nil {
			s.failOrCancel(err)
		}
		s.terminalTransition()
	}
}

// cleanup builds the first TERMINAL record from the ops left after the
// record that ended the script: resolved ops need no event; an op started
// in that record was never launched and is abandoned as not launched; a
// launched read-only op is abandoned at script end; a launched effectful op
// stays unresolved for the terminal phase to wait on.
func (s *scriptState) cleanup() []entry {
	s.releaseResolved()
	var entries []entry
	for _, o := range s.liveOps() {
		switch {
		case !o.launched:
			entries = append(entries, s.abandonedEntry(o, AbandonNotLaunched))
		case o.binding.Effects.ReadOnly:
			entries = append(entries, s.abandonedEntry(o, AbandonScriptEnded))
		}
	}
	return entries
}

// enterCancelling handles the waiting CancelRequest: queued ops are dropped
// without events, launched calls have their contexts cancelled, and the
// grace deadline starts, independently of the script deadline. Nothing is
// delivered or launched from here on.
func (s *scriptState) enterCancelling() {
	s.phase = phaseCancelling
	s.dropQueued()
	s.cancelCalls()
	s.grace = time.NewTimer(time.Until(s.cancelReq.GraceDeadline))
}

// liveOps returns the op table in ordinal order.
func (s *scriptState) liveOps() []*op {
	out := make([]*op, 0, len(s.ops))
	for _, ordinal := range slices.Sorted(maps.Keys(s.ops)) {
		out = append(out, s.ops[ordinal])
	}
	return out
}

// unresolved returns the launched ops without a terminal op event, in
// ordinal order.
func (s *scriptState) unresolved() []*op {
	var out []*op
	for _, o := range s.liveOps() {
		if o.launched && !o.resolved {
			out = append(out, o)
		}
	}
	return out
}

// releaseResolved removes every resolved op from the op table; its outcome
// is never delivered.
func (s *scriptState) releaseResolved() {
	for _, o := range s.ops {
		if o.resolved {
			s.release(o)
		}
	}
}

// release removes o from the op table, freeing its resolving functions,
// and keeps only its summary.
func (s *scriptState) release(o *op) {
	delete(s.ops, o.summary.Ordinal)
	if o.pc != nil {
		o.pc.Resolve.Free()
		o.pc.Reject.Free()
	}
	s.retire(o)
}

// cancelWaiting takes a CancelRequest if one is waiting, without blocking.
func (s *scriptState) cancelWaiting() (CancelRequest, bool) {
	select {
	case req := <-s.cancel:
		return req, true
	default:
		return CancelRequest{}, false
	}
}

// interrupted reports what a cancelled or abandoned run produced: its
// output and op summaries, with no verdict, return value or completion.
func (s *scriptState) interrupted() runResult {
	return runResult{output: strings.Join(s.output, "\n"), ops: s.summaries()}
}

// interruptedBy pairs the interrupted run's report with err.
func (s *scriptState) interruptedBy(err error) (runResult, error) {
	return s.interrupted(), err
}

// timedOutMessage is the failure of a script whose deadline passed.
const timedOutMessage = "script timed out"

// failOrCancel handles JavaScript that stopped with err. A CancelRequest
// taken while it ran interrupted it: the run enters CANCELLING as it would
// at a record boundary, and nothing more is delivered. Otherwise the script
// fails by err.
func (s *scriptState) failOrCancel(err error) {
	if s.cancelReq != nil && s.phase == phaseRunning {
		// A replay a CancelRequest stopped is abandoned, not cancelled:
		// runAgent returns ErrReplayCancelled without writing anything.
		if !s.replaying {
			s.enterCancelling()
		}
		return
	}
	s.fail(err)
}

// ErrReplayCancelled is returned by Execute when a CancelRequest arrives
// while a resumed run replays its code stream, before it continues live.
// Nothing is written and nothing invoked: the stream stays open, with the
// ops interrupted at its end still unresolved, for the caller to close.
var ErrReplayCancelled = errors.New("codemode: cancelled while replaying the code stream")

// errCancelInterrupted is the error of JavaScript a CancelRequest stopped,
// or that was not run because one was taken.
var errCancelInterrupted = errors.New("codemode: script interrupted by a cancel request")

// cancelWatch lets a CancelRequest interrupt running JavaScript while the
// VM owner stays the only goroutine that acts on it. While the owner runs
// JavaScript it arms the watcher, which then receives from Script.Cancel and,
// on a request, interrupts the VM until disarmed; disarming hands back the
// request it took, if any. Outside JavaScript the owner receives from
// Script.Cancel itself, so a request is taken by exactly one of them.
type cancelWatch struct {
	arm, disarm chan struct{}
	taken       chan *CancelRequest
}

// watchCancel starts the cancel watcher for the run; it exits once s.stop
// closes.
func (s *scriptState) watchCancel() {
	w := &cancelWatch{arm: make(chan struct{}), disarm: make(chan struct{}), taken: make(chan *CancelRequest)}
	s.cancelWatch = w
	done := make(chan struct{})
	go w.run(s.cancel, s.vm, s.stop, done)
	s.watchers = append(s.watchers, func() { <-done })
}

func (w *cancelWatch) run(in <-chan CancelRequest, vm *quickjs.VM, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-w.arm:
		case <-stop:
			return
		}
		var got *CancelRequest
		select {
		case r := <-in:
			got = &r
			interruptUntil(vm, w.disarm)
		case <-w.disarm:
		}
		w.taken <- got
	}
}

// interruptUntil interrupts vm until disarm receives. QuickJS clears the
// interrupt flag at the start of each eval and job drain, so a single
// Interrupt can be lost.
func interruptUntil(vm *quickjs.VM, disarm <-chan struct{}) {
	ticker := time.NewTicker(interruptInterval)
	defer ticker.Stop()
	for {
		vm.Interrupt()
		select {
		case <-disarm:
			return
		case <-ticker.C:
		}
	}
}

// runJS runs f, which evaluates JavaScript. While no CancelRequest is
// taken, a request arriving meanwhile interrupts f; it is then taken and
// runJS returns errCancelInterrupted. During replay that abandons the
// replay (see ErrReplayCancelled) rather than changing the history it
// reproduces, so a replayed continuation that spins, as one a crash cut
// off can, cannot hold off a cancellation.
func (s *scriptState) runJS(f func() error) error {
	w := s.cancelWatch
	if w == nil || s.cancelReq != nil {
		return f()
	}
	w.arm <- struct{}{}
	err := f()
	w.disarm <- struct{}{}
	if r := <-w.taken; r != nil {
		s.cancelReq = r
		return errCancelInterrupted
	}
	return err
}

// fail settles the script as failed by err, unless it already settled.
func (s *scriptState) fail(err error) {
	if s.settled {
		return
	}
	msg := err.Error()
	switch {
	case errors.Is(s.ctx.Err(), context.DeadlineExceeded):
		msg = timedOutMessage
	case s.ctx.Err() != nil:
		msg = "script cancelled"
	}
	s.settle(false, msg)
}

// terminalTransition runs once, the first time it finds the script settled
// while RUNNING: it switches to TERMINAL, latches the ops the script was
// still waiting on, and drops every queued op. A dropped effectful op stays
// latched and fails the script.
func (s *scriptState) terminalTransition() {
	if s.phase != phaseRunning || !s.settled {
		return
	}
	s.phase = phaseTerminal
	for _, ordinal := range slices.Sorted(maps.Keys(s.ops)) {
		o := s.ops[ordinal]
		s.latched = append(s.latched, latchedOp{ordinal: ordinal, path: o.binding.Path, effectful: !o.binding.Effects.ReadOnly})
	}
	s.dropQueued()
}

// dropQueued removes every queued op without starting it.
func (s *scriptState) dropQueued() {
	for _, q := range s.queue {
		o := s.ops[q.id]
		o.summary.Status = opDropped
		s.release(o)
	}
	s.queue = nil
}

// agentResult reports how an AgentMode script ended. The script fails when
// it threw, overflowed its output, or left any effectful op undelivered;
// those effectful ops are reported in pendingAtEnd.
func (s *scriptState) agentResult() runResult {
	ops := s.summaries()
	byOrdinal := make(map[int]OpSummary, len(ops))
	for _, o := range ops {
		byOrdinal[o.Ordinal] = o
	}
	var pending []OpSummary
	var effectful []string
	for _, l := range s.latched {
		if !l.effectful {
			continue
		}
		sum := byOrdinal[l.ordinal]
		pending = append(pending, sum)
		effectful = append(effectful, fmt.Sprintf("%s (#%d): %s", l.path, l.ordinal, sum.Status))
	}
	var err error
	switch {
	case s.overflowed:
		err = errors.New(s.overflowMessage())
	case s.failed:
		err = errors.New(s.scriptErr)
	case len(effectful) > 0:
		err = errors.New("script ended while effectful calls were pending: " + strings.Join(effectful, "; "))
	}
	return runResult{
		output:       strings.Join(s.output, "\n"),
		err:          err,
		ops:          ops,
		returned:     s.returned,
		completion:   s.completion,
		pendingAtEnd: pending,
	}
}
