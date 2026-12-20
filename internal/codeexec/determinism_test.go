package codeexec_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nickethier/agentkit/catalog"
	"github.com/nickethier/agentkit/core"
	"github.com/nickethier/agentkit/internal/codeexec"
)

// determinismChildEnv names the determinism case a child test process runs;
// TestDeterminismChild does nothing without it.
const determinismChildEnv = "CODEMODE_DETERMINISM_CASE"

// childResultPrefix marks the line on which a child process prints its
// Result.
const childResultPrefix = "DETERMINISM_RESULT:"

// virtualStart is the ClockStart of every determinism case. It is not
// midnight, so a host time zone offset would show in every field.
var virtualStart = time.Date(2021, 6, 15, 10, 20, 30, 456e6, time.UTC)

// determinismCases are the scripts compared across host time zones, by the
// name passed to the child process.
var determinismCases = map[string]func(t *testing.T) codeexec.Script{
	"across_tz": acrossTZScript,
	"escapes":   escapesScript,
}

// agentManifestScript is an AgentMode script over bindings with the given
// seed and virtual start, stamping records with a step clock.
func agentManifestScript(source string, seed [16]byte, bindings ...codeexec.Binding) codeexec.Script {
	return codeexec.Script{
		Manifest: codeexec.NewManifest("det", source, bindings, nil, codeexec.ManifestState{}, seed, virtualStart, time.Time{}, codeexec.RuntimeLimits{}),
		Mode:     codeexec.AgentMode,
		Bindings: bindings,
		Clock:    stepClock(),
	}
}

