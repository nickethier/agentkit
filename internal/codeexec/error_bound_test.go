package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// boundedErrorScript runs source against binding b under a 32-byte result
// limit, journaling to j.
func boundedErrorScript(j journal.Journal, source string, b codeexec.Binding) codeexec.Script {
	bindings := []codeexec.Binding{b}
	return codeexec.Script{
		Manifest: codeexec.NewManifest(testExecID, source, bindings, nil, codeexec.ManifestState{}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{MaxOpResultBytes: 32}),
		Mode:     codeexec.AgentMode, Bindings: bindings,
		Journal: j, Stream: testStream, Clock: stepClock(),
	}
}

// largestPayload is the size of the largest event payload in recs.
func largestPayload(recs []journal.Record) int {
	n := 0
	for _, r := range recs {
		for _, e := range r.Events {
			n = max(n, len(e.Payload))
		}
	}
	return n
}

const errorMessageSource = `try { await tools.err({}); } catch (e) { return agent.complete({len: e.message.length, code: e.code ?? null, tail: e.message.slice(-40)}); }`

// A failing tool's error message is bounded like a successful result, before
// it is journaled and delivered, and replay delivers the bounded bytes.
func TestToolErrorMessageBounded(t *testing.T) {
	huge := strings.Repeat("é", 50000) // 100,000 bytes, two per rune
	b := codeexec.Binding{Path: "tools.err", Kind: "tool", Target: "err", Call: func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
		return codeexec.Outcome{}, &codeexec.BindingError{Code: "TOOL_FAILED", Message: huge}
	}}
	j := newTestJournal()
	r, err := codeexec.Execute(executeContext(t), boundedErrorScript(j, errorMessageSource, b))
	if err != nil || !r.OK {
		t.Fatalf("Execute = %+v, %v", r, err)
	}
	var got struct {
		Len  int
		Code string
		Tail string
	}
	if err := json.Unmarshal(r.Completion, &got); err != nil {
		t.Fatal(err)
	}
	if got.Len > 200 || got.Code != "TOOL_FAILED" || !strings.Contains(got.Tail, "of 100000 bytes omitted]") {
		t.Fatalf("delivered error = %+v, want a bounded message with the truncation marker and the code kept", got)
	}
	recs := j.records(t)
	if n := largestPayload(recs); n > 1024 {
		t.Fatalf("largest code stream payload = %d bytes, want the bounded message only", n)
	}
	var settled codeexec.OpSettled
	for _, rec := range recs {
		for _, e := range rec.Events {
			if e.Kind == codeexec.KindOpSettled {
				settled = payloadOf[codeexec.OpSettled](t, e)
			}
		}
	}
	if settled.OK || !settled.Truncated || settled.OriginalBytes != len(huge) || settled.Error == nil || !strings.HasPrefix(settled.Error.Message, "éé") {
		t.Fatalf("op.settled = %+v, want a truncated error recording the original size", settled)
	}
	if len(r.Ops) != 1 || !r.Ops[0].Truncated || r.Ops[0].OriginalBytes != len(huge) {
		t.Fatalf("op summary = %+v, want truncated with the original size", r.Ops)
	}

	// Replay the stream without its end: the recorded, bounded error is
	// delivered and the binding is not called.
	open := slices.DeleteFunc(slices.Clone(recs), func(rec journal.Record) bool {
		return slices.ContainsFunc(rec.Events, func(e journal.Event) bool { return e.Kind == codeexec.KindCodeCompleted })
	})
	replayed := b
	replayed.Call = func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
		return codeexec.Outcome{}, errors.New("replay called the binding")
	}
	r2, err := codeexec.Execute(executeContext(t), boundedErrorScript(seeded(t, open), errorMessageSource, replayed))
	if err != nil || string(r2.Completion) != string(r.Completion) {
		t.Fatalf("replay = %s, %v; want %s", r2.Completion, err, r.Completion)
	}
}

