package codeexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/nickethier/agentkit/journal"
)

// Replay error codes, in ReplayError.Code.
const (
	// ReplayDiverged: the code stream is not a history this script and
	// build can produce.
	ReplayDiverged = "REPLAY_DIVERGED"
	// ReplayIncompatible: the manifest records a host API, engine or catalog
	// other than the current build's, so replaying would observe a
	// different world.
	ReplayIncompatible = "REPLAY_INCOMPATIBLE"
)

// ReplayError reports a code stream Execute refuses to replay. Record is the
// sequence number of the first record that diverged, 0 for an incompatible
// manifest; Detail says what differed.
type ReplayError struct {
	Code   string
	Record uint64
	Detail string
}

// Error reports the code, the record and what differed.
func (e *ReplayError) Error() string {
	if e.Record == 0 {
		return fmt.Sprintf("codemode: %s: %s", e.Code, e.Detail)
	}
	return fmt.Sprintf("codemode: %s at record %d: %s", e.Code, e.Record, e.Detail)
}

// diverged reports record seq as departing from what the script produces.
func diverged(seq uint64, format string, args ...any) *ReplayError {
	return &ReplayError{Code: ReplayDiverged, Record: seq, Detail: fmt.Sprintf(format, args...)}
}

// checkCompatible refuses to replay s's stream under a build whose host API,
// engine or bindings and catalog differ from those its manifest records.
// Discovery is not journaled, so the catalog hash must match for the script
// to observe the same tools.
func checkCompatible(s Script) error {
	m := s.Manifest
	var detail string
	switch {
	case m.HostAPIVersion != HostAPIVersion:
		detail = fmt.Sprintf("manifest host API version %q, this build has %q", m.HostAPIVersion, HostAPIVersion)
	case m.QuickJSVersion != quickJSVersion():
		detail = fmt.Sprintf("manifest QuickJS version %q, this build has %q", m.QuickJSVersion, quickJSVersion())
	case m.CatalogHash != catalogHash(s.Bindings, s.Catalog, s.KV != nil, s.Blobs != nil):
		detail = "manifest catalog hash differs from the supplied bindings and catalog"
	default:
		return nil
	}
	return &ReplayError{Code: ReplayIncompatible, Detail: detail}
}

// decodePayload decodes e's payload, reporting an undecodable one as a
// divergence at record seq.
func decodePayload[T any](seq uint64, e journal.Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Payload, &v); err != nil {
		return v, diverged(seq, "undecodable %s: %v", e.Kind, err)
	}
	return v, nil
}

// recordedDequeue is the part of a started or denied event replay checks,
// and the reservation a start was admitted with.
type recordedDequeue struct {
	Ordinal     int     `json:"ordinal"`
	Kind        string  `json:"kind"`
	Target      string  `json:"target"`
	ArgsHash    string  `json:"argsHash"`
	Effects     Effects `json:"effects"`
	Reservation *int64  `json:"reservation"`
	Error       OpError `json:"error"`
	// Truncated and OriginalBytes are a denial's message bound.
	Truncated     bool `json:"truncated"`
	OriginalBytes int  `json:"originalBytes"`
}

// recordedSettlement is the settlement a settled event delivers, as the
// live run delivered it. The value is JSON, so its journal escapes decode
// to the same characters.
func recordedSettlement(p OpSettled) settlement {
	r := settlement{ordinal: p.Ordinal, usage: p.Usage, truncated: p.Truncated, original: p.OriginalBytes}
	if p.OK {
		v := p.Value
		if len(v) == 0 {
			v = json.RawMessage(`null`)
		}
		r.resolved = tagJSON + string(v)
		return r
	}
	var e OpError
	if p.Error != nil {
		e = *p.Error
	}
	r.code = e.Code
	r.rejection = encodeRejection(e.Message, e.Code)
	return r
}

// resolveExternal rebuilds the value of external outcome p, settled in
// record seq, through o's binding, and checks it against the digest and
// length the live run journaled. A resolver failure or a mismatch is a
// *StateError: the record is sound, but the value cannot be delivered now.
func (s *scriptState) resolveExternal(seq uint64, o *op, p OpSettled) (json.RawMessage, error) {
	if o.binding.Resolve == nil {
		return nil, diverged(seq, "external outcome for #%d, whose binding has no resolver", p.Ordinal)
	}
	v, err := o.binding.Resolve(s.parent, p.External)
	if err != nil {
		return nil, &StateError{Op: "resolve", Err: err}
	}
	if len(v) != p.ValueBytes || sha256Hex(v) != p.ValueSha256 {
		return nil, &StateError{Op: "resolve", Err: fmt.Errorf("value of op #%d does not match its record", p.Ordinal)}
	}
	return v, nil
}