// acrossTZScript reads the clock, the PRNG and every local-time Date view,
// before and after two tool calls whose deliveries advance the clock.
func acrossTZScript(t *testing.T) codeexec.Script {
	bindings, err := codeexec.ToolBindings([]core.Tool{constTool("echo", nil, `"ok"`)})
	if err != nil {
		t.Fatal(err)
	}
	return agentManifestScript(`
const view = () => {
  const d = new Date();
  return {
    now: Date.now(), iso: d.toISOString(), string: d.toString(), call: Date(),
    date: d.toDateString(), time: d.toTimeString(), locale: d.toLocaleString(),
    localeDate: d.toLocaleDateString(), localeTime: d.toLocaleTimeString(),
    fields: [d.getFullYear(), d.getMonth(), d.getDate(), d.getDay(), d.getHours(), d.getMinutes(), d.getSeconds(), d.getMilliseconds(), d.getYear()],
    offset: d.getTimezoneOffset(),
  };
};
const out = {start: view()};
out.components = new Date(2020, 1, 29, 23, 59, 58, 7).toISOString();
out.parsed = [Date.parse("2020-01-01T00:00:00"), Date.parse("Jan 1 2020 10:00 PM"), Date.parse("2020/01/01"), Date.parse("2020-01-01 12:00")];
const set = new Date(0);
set.setHours(5, 6, 7, 8);
set.setFullYear(2001, 2, 3);
set.setYear(99);
out.set = set.toISOString();
out.random = [Math.random(), Math.random(), Math.random()];
await tools.echo({});
out.afterFirst = view();
await tools.echo({});
out.afterSecond = view();
return out;`, [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, bindings...)
}

// escapeExpressions are the paths by which a script could reach the native
// Date or the host time zone, with the value each must produce.
var escapeExpressions = []struct {
	name, expr string
	want       any
}{
	{"instance constructor", `new Date().constructor.now()`, float64(virtualStart.UnixMilli())},
	{"prototype constructor", `Date.prototype.constructor.now()`, float64(virtualStart.UnixMilli())},
	{"prototype constructor is Date", `Date.prototype.constructor === Date`, true},
	{"Reflect.construct", `Reflect.construct(Date, []).getTime()`, float64(virtualStart.UnixMilli())},
	{"subclass", `new (class X extends Date {})().getTime()`, float64(virtualStart.UnixMilli())},
	{"subclass instance", `(() => { class X extends Date {}; const x = new X(2020, 0); return x instanceof X && x instanceof Date && x.toISOString(); })()`, "2020-01-01T00:00:00.000Z"},
	{"Reflect.construct components", `Reflect.construct(Date, [2020, 0, 1]).toISOString()`, "2020-01-01T00:00:00.000Z"},
	{"components", `new Date(2020,0,1).toISOString()`, "2020-01-01T00:00:00.000Z"},
	{"offsetless parse", `Date.parse("2020-01-01T00:00:00")`, float64(1577836800000)},
	{"offsetless construct", `new Date("2020-01-01T00:00:00").getTime()`, float64(1577836800000)},
	{"explicit offset parse", `Date.parse("2020-01-01T00:00:00+01:00")`, float64(1577833200000)},
	{"date-only parse", `Date.parse("2020-01-01")`, float64(1577836800000)},
	{"non-ISO parse", `Date.parse("Jan 1 2020")`, float64(1577836800000)},
	{"non-ISO explicit zone", `Date.parse("Wed Jan 01 2020 00:00:00 GMT+0100")`, float64(1577833200000)},
	{"non-ISO garbage", `String(Date.parse("not a date"))`, "NaN"},
	{"typeof call", `typeof Date()`, "string"},
	{"call", `Date()`, "Tue Jun 15 2021 10:20:30 GMT+0000"},
	{"Symbol.toPrimitive", `new Date({[Symbol.toPrimitive](){return "2020-01-01T00:00:00"}}).toISOString()`, "2020-01-01T00:00:00.000Z"},
	{"valueOf", `new Date({valueOf(){return "2020-01-01T00:00:00"}}).toISOString()`, "2020-01-01T00:00:00.000Z"},
	{"toString", `new Date({toString(){return "2020-01-01T00:00:00"}}).toISOString()`, "2020-01-01T00:00:00.000Z"},
	{"clone", `new Date(new Date(5)).getTime()`, float64(5)},
	{"timezone offset", `new Date(0).getTimezoneOffset()`, float64(0)},
	{"hours", `new Date(0).getHours()`, float64(0)},
	{"toString zone", `new Date(0).toString().includes("GMT+0000")`, true},
	{"toLocaleString", `new Date(0).toLocaleString()`, "01/01/1970, 12:00:00 AM"},
	{"invalid toString", `new Date(NaN).toString()`, "Invalid Date"},
	{"invalid offset", `String(new Date(NaN).getTimezoneOffset())`, "NaN"},
}

// escapesScript evaluates every escape expression into one object.
func escapesScript(*testing.T) codeexec.Script {
	var b strings.Builder
	b.WriteString("const out = {};\n")
	for _, e := range escapeExpressions {
		name, _ := json.Marshal(e.name)
		b.WriteString("out[" + string(name) + "] = " + e.expr + ";\n")
	}
	b.WriteString("return out;")
	return agentManifestScript(b.String(), [16]byte{})
}

// TestDeterminismChild runs the determinism case named by the environment
// and prints its Result. It runs only as the child of a determinism test,
// because modernc libc reads TZ once, at process start.
func TestDeterminismChild(t *testing.T) {
	name := os.Getenv(determinismChildEnv)
	if name == "" {
		t.Skip("runs only as a child process of a determinism test")
	}
	r := execute(t, executeContext(t), determinismCases[name](t))
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stdout.WriteString(childResultPrefix + string(b) + "\n"); err != nil {
		t.Fatal(err)
	}
}

// resultUnderTZ runs the named determinism case in a child process whose
// host time zone is tz and returns its Result.
func resultUnderTZ(t *testing.T, name, tz string) codeexec.Result {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDeterminismChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TZ="+tz, determinismChildEnv+"="+name)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child under TZ=%s: %v\n%s", tz, err, out)
	}
	for line := range bytes.Lines(out) {
		if rest, ok := bytes.CutPrefix(line, []byte(childResultPrefix)); ok {
			var r codeexec.Result
			if err := json.Unmarshal(rest, &r); err != nil {
				t.Fatalf("decode child result: %v", err)
			}
			return r
		}
	}
	t.Fatalf("child under TZ=%s printed no result:\n%s", tz, out)
	return codeexec.Result{}
}

