package codeexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/internal/codeexec"
	"github.com/nickethier/agentkit/journal"
)

// extStore is a resolver over a map, with injectable failure and tampering.
type extStore struct {
	data   map[string]string
	fail   error
	tamper bool
}

// extBinding is tools.fetch: it returns the string stored under args.key as
// an external outcome located by that key, and resolves locators from st.
func extBinding(st *extStore) codeexec.Binding {
	return codeexec.Binding{
		Path: "tools.fetch", Kind: "tool", Target: "fetch", Effects: codeexec.Effects{ReadOnly: true},
		Call: func(ctx context.Context, args json.RawMessage) (codeexec.Outcome, error) {
			var in struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(args, &in)
			v, _ := json.Marshal(st.data[in.Key])
			loc, _ := json.Marshal(map[string]string{"key": in.Key})
			return codeexec.Outcome{Value: v, External: loc}, nil
		},
		Resolve: func(ctx context.Context, loc json.RawMessage) (json.RawMessage, error) {
			if st.fail != nil {
				return nil, st.fail
			}
			var in struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(loc, &in)
			s := st.data[in.Key]
			if st.tamper {
				s += "!"
			}
			return json.Marshal(s)
		},
	}
}

const externalSource = `const a = await tools.fetch({key: "big"});
const b = await tools.fetch({key: "small"});
return agent.complete(a.length + ":" + b);`

func externalData() map[string]string {
	return map[string]string{"big": strings.Repeat("x", 100000), "small": "s"}
}

// settledIn counts the settled events in records.
func settledIn(records []journal.Record) int {
	n := 0
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind == codeexec.KindOpSettled {
				n++
			}
		}
	}
	return n
}

// settledPayloads returns the raw payload of every settled event in records.
func settledPayloads(records []journal.Record) []map[string]json.RawMessage {
	var out []map[string]json.RawMessage
	for _, r := range records {
		for _, e := range r.Events {
			if e.Kind != codeexec.KindOpSettled {
				continue
			}
			var m map[string]json.RawMessage
			_ = json.Unmarshal(e.Payload, &m)
			out = append(out, m)
		}
	}
	return out
}

// TestExternalValueReplayed records two external outcomes live, journaling
// their locators, digests and lengths instead of their values, then resumes
// from every prefix before code.completed: settled ops are resolved from
// their locators, not invoked, and the run ends with the live result.
func TestExternalValueReplayed(t *testing.T) {
	st := &extStore{data: externalData()}
	j := newTestJournal()
	live, err := codeexec.Execute(executeContext(t), manifestScript(j, externalSource, stepClock(), extBinding(st)))
	if err != nil || !live.OK || string(live.Completion) != `"100000:s"` {
		t.Fatalf("live result = %+v, %v", live, err)
	}
	records := j.records(t)
	settled := settledPayloads(records)
	if len(settled) != 2 {
		t.Fatalf("settled events = %d, want 2", len(settled))
	}
	for i, p := range settled {
		if _, ok := p["value"]; ok {
			t.Fatalf("settled #%d journals its value", i+1)
		}
		for _, field := range []string{"external", "valueSha256", "valueBytes"} {
			if _, ok := p[field]; !ok {
				t.Fatalf("settled #%d lacks %s: %v", i+1, field, p)
			}
		}
	}
	checkJSONGolden(t, "replay", "external_value", records)

	for k := 1; k < len(records); k++ {
		var iv invocations
		rj := seeded(t, records[:k])
		r, err := codeexec.Execute(executeContext(t), manifestScript(rj, externalSource, clockFrom(replayClockStart), recorded(extBinding(st), "fetch", &iv)))
		if err != nil {
			t.Fatalf("prefix %d: %v", k, err)
		}
		if !reflect.DeepEqual(r, live) {
			t.Fatalf("prefix %d: result = %+v, want %+v", k, r, live)
		}
		if got, want := len(iv.list()), 2-settledIn(records[:k]); got != want {
			t.Fatalf("prefix %d: invoked %d times, want %d (ops not settled in the prefix)", k, got, want)
		}
	}
}

// externalResumeFailure resumes the external script after its first
// settlement with st broken, returning the stream and Execute's error. The
// run must stop with a *StateError and write nothing.
func externalResumeFailure(t *testing.T, breakStore func(*extStore)) streamGolden {
	t.Helper()
	st := &extStore{data: externalData()}
	j := newTestJournal()
	if _, err := codeexec.Execute(executeContext(t), manifestScript(j, externalSource, stepClock(), extBinding(st))); err != nil {
		t.Fatalf("live run: %v", err)
	}
	records := j.records(t)
	k := 0
	for k < len(records) && settledIn(records[:k]) == 0 {
		k++
	}
	breakStore(st)
	rj := seeded(t, records[:k])
	_, err := codeexec.Execute(executeContext(t), manifestScript(rj, externalSource, clockFrom(replayClockStart), extBinding(st)))
	if !errors.As(err, new(*codeexec.StateError)) {
		t.Fatalf("err = %v, want a *codeexec.StateError", err)
	}
	stream := streamOf(t, rj)
	if !reflect.DeepEqual(stream, records[:k]) {
		t.Fatalf("resume wrote past the prefix: %q", eventKinds(stream[k:]))
	}
	return streamGolden{Records: stream, Error: err.Error()}
}