// An admission refusal's message is bounded the same way.
func TestAdmissionRejectionMessageBounded(t *testing.T) {
	huge := strings.Repeat("x", 100000)
	b := codeexec.Binding{
		Path: "tools.err", Kind: "tool", Target: "err",
		Admit: func(context.Context, json.RawMessage) (codeexec.Admission, error) {
			return codeexec.Admission{}, &codeexec.BindingError{Code: "DENIED", Message: huge}
		},
		Call: func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
			return codeexec.Outcome{}, errors.New("a denied op was called")
		},
	}
	j := newTestJournal()
	r, err := codeexec.Execute(executeContext(t), boundedErrorScript(j, errorMessageSource, b))
	if err != nil || !r.OK {
		t.Fatalf("Execute = %+v, %v", r, err)
	}
	var got struct {
		Len  int
		Code string
		Tail string
	}
	if err := json.Unmarshal(r.Completion, &got); err != nil {
		t.Fatal(err)
	}
	if got.Len > 200 || got.Code != "DENIED" || !strings.Contains(got.Tail, "of 100000 bytes omitted]") {
		t.Fatalf("delivered denial = %+v, want a bounded message with the truncation marker and the code kept", got)
	}
	if n := largestPayload(j.records(t)); n > 1024 {
		t.Fatalf("largest code stream payload = %d bytes, want the bounded message only", n)
	}
	if len(r.Ops) != 1 || r.Ops[0].Status != "denied" || !r.Ops[0].Truncated || r.Ops[0].OriginalBytes != len(huge) {
		t.Fatalf("op summary = %+v, want a truncated denial with the original size", r.Ops)
	}
}

// A re-admission refused at the replay frontier settles the retried op with
// the refusal's message bounded the same way, in the recovery record and in
// what the script receives.
func TestRecoveryReadmissionRefusalMessageBounded(t *testing.T) {
	huge := strings.Repeat("x", 100000)
	b := codeexec.Binding{
		Path: "tools.err", Kind: "tool", Target: "err", Effects: codeexec.Effects{ReadOnly: true},
		Admit: func(context.Context, json.RawMessage) (codeexec.Admission, error) {
			return codeexec.Admission{Reservation: 1}, nil
		},
		Call: func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
			return codeexec.Outcome{Value: json.RawMessage(`1`)}, nil
		},
	}
	live := newTestJournal()
	if _, err := codeexec.Execute(executeContext(t), boundedErrorScript(live, errorMessageSource, b)); err != nil {
		t.Fatalf("live run: %v", err)
	}
	refused := b
	refused.Admit = func(context.Context, json.RawMessage) (codeexec.Admission, error) {
		return codeexec.Admission{}, errors.New(huge)
	}
	refused.Call = func(context.Context, json.RawMessage) (codeexec.Outcome, error) {
		return codeexec.Outcome{}, errors.New("a refused retry was called")
	}
	j := seeded(t, live.records(t)[:1])
	r, err := codeexec.Execute(executeContext(t), boundedErrorScript(j, errorMessageSource, refused))
	if err != nil || !r.OK {
		t.Fatalf("Execute = %+v, %v", r, err)
	}
	var got struct {
		Len  int
		Code string
		Tail string
	}
	if err := json.Unmarshal(r.Completion, &got); err != nil {
		t.Fatal(err)
	}
	if got.Len > 200 || got.Code != "BUDGET_EXCEEDED" || !strings.Contains(got.Tail, "of 100000 bytes omitted]") {
		t.Fatalf("delivered refusal = %+v, want a bounded BUDGET_EXCEEDED message with the truncation marker", got)
	}
	recs := streamOf(t, j)
	if n := largestPayload(recs); n > 1024 {
		t.Fatalf("largest code stream payload = %d bytes, want the bounded message only", n)
	}
	settled := payloadOf[codeexec.OpSettled](t, recs[1].Events[1])
	if !settled.Truncated || settled.OriginalBytes != len(huge) {
		t.Fatalf("recovered op.settled = %+v, want truncated with the original size", settled)
	}
	if len(r.Ops) != 1 || !r.Ops[0].Truncated || r.Ops[0].OriginalBytes != len(huge) {
		t.Fatalf("op summary = %+v, want truncated with the original size", r.Ops)
	}

	// Replay delivers the recorded, bounded refusal.
	again, err := codeexec.Execute(executeContext(t), boundedErrorScript(seeded(t, recs[:2]), errorMessageSource, refused))
	if err != nil || string(again.Completion) != string(r.Completion) {
		t.Fatalf("replay = %s, %v; want %s", again.Completion, err, r.Completion)
	}
}