// resultsAcrossTZ runs the named case in this process and under two host
// time zones, requires byte-identical Results, and returns this process's.
func resultsAcrossTZ(t *testing.T, name string) codeexec.Result {
	t.Helper()
	local := execute(t, executeContext(t), determinismCases[name](t))
	want, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	for _, tz := range []string{"UTC", "America/Los_Angeles", "Asia/Kolkata"} {
		got, err := json.Marshal(resultUnderTZ(t, name, tz))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Result under TZ=%s differs:\n got %s\nwant %s", tz, got, want)
		}
	}
	return local
}

func TestDeterminismAcrossTZ(t *testing.T) {
	r := resultsAcrossTZ(t, "across_tz")
	if !r.OK {
		t.Fatalf("result = %+v", r)
	}
	var out struct {
		Start, AfterFirst, AfterSecond struct{ Now float64 }
	}
	if err := json.Unmarshal(r.Return, &out); err != nil {
		t.Fatal(err)
	}
	if out.Start.Now != float64(virtualStart.UnixMilli()) || out.AfterFirst.Now <= out.Start.Now || out.AfterSecond.Now <= out.AfterFirst.Now {
		t.Fatalf("virtual clock = %v, %v, %v; want ClockStart, then advancing with each delivery", out.Start.Now, out.AfterFirst.Now, out.AfterSecond.Now)
	}
	checkGoldenIn(t, "determinism", "across_tz", r)
}

func TestDateEscapes(t *testing.T) {
	r := resultsAcrossTZ(t, "escapes")
	if !r.OK {
		t.Fatalf("result = %+v", r)
	}
	var got map[string]any
	if err := json.Unmarshal(r.Return, &got); err != nil {
		t.Fatal(err)
	}
	for _, e := range escapeExpressions {
		if !reflect.DeepEqual(got[e.name], e.want) {
			t.Errorf("%s: %s = %#v, want %#v", e.name, e.expr, got[e.name], e.want)
		}
	}
}

func TestSeededRandom(t *testing.T) {
	sequence := func(seed [16]byte) string {
		r := execute(t, executeContext(t), agentManifestScript(`return Array.from({length: 8}, () => Math.random());`, seed))
		if !r.OK {
			t.Fatalf("result = %+v", r)
		}
		var xs []float64
		if err := json.Unmarshal(r.Return, &xs); err != nil {
			t.Fatal(err)
		}
		for _, x := range xs {
			if x < 0 || x >= 1 {
				t.Fatalf("Math.random() = %v, want [0, 1)", x)
			}
		}
		return string(r.Return)
	}
	a, b := [16]byte{1}, [16]byte{2}
	if first, second := sequence(a), sequence(a); first != second {
		t.Fatal("same seed gave different sequences")
	}
	if sequence(a) == sequence(b) {
		t.Fatal("different seeds gave the same sequence")
	}
	if sequence([16]byte{}) == sequence(a) {
		t.Fatal("zero seed gave the same sequence as a non-zero one")
	}
}

func TestNoWeakRef(t *testing.T) {
	r := execute(t, executeContext(t), agentManifestScript(`return typeof WeakRef === "undefined" && typeof FinalizationRegistry === "undefined";`, [16]byte{}))
	if !r.OK || string(r.Return) != "true" {
		t.Fatalf("result = %+v", r)
	}
}

// describedTool is a tool with a given name and description that returns
// "ok".
func describedTool(name, description string) core.Tool {
	return core.NewTool(name, description, func(context.Context, json.RawMessage) (string, error) { return `"ok"`, nil })
}