// TestExternalResolveMissing resumes with a resolver that fails: Execute
// returns a *StateError and the journal is unchanged.
func TestExternalResolveMissing(t *testing.T) {
	g := externalResumeFailure(t, func(st *extStore) { st.fail = errors.New("gone") })
	checkJSONGolden(t, "replay", "external_resolve_missing", g)
}

// TestExternalHashMismatch resumes with a resolver that returns other bytes
// than the live call delivered: Execute returns a *StateError and the
// journal is unchanged.
func TestExternalHashMismatch(t *testing.T) {
	g := externalResumeFailure(t, func(st *extStore) { st.tamper = true })
	checkJSONGolden(t, "replay", "external_hash_mismatch", g)
}

// TestExternalOverLimit rejects an external outcome larger than
// MaxOpResultBytes instead of truncating it.
func TestExternalOverLimit(t *testing.T) {
	const source = `try {
  await tools.fetch({key: "big"});
  return agent.complete("delivered");
} catch (e) {
  return agent.complete(e.message);
}`
	st := &extStore{data: map[string]string{"big": strings.Repeat("x", 1998)}}
	bindings := []codeexec.Binding{extBinding(st)}
	j := newTestJournal()
	r, err := codeexec.Execute(executeContext(t), codeexec.Script{
		Manifest: codeexec.NewManifest(testExecID, source, bindings, nil, codeexec.ManifestState{}, replaySeed, virtualStart, time.Time{}, codeexec.RuntimeLimits{MaxOpResultBytes: 1024}),
		Mode:     codeexec.AgentMode, Bindings: bindings,
		Journal: j, Stream: testStream, Clock: stepClock(),
	})
	if err != nil || !r.OK || string(r.Completion) != `"result too large"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	stream := j.records(t)
	var settled []codeexec.OpSettled
	for _, rec := range stream {
		for _, e := range rec.Events {
			if e.Kind == codeexec.KindOpSettled {
				settled = append(settled, payloadOf[codeexec.OpSettled](t, e))
			}
		}
	}
	if len(settled) != 1 || settled[0].OK || settled[0].Error == nil || settled[0].Error.Message != "result too large" || settled[0].Truncated || settled[0].External != nil {
		t.Fatalf("settled = %+v", settled)
	}
	checkJSONGolden(t, "replay", "external_over_limit", streamGolden{Records: stream, Result: r})
}

// TestExternalWithoutResolver rejects an external outcome from a binding
// that cannot resolve it on replay.
func TestExternalWithoutResolver(t *testing.T) {
	const source = `try {
  await tools.fetch({key: "small"});
  return agent.complete("delivered");
} catch (e) {
  return agent.complete(e.message);
}`
	b := extBinding(&extStore{data: externalData()})
	b.Resolve = nil
	r, err := codeexec.Execute(executeContext(t), manifestScript(newTestJournal(), source, stepClock(), b))
	if err != nil || !r.OK || string(r.Completion) != `"binding returned an external outcome without a resolver"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
}

// omitArgsBinding is an idempotent tools.put whose arguments stay out of
// the journal.
func omitArgsBinding() codeexec.Binding {
	return codeexec.Binding{
		Path: "tools.put", Kind: "tool", Target: "put", Effects: codeexec.Effects{Idempotent: true}, OmitArgs: true,
		Call: func(ctx context.Context, _ json.RawMessage) (codeexec.Outcome, error) {
			return codeexec.Outcome{Text: `"stored"`}, nil
		},
	}
}

// TestOmitArgs journals only the argsHash of a binding with OmitArgs, on
// the first start and on a recovery retry.
func TestOmitArgs(t *testing.T) {
	const source = `const r = await tools.put({data: "secret-payload"}); return agent.complete(r);`
	live := liveStream(t, source, omitArgsBinding())
	j := seeded(t, live[:1])
	r, err := codeexec.Execute(executeContext(t), manifestScript(j, source, clockFrom(replayClockStart), omitArgsBinding()))
	if err != nil || !r.OK || string(r.Completion) != `"stored"` {
		t.Fatalf("result = %+v, %v", r, err)
	}
	stream := streamOf(t, j)
	if got := startedAttempts(t, stream); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("attempts = %v, want [1 2]", got)
	}
	for _, rec := range stream {
		for _, e := range rec.Events {
			if e.Kind != codeexec.KindOpStarted {
				continue
			}
			if strings.Contains(string(e.Payload), "secret-payload") {
				t.Fatalf("started journals the arguments: %s", e.Payload)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(e.Payload, &m); err != nil {
				t.Fatal(err)
			}
			if _, ok := m["args"]; ok {
				t.Fatalf("started has args: %s", e.Payload)
			}
			if _, ok := m["argsHash"]; !ok {
				t.Fatalf("started lacks argsHash: %s", e.Payload)
			}
		}
	}
	checkJSONGolden(t, "replay", "omit_args", streamGolden{Records: stream, Result: r})
}

// TestExternalToolModeDeliversValue runs the external binding unjournaled:
// the script receives the value as usual.
func TestExternalToolModeDeliversValue(t *testing.T) {
	st := &extStore{data: externalData()}
	r, err := codeexec.Execute(executeContext(t), codeexec.Script{
		Manifest: codeexec.Manifest{Source: `const b = await tools.fetch({key: "small"}); return "got " + b;`},
		Mode:     codeexec.ToolMode,
		Bindings: []codeexec.Binding{extBinding(st)},
	})
	if err != nil || !r.OK || !strings.Contains(r.Console, "got s") {
		t.Fatalf("result = %+v, %v", r, err)
	}
}