// replay drives the state machine from records instead of from arrivals,
// after the script's first evaluation and drain: each record is checked
// against the record the machine would build next, then applied as the
// live loop applies a committed record, without invoking or admitting
// anything. A recovery record is checked against the recovery the machine
// would write at that point (see replayRecovery). A record the machine
// cannot build is a *ReplayError. It reports done, with the result, when a
// record carries code.completed; otherwise the run continues live after
// the last record, where ops still pending are recovered.
func (s *scriptState) replay(records []journal.Record) (runResult, bool, error) {
	s.replaying = true
	defer func() { s.replaying, s.replayFrontier = false, false }()
	for i, r := range records {
		s.replayFrontier = i == len(records)-1
		if len(r.Events) == 0 {
			return runResult{}, false, diverged(r.Seq, "empty record")
		}
		s.recordAt = r.Events[0].At.UTC()
		var (
			res  runResult
			done bool
			err  error
		)
		switch {
		case r.Events[0].Kind == KindRecovery:
			res, done, err = s.replayRecovery(r)
		case s.phase == phaseRunning:
			err = s.replayRunning(r)
		default:
			res, done, err = s.replayTerminal(r)
		}
		if err != nil {
			return runResult{}, false, err
		}
		if s.cancelReq != nil {
			// A CancelRequest interrupted the replayed JavaScript.
			return runResult{}, false, nil
		}
		if done {
			if i+1 < len(records) {
				return runResult{}, false, diverged(records[i+1].Seq, "record after code.completed")
			}
			return res, true, nil
		}
	}
	return runResult{}, false, nil
}

// replayRunning checks and applies a RUNNING record. Its started and denied
// events must be exactly the incremental dequeue, taking each admit or deny
// decision from the record in order; its settled events must follow them
// and settle only ops pending at record entry. Applying it registers the
// starts, resolves the denied and settled ops, delivers their outcomes in
// record order and, if the script is still running, counts the starts as
// launched.
func (s *scriptState) replayRunning(r journal.Record) error {
	events := r.Events
	next := 0
	var entries []entry
	var starts []*op
	for {
		i := s.nextEligible()
		if i < 0 {
			break
		}
		q := s.queue[i]
		o := s.ops[q.id]
		if next == len(events) || (events[next].Kind != KindOpStarted && events[next].Kind != KindOpDenied) {
			return diverged(r.Seq, "the dequeue starts #%d (%s), the record does not", q.id, o.binding.Target)
		}
		e := events[next]
		next++
		d, err := decodePayload[recordedDequeue](r.Seq, e)
		if err != nil {
			return err
		}
		if d.Ordinal != q.id || d.Kind != o.binding.Kind || d.Target != o.binding.Target || d.ArgsHash != o.summary.ArgsHash {
			return diverged(r.Seq, "%s for #%d %s %s %s, the dequeue gives #%d %s %s %s",
				e.Kind, d.Ordinal, d.Kind, d.Target, d.ArgsHash, q.id, o.binding.Kind, o.binding.Target, o.summary.ArgsHash)
		}
		if e.Kind == KindOpStarted && d.Effects != o.binding.Effects {
			return diverged(r.Seq, "%s for #%d records effects %+v, the binding declares %+v", e.Kind, d.Ordinal, d.Effects, o.binding.Effects)
		}
		s.queue = slices.Delete(s.queue, i, i+1)
		o.canonical = nil
		if e.Kind == KindOpDenied {
			denyOp(o, rejection{message: d.Error.Message, code: d.Error.Code, truncated: d.Truncated, original: d.OriginalBytes})
			entries = append(entries, entry{kind: KindOpDenied, o: o})
			continue
		}
		s.takeSlot(o)
		o.attempt, o.reservation = 1, d.Reservation
		starts = append(starts, o)
	}
	for _, e := range events[next:] {
		switch e.Kind {
		case KindOpStarted, KindOpDenied:
			return diverged(r.Seq, "%s for %s, which the dequeue does not start here", e.Kind, e.OperationID)
		case KindOpSettled:
			p, err := decodePayload[OpSettled](r.Seq, e)
			if err != nil {
				return err
			}
			o, ok := s.ops[p.Ordinal]
			switch {
			case ok && slices.Contains(starts, o):
				return diverged(r.Seq, "settled for #%d, started in the same record", p.Ordinal)
			case !ok || o.state != opStarted || o.resolved:
				return diverged(r.Seq, "settled for #%d, which is not pending", p.Ordinal)
			}
			if p.OK && p.External != nil {
				if p.Value, err = s.resolveExternal(r.Seq, o, p); err != nil {
					return err
				}
			}
			settleOp(o, recordedSettlement(p))
			entries = append(entries, entry{kind: KindOpSettled, o: o})
		default:
			return diverged(r.Seq, "%s while the script is running", e.Kind)
		}
	}
	for _, e := range entries {
		s.freeSlot(e.o)
	}
	s.deliverRecord(entries)
	if s.phase == phaseRunning {
		for _, o := range starts {
			o.launched = true
		}
	}
	return nil
}