func TestCatalogHashOrder(t *testing.T) {
	a := describedTool("alpha", "Alpha tool.")
	b := describedTool("beta", "Beta tool.")
	build := func(tools ...core.Tool) *catalog.Catalog {
		t.Helper()
		c, err := catalog.New([]catalog.Group{{Name: "g", Description: "Group.", Tools: tools}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	bindings, err := codeexec.ToolBindings([]core.Tool{a, b})
	if err != nil {
		t.Fatal(err)
	}
	ab, ba := build(a, b), build(b, a)
	if ab.Revision() != ba.Revision() {
		t.Fatal("precondition: member order should not change the catalog revision")
	}
	if codeexec.CatalogHash(bindings, ab) != codeexec.CatalogHash(bindings, build(a, b)) {
		t.Fatal("equal catalogs and bindings gave different hashes")
	}
	if codeexec.CatalogHash(bindings, ab) == codeexec.CatalogHash(bindings, ba) {
		t.Fatal("group member order did not change the hash")
	}
	described := build(describedTool("alpha", "Alpha tool, reworded."), b)
	if codeexec.CatalogHash(bindings, ab) == codeexec.CatalogHash(bindings, described) {
		t.Fatal("a description change did not change the hash")
	}
	reversed := []codeexec.Binding{bindings[1], bindings[0]}
	if codeexec.CatalogHash(bindings, ab) == codeexec.CatalogHash(reversed, ab) {
		t.Fatal("binding order did not change the hash")
	}
	if codeexec.CatalogHash(bindings, nil) == codeexec.CatalogHash(bindings, ab) {
		t.Fatal("no catalog hashed like a catalog")
	}
	if !strings.HasPrefix(codeexec.CatalogHash(nil, nil), "sha256:") {
		t.Fatalf("CatalogHash = %q, want a sha256: hash", codeexec.CatalogHash(nil, nil))
	}
}

func TestManifestJournaled(t *testing.T) {
	bindings, err := codeexec.ToolBindings([]core.Tool{describedTool("alpha", "Alpha tool.")})
	if err != nil {
		t.Fatal(err)
	}
	source := `return await tools.alpha({});`
	m := codeexec.NewManifest("exec-1/t1", source, bindings, nil, codeexec.ManifestState{},
		[16]byte{0xde, 0xad, 0xbe, 0xef, 15: 0xff},
		virtualStart, virtualStart.Add(time.Minute),
		codeexec.RuntimeLimits{MaxConcurrent: 3, Value: codeexec.ValueLimits{Depth: 9}})
	sum := sha256.Sum256([]byte(source))
	if m.SourceSHA256 != "sha256:"+hex.EncodeToString(sum[:]) || m.HostAPIVersion != codeexec.HostAPIVersion || m.CatalogHash != codeexec.CatalogHash(bindings, nil) {
		t.Fatalf("manifest = %+v", m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back codeexec.Manifest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, m) {
		t.Fatalf("round trip changed the manifest:\n got %+v\nwant %+v", back, m)
	}
	checkJSONGolden(t, "determinism", "manifest", m)

	// The manifest's source, execution ID and limits drive a journaled run.
	// Its deadline is real time, so this run's must lie ahead.
	run := m
	run.Deadline = time.Now().Add(time.Minute)
	j := newTestJournal()
	s := codeexec.Script{Manifest: run, Mode: codeexec.AgentMode, Bindings: bindings, Journal: j, Stream: testStream, Clock: stepClock()}
	r := execute(t, executeContext(t), s)
	if !r.OK || len(r.Ops) != 1 {
		t.Fatalf("result = %+v", r)
	}
	records, err := j.Range(context.Background(), testStream, 0, 0)
	if err != nil || len(records) == 0 || records[0].Events[0].OperationID != "exec-1/t1#1" {
		t.Fatalf("records = %+v, %v", records, err)
	}
}
