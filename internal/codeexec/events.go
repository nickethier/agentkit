package codeexec

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/nickethier/agentkit/core"
)

// Code stream event kinds. A durable script's code stream records every op
// state change and how the script ended, so it can be replayed and its
// usage rebuilt.
const (
	// KindRecovery opens a recovery record; its payload is Recovery.
	KindRecovery = "code.recovery.v1"
	// KindOpStarted records an admitted op before its binding is invoked;
	// its payload is OpStarted.
	KindOpStarted = "code.op.started.v1"
	// KindOpDenied records an op whose admission was refused; its payload is
	// OpDenied.
	KindOpDenied = "code.op.denied.v1"
	// KindOpSettled records an op's outcome before the script observes it;
	// its payload is OpSettled.
	KindOpSettled = "code.op.settled.v1"
	// KindOpAbandoned records a started op that will never be delivered;
	// its payload is OpAbandoned.
	KindOpAbandoned = "code.op.abandoned.v1"
	// KindCodeCompleted ends a stream with the script's result; its payload
	// is CodeCompleted.
	KindCodeCompleted = "code.completed.v1"
	// KindCodeCancelled ends a cancelled stream; its payload is
	// CodeCancelled.
	KindCodeCancelled = "code.cancelled.v1"
)

// Reasons an op is abandoned, in OpAbandoned.Reason.
const (
	// AbandonNotLaunched: the op was started but its binding was never
	// invoked, because the script ended or was cancelled first.
	AbandonNotLaunched = "not_launched"
	// AbandonScriptEnded: a read-only op was still running when the script
	// ended; its context was cancelled and a late result is discarded.
	AbandonScriptEnded = "script_ended"
)

// OpError is the error an op was denied or settled with, as the script sees
// it in e.code and e.message.
type OpError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// OpStarted is the payload of KindOpStarted. Args holds the canonical JSON
// arguments when they fit RuntimeLimits.Value.Bytes, so a divergence report
// can show them; ArgsHash always identifies them.
type OpStarted struct {
	Ordinal  int             `json:"ordinal"`
	Kind     string          `json:"kind"`
	Target   string          `json:"target"`
	ArgsHash string          `json:"argsHash"`
	Args     json.RawMessage `json:"args,omitempty"`
	Effects  Effects         `json:"effects"`
	// Attempt counts invocations of the op; recovery retries raise it.
	Attempt int `json:"attempt"`
	// Reservation is the admitted budget, present when the op was admitted
	// with an Admission; it counts as one admitted call in usage rebuild.
	Reservation *int64 `json:"reservation,omitempty"`
}

// OpDenied is the payload of KindOpDenied: the op's admission was refused
// and its binding never invoked.
type OpDenied struct {
	Ordinal  int     `json:"ordinal"`
	Kind     string  `json:"kind"`
	Target   string  `json:"target"`
	ArgsHash string  `json:"argsHash"`
	Error    OpError `json:"error"`
	// Truncated reports that Error.Message was cut to MaxOpResultBytes;
	// OriginalBytes is then its size before the cut.
	Truncated     bool `json:"truncated,omitempty"`
	OriginalBytes int  `json:"originalBytes,omitempty"`
}

// OpSettled is the payload of KindOpSettled. Value is the JSON value the
// script receives when OK; a truncated result is always a JSON string.
// Charge is the effective charge in admission units, present when the op was
// admitted with an Admission. An external outcome journals External, the
// binding's locator for the value, with ValueSha256 and ValueBytes in place
// of Value; replay resolves the locator and checks both.
type OpSettled struct {
	Ordinal       int                 `json:"ordinal"`
	OK            bool                `json:"ok"`
	Value         json.RawMessage     `json:"value,omitempty"`
	Error         *OpError            `json:"error,omitempty"`
	Truncated     bool                `json:"truncated"`
	OriginalBytes int                 `json:"originalBytes,omitempty"`
	Usage         *core.DecisionUsage `json:"usage,omitempty"`
	Charge        *int64              `json:"charge,omitempty"`
	External      json.RawMessage     `json:"external,omitempty"`
	ValueSha256   string              `json:"valueSha256,omitempty"` // "sha256:" + lowercase hex
	ValueBytes    int                 `json:"valueBytes,omitempty"`
}

// OpAbandoned is the payload of KindOpAbandoned. Charge, present when the op
// was admitted with an Admission, is 0 for AbandonNotLaunched and the
// reservation for AbandonScriptEnded.
type OpAbandoned struct {
	Ordinal int    `json:"ordinal"`
	Reason  string `json:"reason"`
	Charge  *int64 `json:"charge,omitempty"`
}

