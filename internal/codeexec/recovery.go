package codeexec

import (
	"slices"

	"github.com/nickethier/agentkit/journal"
)

// codeOperationInterrupted is the e.code of an op that was running when the
// process stopped and that recovery cannot safely run again.
const codeOperationInterrupted = "OPERATION_INTERRUPTED"

// interruptedMessage is the e.message of an interrupted op.
const interruptedMessage = "interrupted by a restart; it may have partially run"

// recoveryAction is how recovery handles one interrupted op.
type recoveryAction uint8

const (
	// recoverRetry re-admits and re-invokes a read-only or idempotent op
	// under the same operation ID, as a new attempt.
	recoverRetry recoveryAction = iota
	// recoverInterrupt settles the op OPERATION_INTERRUPTED: it may have
	// run, so it is never run again.
	recoverInterrupt
	// recoverAbandon abandons a read-only op the ended script was still
	// waiting on, as terminal cleanup does.
	recoverAbandon
)

// recoveryStep is the action recovery takes for one interrupted op.
type recoveryStep struct {
	o      *op
	action recoveryAction
}

// recoveryPlan returns, in ordinal order, the action recovery takes for
// each op interrupted at this point of the state machine: started and
// neither settled nor abandoned. While the script runs, read-only or
// idempotent ops are retried and every other op is
// interrupted. Once it has ended without its first terminal record, every
// op it was still waiting on gets that record's cleanup, except that a
// launched effectful op is interrupted instead of waited on. Whether a
// start was launched is not journaled, so every such op counts as
// launched. After the first terminal record, the effectful ops the
// terminal phase waits on are interrupted.
func (s *scriptState) recoveryPlan() []recoveryStep {
	var steps []recoveryStep
	switch {
	case s.phase == phaseRunning:
		for _, o := range s.liveOps() {
			if o.state != opStarted || o.resolved {
				continue
			}
			action := recoverInterrupt
			if e := o.binding.Effects; e.ReadOnly || e.Idempotent {
				action = recoverRetry
			}
			steps = append(steps, recoveryStep{o, action})
		}
	case !s.cleanedUp:
		s.releaseResolved()
		for _, o := range s.liveOps() {
			action := recoverInterrupt
			if o.binding.Effects.ReadOnly {
				action = recoverAbandon
			}
			steps = append(steps, recoveryStep{o, action})
		}
	default:
		for _, o := range s.unresolved() {
			steps = append(steps, recoveryStep{o, recoverInterrupt})
		}
	}
	return steps
}

// recoveryOrdinals returns the ordinals steps handle, the code.recovery
// payload.
func recoveryOrdinals(steps []recoveryStep) []int {
	out := make([]int, len(steps))
	for i, st := range steps {
		out[i] = st.o.summary.Ordinal
	}
	return out
}

// recoverFrontier writes the recovery record for the ops interrupted at the
// replay frontier, if any: code.recovery, then each op's event in ordinal
// order. It is committed before anything is invoked or dequeued. While the
// script runs, the record is applied like a RUNNING record: its settled
// events are delivered in record order and, if the script still runs, its
// retries are launched. Once the script has ended, the record resolves
// every op the terminal phase could wait on, so it ends with
// code.completed and recoverFrontier reports done with the result. A
// running script whose deadline has already passed is recovered as one
// that ended there: no retry may launch after the deadline, so a read-only
// op is abandoned and every other op interrupted, and the record ends the
// script as a deadline expiry with the interrupted effectful ops pending at
// end. Nothing the script can observe happens between the deadline and the
// record, so ending the script first only selects the plan.
func (s *scriptState) recoverFrontier() (runResult, bool, error) {
	if s.phase == phaseRunning && s.deadlinePassed() {
		s.timeOut()
	}
	steps := s.recoveryPlan()
	if len(steps) == 0 {
		return runResult{}, false, nil
	}
	entries := []entry{{kind: KindRecovery, payload: Recovery{Ops: recoveryOrdinals(steps)}}}
	var retries []*op
	for _, st := range steps {
		switch st.action {
		case recoverRetry:
			e, started := s.retryEntry(st.o)
			entries = append(entries, e)
			if started {
				retries = append(retries, st.o)
			}
		case recoverInterrupt:
			entries = append(entries, recoveredSettledEntry(st.o, rejection{message: interruptedMessage, code: codeOperationInterrupted}))
		case recoverAbandon:
			entries = append(entries, recoveredAbandonedEntry(st.o))
		}
	}
	if s.phase == phaseTerminal {
		s.cleanedUp = true
		res := s.agentResult()
		if err := s.commitKV(s.parent, &res); err != nil {
			return runResult{}, false, err
		}
		entries = append(entries, entry{kind: KindCodeCompleted, payload: codeCompleted(res.result())})
		if err := s.commit(entries); err != nil {
			return runResult{}, false, err
		}
		s.releaseResolved()
		return res, true, nil
	}
	if err := s.commit(entries); err != nil {
		return runResult{}, false, err
	}
	if s.takeCancel() {
		s.enterCancelling()
		return runResult{}, false, nil
	}
	s.deliverRecord(entries)
	s.launchStarts(retries)
	return runResult{}, false, nil
}