// replayTerminal checks and applies a TERMINAL record: the first carries
// exactly the terminal cleanup the latch implies, then any record carries
// settled events only for the effectful ops the terminal phase waits on,
// and may end with code.completed, which must record the result the replay
// produced; a record that leaves none of those ops unresolved must end
// with it. Nothing is delivered. It reports done, with the result, when
// the record carries code.completed.
func (s *scriptState) replayTerminal(r journal.Record) (runResult, bool, error) {
	events := r.Events
	next := 0
	var entries []entry
	if !s.cleanedUp {
		s.cleanedUp = true
		for _, want := range s.cleanup() {
			w := want.payload.(*OpAbandoned)
			if next == len(events) || events[next].Kind != KindOpAbandoned {
				return runResult{}, false, diverged(r.Seq, "the terminal latch abandons #%d (%s), the record does not", w.Ordinal, w.Reason)
			}
			got, err := decodePayload[OpAbandoned](r.Seq, events[next])
			if err != nil {
				return runResult{}, false, err
			}
			if got.Ordinal != w.Ordinal || got.Reason != w.Reason {
				return runResult{}, false, diverged(r.Seq, "abandoned #%d (%s), the terminal latch abandons #%d (%s)", got.Ordinal, got.Reason, w.Ordinal, w.Reason)
			}
			next++
			entries = append(entries, want)
		}
	}
	var completed *journal.Event
	for j, e := range events[next:] {
		switch e.Kind {
		case KindOpSettled:
			p, err := decodePayload[OpSettled](r.Seq, e)
			if err != nil {
				return runResult{}, false, err
			}
			o, ok := s.ops[p.Ordinal]
			if !ok || !o.launched || o.resolved {
				return runResult{}, false, diverged(r.Seq, "settled for #%d, which the terminal phase is not waiting on", p.Ordinal)
			}
			settleOp(o, recordedSettlement(p))
			entries = append(entries, entry{kind: KindOpSettled, o: o})
		case KindCodeCompleted:
			if next+j != len(events)-1 {
				return runResult{}, false, diverged(r.Seq, "events after code.completed")
			}
			completed = &events[next+j]
		case KindOpStarted, KindOpDenied:
			return runResult{}, false, diverged(r.Seq, "%s for %s after the script ended", e.Kind, e.OperationID)
		case KindOpAbandoned:
			return runResult{}, false, diverged(r.Seq, "abandoned %s, which the terminal latch does not abandon here", e.OperationID)
		default:
			return runResult{}, false, diverged(r.Seq, "%s after the script ended", e.Kind)
		}
	}
	for _, e := range entries {
		s.freeSlot(e.o)
	}
	if completed == nil {
		// The live run ends the stream in the record that leaves nothing to
		// wait on.
		if len(s.unresolved()) == 0 {
			return runResult{}, false, diverged(r.Seq, "terminal record leaves no call unresolved and does not carry code.completed")
		}
		s.releaseResolved()
		return runResult{}, false, nil
	}
	res, err := s.checkCompleted(r.Seq, *completed)
	if err != nil {
		return runResult{}, false, err
	}
	s.releaseResolved()
	return res, true, nil
}

// checkCompleted requires code.completed event e of record seq to record
// the result the replay produced, and returns that result.
func (s *scriptState) checkCompleted(seq uint64, e journal.Event) (runResult, error) {
	res := s.agentResult()
	recorded, err := decodePayload[CodeCompleted](seq, e)
	if err != nil {
		return runResult{}, err
	}
	// Both sides are encoded the same way, so journal escapes compare equal.
	want, err1 := json.Marshal(codeCompleted(res.result()))
	got, err2 := json.Marshal(recorded)
	if err := errors.Join(err1, err2); err != nil || !bytes.Equal(want, got) {
		return runResult{}, diverged(seq, "code.completed records a different result than the replay produced")
	}
	return res, nil
}