// OpReport is an OpSummary as written to the code stream. It converts to
// and from OpSummary.
type OpReport struct {
	Ordinal       int                 `json:"ordinal"`
	Kind          string              `json:"kind"`
	Target        string              `json:"target"`
	ArgsHash      string              `json:"argsHash"`
	Status        string              `json:"status"`
	ErrorCode     string              `json:"errorCode,omitempty"`
	Truncated     bool                `json:"truncated,omitempty"`
	OriginalBytes int                 `json:"originalBytes,omitempty"`
	Usage         *core.DecisionUsage `json:"usage,omitempty"`
}

// CodeCompleted is the payload of KindCodeCompleted: every Result field, so
// a completed stream yields its Result without running the script again.
// Ops holds every op summary, including ops dropped without an op event;
// PendingAtEnd lists the effectful ops the script was still waiting on when
// it ended, by their final status.
type CodeCompleted struct {
	OK           bool            `json:"ok"`
	Return       json.RawMessage `json:"return,omitempty"`
	Console      string          `json:"console"`
	Error        string          `json:"error,omitempty"`
	Completion   json.RawMessage `json:"completion,omitempty"`
	Ops          []OpReport      `json:"ops"`
	PendingAtEnd []OpReport      `json:"pendingAtEnd"`
}

// OpCharge is one op's charge in admission units.
type OpCharge struct {
	Ordinal int   `json:"ordinal"`
	Charge  int64 `json:"charge"`
}

// CodeCancelled is the payload of KindCodeCancelled. Unsettled lists the ops
// launched and still unsettled at the grace deadline; Charges holds the
// reservation of each of them that was admitted with an Admission.
type CodeCancelled struct {
	Unsettled []OpReport `json:"unsettled"`
	Charges   []OpCharge `json:"charges"`
}

// Recovery is the payload of KindRecovery: the ordinals a recovery record
// handles.
type Recovery struct {
	Ops []int `json:"ops"`
}

// run is the run a completed stream records; its result() is the Result
// the live run returned, byte for byte.
func (c CodeCompleted) run() runResult {
	r := runResult{
		output: c.Console, ops: opSummaries(c.Ops), returned: transportForm(c.Return),
		completion: transportForm(c.Completion), pendingAtEnd: opSummaries(c.PendingAtEnd),
	}
	if !c.OK {
		r.err = errors.New(c.Error)
	}
	return r
}

// codeCompleted is the code.completed payload recording r.
func codeCompleted(r Result) CodeCompleted {
	return CodeCompleted{
		OK: r.OK, Return: r.Return, Console: r.Console, Error: r.Error,
		Completion: r.Completion, Ops: opReports(r.Ops), PendingAtEnd: opReports(r.PendingAtEnd),
	}
}

// err is the error the cancelled run returned.
func (c CodeCancelled) err() *CancelledError {
	ce := &CancelledError{Unsettled: make([]OpSummary, len(c.Unsettled))}
	for i, u := range c.Unsettled {
		ce.Unsettled[i] = OpSummary(u)
	}
	return ce
}

// journalEscapes maps the escapes encoding/json writes for <, >, &, U+2028
// and U+2029 back to the characters.
var journalEscapes = map[string]string{
	`\u003c`: "<", `\u003e`: ">", `\u0026`: "&", `\u2028`: "\u2028", `\u2029`: "\u2029",
}

// transportForm restores a transport-encoded value read back from the
// journal to the bytes the transport encoder wrote. The journal stores
// payloads through encoding/json, which escapes <, >, &, U+2028 and U+2029
// inside strings and changes nothing else. The transport encoder escapes
// only '"', '\\' and control characters, so it never writes any of those
// escapes itself, and undoing them is exact.
func transportForm(stored json.RawMessage) json.RawMessage {
	if stored == nil || !strings.Contains(string(stored), `\u`) {
		return stored
	}
	var b strings.Builder
	b.Grow(len(stored))
	for i := 0; i < len(stored); i++ {
		if stored[i] != '\\' || i+1 >= len(stored) {
			b.WriteByte(stored[i])
			continue
		}
		if i+6 <= len(stored) {
			if ch, ok := journalEscapes[string(stored[i:i+6])]; ok {
				b.WriteString(ch)
				i += 5
				continue
			}
		}
		// Any other escape is copied whole, so an escaped backslash never
		// starts a match.
		b.Write(stored[i : i+2])
		i++
	}
	return json.RawMessage(b.String())
}

// opSummaries converts stream reports back to summaries; none is nil, as
// a live run reports it.
func opSummaries(reports []OpReport) []OpSummary {
	if len(reports) == 0 {
		return nil
	}
	out := make([]OpSummary, len(reports))
	for i, r := range reports {
		out[i] = OpSummary(r)
	}
	return out
}

// opReports converts summaries to their stream form.
func opReports(sums []OpSummary) []OpReport {
	out := make([]OpReport, len(sums))
	for i, s := range sums {
		out[i] = OpReport(s)
	}
	return out
}