// retryEntry re-admits o for a new attempt under its operation ID and
// returns its started event, reporting true; the op keeps its execution
// slot and is launched once the record is applied. A refused re-admission
// instead settles o BUDGET_EXCEEDED with the refusal's message, bounded
// like any other rejection, whatever the refusal, reporting false.
func (s *scriptState) retryEntry(o *op) (entry, bool) {
	s.prepare(o)
	started := OpStarted{
		Ordinal: o.summary.Ordinal, Kind: o.binding.Kind, Target: o.binding.Target, ArgsHash: o.summary.ArgsHash,
		Effects: o.binding.Effects, Attempt: o.attempt + 1,
	}
	if !o.binding.OmitArgs {
		if canonical, err := CanonicalJSON(o.ctx, o.args, s.limits.Value); err == nil && len(canonical) <= s.limits.Value.Bytes {
			started.Args = canonical
		}
	}
	if o.binding.Admit != nil {
		a, err := o.binding.Admit(o.ctx, o.args)
		if err != nil {
			return recoveredSettledEntry(o, boundRejection(err.Error(), codeBudgetExceeded, s.limits.MaxOpResultBytes)), false
		}
		o.admission = &a
		started.Reservation = &a.Reservation
	}
	o.attempt, o.reservation, o.launched = started.Attempt, started.Reservation, false
	return entry{kind: KindOpStarted, o: o, payload: started}, true
}

// recoveredCharge is the charge journaled for an interrupted attempt of o:
// the reservation it was started with, since it may have run.
func recoveredCharge(o *op) *int64 {
	if o.reservation == nil {
		return nil
	}
	units := *o.reservation
	return &units
}

// recoveredSettledEntry resolves interrupted op o with the rejection rj and
// returns its settled event.
func recoveredSettledEntry(o *op, rj rejection) entry {
	p := OpSettled{
		Ordinal: o.summary.Ordinal, Error: &OpError{Code: rj.code, Message: rj.message}, Charge: recoveredCharge(o),
		Truncated: rj.truncated, OriginalBytes: rj.original,
	}
	settleOp(o, recordedSettlement(p))
	return entry{kind: KindOpSettled, o: o, payload: &p}
}

// recoveredAbandonedEntry resolves interrupted read-only op o as abandoned
// at script end and returns its event.
func recoveredAbandonedEntry(o *op) entry {
	o.resolved = true
	o.summary.Status = opAbandoned
	p := OpAbandoned{Ordinal: o.summary.Ordinal, Reason: AbandonScriptEnded, Charge: recoveredCharge(o)}
	return entry{kind: KindOpAbandoned, o: o, payload: &p}
}

// replayRecovery checks and applies a recovery record. It must handle
// exactly the ops recoveryPlan gives for the current state, each with the
// event its action writes: a retry's started event with the next attempt,
// or the BUDGET_EXCEEDED refusal of its re-admission; OPERATION_INTERRUPTED for an
// interrupted op; script_ended for an abandoned one. While the script runs,
// the record is applied as a RUNNING record, nothing invoked; once it has
// ended, the record must end with code.completed recording the replayed
// result, and replayRecovery reports done with it.
func (s *scriptState) replayRecovery(r journal.Record) (runResult, bool, error) {
	steps := s.recoveryPlan()
	if len(steps) == 0 {
		return runResult{}, false, diverged(r.Seq, "recovery record with no op interrupted")
	}
	rec, err := decodePayload[Recovery](r.Seq, r.Events[0])
	if err != nil {
		return runResult{}, false, err
	}
	if want := recoveryOrdinals(steps); !slices.Equal(rec.Ops, want) {
		return runResult{}, false, diverged(r.Seq, "recovery of ops %v, the frontier interrupts %v", rec.Ops, want)
	}
	events := r.Events[1:]
	if len(events) < len(steps) {
		return runResult{}, false, diverged(r.Seq, "recovery record handles %d of %d ops", len(events), len(steps))
	}
	var entries []entry
	var retries []*op
	for i, st := range steps {
		o, e := st.o, events[i]
		ordinal := o.summary.Ordinal
		switch {
		case st.action == recoverRetry && e.Kind == KindOpStarted:
			p, err := decodePayload[OpStarted](r.Seq, e)
			if err != nil {
				return runResult{}, false, err
			}
			if p.Ordinal != ordinal || p.Kind != o.binding.Kind || p.Target != o.binding.Target || p.ArgsHash != o.summary.ArgsHash || p.Attempt != o.attempt+1 || p.Effects != o.binding.Effects {
				return runResult{}, false, diverged(r.Seq, "retry of #%d %s %s %s attempt %d, recovery retries #%d %s %s %s attempt %d",
					p.Ordinal, p.Kind, p.Target, p.ArgsHash, p.Attempt, ordinal, o.binding.Kind, o.binding.Target, o.summary.ArgsHash, o.attempt+1)
			}
			o.attempt, o.reservation, o.launched = p.Attempt, p.Reservation, false
			retries = append(retries, o)
		case st.action != recoverAbandon && e.Kind == KindOpSettled:
			p, err := decodePayload[OpSettled](r.Seq, e)
			if err != nil {
				return runResult{}, false, err
			}
			want := codeOperationInterrupted
			if st.action == recoverRetry {
				want = codeBudgetExceeded
			}
			if p.Ordinal != ordinal || p.OK || p.Error == nil || p.Error.Code != want {
				return runResult{}, false, diverged(r.Seq, "recovery settles #%d, the frontier needs #%d %s", p.Ordinal, ordinal, recoveryEventDesc(st.action))
			}
			settleOp(o, recordedSettlement(p))
			entries = append(entries, entry{kind: KindOpSettled, o: o})
		case st.action == recoverAbandon && e.Kind == KindOpAbandoned:
			p, err := decodePayload[OpAbandoned](r.Seq, e)
			if err != nil {
				return runResult{}, false, err
			}
			if p.Ordinal != ordinal || p.Reason != AbandonScriptEnded {
				return runResult{}, false, diverged(r.Seq, "recovery abandons #%d (%s), the frontier needs #%d %s", p.Ordinal, p.Reason, ordinal, recoveryEventDesc(st.action))
			}
			o.resolved = true
			o.summary.Status = opAbandoned
			entries = append(entries, entry{kind: KindOpAbandoned, o: o})
		default:
			return runResult{}, false, diverged(r.Seq, "recovery writes %s for %s, the frontier needs #%d %s", e.Kind, e.OperationID, ordinal, recoveryEventDesc(st.action))
		}
	}
	rest := events[len(steps):]
	for _, e := range entries {
		s.freeSlot(e.o)
	}
	if s.phase == phaseRunning {
		if len(rest) > 0 {
			return runResult{}, false, diverged(r.Seq, "%s after the recovered ops", rest[0].Kind)
		}
		s.deliverRecord(entries)
		if s.phase == phaseRunning {
			for _, o := range retries {
				o.launched = true
			}
		}
		return runResult{}, false, nil
	}
	s.cleanedUp = true
	if len(rest) != 1 || rest[0].Kind != KindCodeCompleted {
		return runResult{}, false, diverged(r.Seq, "recovery after the script ended does not end with code.completed")
	}
	res, err := s.checkCompleted(r.Seq, rest[0])
	if err != nil {
		return runResult{}, false, err
	}
	s.releaseResolved()
	return res, true, nil
}

// recoveryEventDesc describes the event action writes, for divergence
// reports.
func recoveryEventDesc(action recoveryAction) string {
	switch action {
	case recoverRetry:
		return "retried or refused " + codeBudgetExceeded
	case recoverInterrupt:
		return "settled " + codeOperationInterrupted
	default:
		return "abandoned " + AbandonScriptEnded
	}
}
