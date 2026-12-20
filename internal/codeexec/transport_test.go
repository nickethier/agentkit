package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"modernc.org/quickjs"
)

func transportLimits() ValueLimits {
	return ValueLimits{Bytes: 2 << 20, Depth: 64, Nodes: 10000, Properties: 10000, Items: 10000, Work: 4 << 20}
}

// Removing any shape guard accepts the corresponding lossy expression.
func TestTransportRejectsLoss(t *testing.T) {
	for _, row := range []struct{ name, expr string }{
		{"nan", "NaN"}, {"infinity", "Infinity"}, {"bigint", "1n"}, {"function", "(()=>{})"}, {"symbol", `Symbol("x")`},
		{"sparse_array", "[1,,3]"}, {"accessor", "({get x(){return 1}})"}, {"inherited_prototype", "Object.create({x:1})"},
		{"cycle", "(()=>{const x={};x.x=x;return x})()"}, {"nonenumerable", `Object.defineProperty({},"x",{value:1})`},
		{"symbol_key", `({[Symbol("x")]:1})`}, {"hidden_symbol", `Object.defineProperty({},Symbol(),{value:1})`},
		{"date", "new Date()"}, {"typed_array", "new Uint8Array(2)"}, {"lone_high_surrogate", `"\uD800"`}, {"lone_low_surrogate", `"\uDC00"`},
		{"array_extra", `Object.assign([1],{x:2})`}, {"array_accessor", `Object.defineProperty([1],"0",{get(){return 1}})`},
		{"array_hidden", `Object.defineProperty([1],"0",{enumerable:false})`},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, err := captureTransport(t, row.expr)
			if err == nil {
				t.Fatal("accepted unsupported value")
			}
			vm, _ := transportVM(t, transportLimits())
			if _, err = vm.Eval("testEncode("+row.expr+")", 0); err == nil {
				t.Fatal("source encoder accepted unsupported value")
			}
		})
	}
}

func transportVM(t *testing.T, l ValueLimits) (*quickjs.VM, *Snapshot) {
	t.Helper()
	vm, err := quickjs.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vm.Close() })
	vm.SetMemoryLimit(8 << 20)
	if err = vm.SetEvalTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	s := new(Snapshot)
	if err = vm.RegisterHostFunc("__sink", func(args []any) (any, error) {
		if len(args) != 1 {
			return nil, fmt.Errorf("arity")
		}
		text, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("not string")
		}
		v, e := decodeSnapshot(context.Background(), text, l)
		*s = v
		return nil, e
	}); err != nil {
		t.Fatal(err)
	}
	limits := fmt.Sprintf(`{Bytes:%d,Depth:%d,Nodes:%d,Properties:%d,Items:%d,Work:%d}`, l.Bytes, l.Depth, l.Nodes, l.Properties, l.Items, l.Work)
	_, err = vm.Eval(`(()=>{const factory=`+transportSource+`;const codec=factory(`+limits+`);const sink=__sink;delete globalThis.__sink;globalThis.capture=value=>sink(codec.encode(value));globalThis.testEncode=value=>codec.encode(value);globalThis.parseState=text=>codec.parseFrozen(text);globalThis.captureParsed=text=>{const value=codec.parseFrozen(text);try{value.a[0]=9}catch{};return sink(codec.encode(value));};})()`, 0)
	if err != nil {
		t.Fatal(err)
	}
	return vm, s
}
func captureTransport(t *testing.T, expr string) (Snapshot, error) {
	t.Helper()
	vm, s := transportVM(t, transportLimits())
	_, err := vm.Eval("capture("+expr+")", 0)
	return *s, err
}

func TestTransportRoundtrip(t *testing.T) {
	for _, row := range []struct {
		expr string
		want any
	}{
		{`Object.freeze(JSON.parse('{"__proto__":{"n":1},"a":[1,false,null]}'))`, map[string]any{"__proto__": map[string]any{"n": float64(1)}, "a": []any{float64(1), false, nil}}},
		{`(()=>{const x=Object.freeze({n:1});return {a:x,b:x}})()`, map[string]any{"a": map[string]any{"n": float64(1)}, "b": map[string]any{"n": float64(1)}}},
	} {
		s, e := captureTransport(t, row.expr)
		if e != nil {
			t.Fatal(e)
		}
		v, e := decodeValue(context.Background(), s.encoded, transportLimits())
		if e != nil {
			t.Fatal(e)
		}
		var parsed any
		if e = json.Unmarshal([]byte(s.encoded), &parsed); e != nil {
			t.Fatal(e)
		}
		if !reflect.DeepEqual(v, row.want) || !reflect.DeepEqual(parsed, row.want) {
			t.Fatalf("got %#v (stdlib %#v) want %#v", v, parsed, row.want)
		}
	}
	vm, s := transportVM(t, transportLimits())
	_, e := vm.Eval(`globalThis.calls=0;try{capture({get x(){calls++;return 1}})}catch{};calls`, 0)
	if e != nil {
		t.Fatal(e)
	}
	v, e := vm.Eval("calls", 0)
	if e != nil || v != 0 {
		t.Fatalf("getter called: %v %v", v, e)
	}
	_, e = vm.Eval(`globalThis.original={x:{n:1}};capture(original);original.x.n=2`, 0)
	if e != nil {
		t.Fatal(e)
	}
	if s.encoded != `{"x":{"n":1}}` {
		t.Fatal(s.encoded)
	}
	v, e = vm.Call("parseState", s.encoded)
	if e != nil {
		t.Fatal(e)
	}
	_ = v
	_, e = vm.Eval(`globalThis.state=parseState('{"__proto__":{"n":1},"a":[1]}');state.a[0]=2;capture(state)`, 0)
	if e != nil {
		t.Fatal(e)
	}
	if s.encoded != `{"__proto__":{"n":1},"a":[1]}` {
		t.Fatal(s.encoded)
	}
}

func TestTransportUnicode(t *testing.T) {
	for _, r := range []struct {
		name, text string
		valid      bool
		want       any
	}{
		{"value_escaped_high", `"\ud800"`, false, nil}, {"value_escaped_low", `"\udc00"`, false, nil}, {"key_escaped_high", `{"\ud800":0}`, false, nil}, {"key_escaped_low", `{"\udc00":0}`, false, nil},
		{"value_raw_invalid_utf8", "\"\xff\"", false, nil}, {"key_raw_invalid_utf8", "{\"\xff\":0}", false, nil},
		{"valid_pair", `"\ud83d\ude00"`, true, "😀"}, {"escaped_strings", `"\"\\\n\t\b\f\r"`, true, "\"\\\n\t\b\f\r"}, {"literal_backslash_u", `"\\ud800"`, true, `\ud800`},
	} {
		t.Run(r.name, func(t *testing.T) {
			v, e := decodeValue(context.Background(), r.text, transportLimits())
			_, se := decodeSnapshot(context.Background(), r.text, transportLimits())
			if r.valid {
				if e != nil || se != nil || !reflect.DeepEqual(v, r.want) {
					t.Fatalf("%#v %v %v", v, e, se)
				}
			} else if e == nil || se == nil {
				t.Fatal("accepted malformed Unicode")
			}
		})
	}
	for _, expr := range []string{`({["\ud800"]:1})`, `({["\udc00"]:1})`} {
		if _, e := captureTransport(t, expr); e == nil {
			t.Fatal("accepted surrogate key")
		}
		vm, _ := transportVM(t, transportLimits())
		if _, e := vm.Eval("testEncode("+expr+")", 0); e == nil {
			t.Fatal("source encoder accepted surrogate key")
		}
	}
	s, e := captureTransport(t, `({"é😀":"😀\"\\\n"})`)
	if e != nil {
		t.Fatal(e)
	}
	v, e := decodeValue(context.Background(), s.encoded, transportLimits())
	if e != nil || !reflect.DeepEqual(v, map[string]any{"é😀": "😀\"\\\n"}) {
		t.Fatalf("%#v %v", v, e)
	}
}
func TestTransportLexical(t *testing.T) {
	for _, r := range []struct{ name, text string }{{"duplicate_key", `{"x":1,"\u0078":2}`}, {"invalid_number", "01"}, {"nonfinite_number", "1e999"}, {"trailing_data", "null true"}, {"invalid_escape", `"\q"`}, {"invalid_structure", "[1,]"}, {"missing_colon", `{"a" 1}`}, {"fraction", "1."}, {"exponent", "1e+"}, {"plus", "+1"}, {"empty", ""}} {
		t.Run(r.name, func(t *testing.T) {
			if _, e := decodeSnapshot(context.Background(), r.text, transportLimits()); e == nil {
				t.Fatal("accepted invalid JSON")
			}
		})
	}
}
func TestTransportDecode(t *testing.T) {
	t.Run("scalars", func(t *testing.T) {
		for _, r := range []struct {
			text string
			want any
		}{{"null", nil}, {"true", true}, {"false", false}, {`"x"`, "x"}, {"-0", float64(0)}, {"1.25e2", float64(125)}} {
			v, e := decodeValue(context.Background(), r.text, transportLimits())
			if e != nil || !reflect.DeepEqual(v, r.want) {
				t.Fatalf("%#v %v", v, e)
			}
		}
	})
	t.Run("nested", func(t *testing.T) {
		v, e := decodeValue(context.Background(), `{"a":[null,false,2]}`, transportLimits())
		want := map[string]any{"a": []any{nil, false, float64(2)}}
		if e != nil || !reflect.DeepEqual(v, want) {
			t.Fatalf("%#v %v", v, e)
		}
	})
	t.Run("escapes", func(t *testing.T) {
		v, e := decodeValue(context.Background(), `"a\u00e9\ud83d\ude00"`, transportLimits())
		if e != nil || v != "aé😀" {
			t.Fatalf("%v %v", v, e)
		}
	})
	t.Run("limits", func(t *testing.T) {
		for _, row := range []struct {
			text  string
			limit func(*ValueLimits)
		}{
			{`"ab"`, func(l *ValueLimits) { l.Bytes = 3 }},
			{`[0]`, func(l *ValueLimits) { l.Depth = 1 }},
			{`[0]`, func(l *ValueLimits) { l.Nodes = 1 }},
			{`[0,1]`, func(l *ValueLimits) { l.Items = 1 }},
			{`{"a":0,"b":1}`, func(l *ValueLimits) { l.Properties = 1 }},
			{`null`, func(l *ValueLimits) { l.Work = 4 }},
		} {
			l := transportLimits()
			row.limit(&l)
			if _, e := decodeValue(context.Background(), row.text, l); e == nil {
				t.Fatalf("decoded over-limit value %s", row.text)
			}
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, e := decodeValue(ctx, "null", transportLimits()); e != context.Canceled {
			t.Fatalf("%v", e)
		}
		if _, e := decodeSnapshot(ctx, "null", transportLimits()); e != context.Canceled {
			t.Fatalf("verification cancellation: %v", e)
		}
	})
}

// Each fixture reaches only its selected bound; all other dimensions are generous.
func TestTransportLimits(t *testing.T) {
	for _, r := range []struct {
		name, text, expr string
		bound            int
		set              func(*ValueLimits, int)
	}{
		{"bytes", `"é"`, `"é"`, 4, func(l *ValueLimits, n int) { l.Bytes = n }},
		{"depth", `[[0]]`, `[[0]]`, 3, func(l *ValueLimits, n int) { l.Depth = n }},
		{"nodes", `[0,1]`, `[0,1]`, 3, func(l *ValueLimits, n int) { l.Nodes = n }},
		{"items", `[0,1]`, `[0,1]`, 2, func(l *ValueLimits, n int) { l.Items = n }},
		{"properties", `{"a":0,"b":1}`, `({a:0,b:1})`, 2, func(l *ValueLimits, n int) { l.Properties = n }},
	} {
		t.Run(r.name, func(t *testing.T) {
			for _, n := range []int{r.bound, r.bound - 1} {
				l := transportLimits()
				r.set(&l, n)
				_, e := decodeSnapshot(context.Background(), r.text, l)
				_, de := decodeValue(context.Background(), r.text, l)
				vm, _ := transportVM(t, l)
				_, je := vm.Eval("capture("+r.expr+")", 0)
				_, sourceErr := vm.Eval("testEncode("+r.expr+")", 0)
				if n == r.bound {
					if e != nil || de != nil || je != nil || sourceErr != nil {
						t.Fatalf("boundary: %v %v %v", e, de, je)
					}
				} else if e == nil || de == nil || je == nil || sourceErr == nil {
					t.Fatalf("over: %v %v %v", e, de, je)
				}
			}
		})
	}
	t.Run("work", func(t *testing.T) {
		l := transportLimits()
		l.Work = 5
		if _, e := decodeSnapshot(context.Background(), "null", l); e != nil {
			t.Fatal(e)
		}
		l.Work = 4
		if _, e := decodeSnapshot(context.Background(), "null", l); e == nil {
			t.Fatal("work accepted")
		}
		l.Work = 3
		vm, _ := transportVM(t, l)
		if _, e := vm.Eval(`testEncode("ab")`, 0); e != nil {
			t.Fatal(e)
		}
		l.Work = 2
		vm, _ = transportVM(t, l)
		if _, e := vm.Eval(`testEncode("ab")`, 0); e == nil {
			t.Fatal("JS work accepted")
		}
	})
}
func TestTransportVerifyNoWholeValueCopy(t *testing.T) {
	text := `"` + strings.Repeat("x", 1<<20) + `"`
	l := transportLimits()
	if _, e := decodeSnapshot(context.Background(), text, l); e != nil {
		t.Fatal(e)
	}
	measure := func(f func()) uint64 {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		f()
		runtime.ReadMemStats(&b)
		return b.TotalAlloc - a.TotalAlloc
	}
	var err error
	allocated := measure(func() { _, err = decodeSnapshot(context.Background(), text, l) })
	if err != nil || allocated >= 256<<10 {
		t.Fatalf("verification allocation %d: %v", allocated, err)
	}
	var retained []byte
	control := measure(func() { retained = []byte(text); retained[0] = 'x' })
	runtime.KeepAlive(retained)
	if control <= 256<<10 {
		t.Fatalf("invalid positive control %d", control)
	}
	t.Logf("verify=%d positive-control=%d", allocated, control)
}
func TestTransportTampering(t *testing.T) {
	vm, s := transportVM(t, transportLimits())
	_, e := vm.Eval(`JSON.stringify=()=>"null";JSON.parse=()=>null;Object.keys=()=>[];Reflect.ownKeys=()=>[];Object.getOwnPropertyDescriptor=()=>({value:null});Object.getPrototypeOf=()=>null;Object.freeze=x=>x;Array.isArray=()=>false;Array.prototype.push=()=>{};Array.prototype.join=()=>"null";Number.isFinite=()=>true;String.prototype.charCodeAt=()=>0;capture({a:[1,"é"]})`, 0)
	if e != nil {
		t.Fatal(e)
	}
	if s.encoded != `{"a":[1,"é"]}` {
		t.Fatal(s.encoded)
	}
	if _, e = vm.Call("captureParsed", s.encoded); e != nil || s.encoded != `{"a":[1,"é"]}` {
		t.Fatalf("captured parse/freeze changed: %s %v", s.encoded, e)
	}
	if _, e = vm.Eval("capture(NaN)", 0); e == nil {
		t.Fatal("finite guard tampered")
	}
}
func TestTransportFactoryIndependentLimits(t *testing.T) {
	vm, _ := transportVM(t, transportLimits())
	_, e := vm.Eval(`(()=>{const factory=`+transportSource+`;const wide={Bytes:100,Depth:10,Nodes:10,Properties:10,Items:10,Work:100};const narrow={...wide,Bytes:3};const a=factory(wide),b=factory(narrow);narrow.Bytes=100;let refused=false;try{b.encode("abc")}catch{refused=true}if(!refused||a.encode("abc")!=='"abc"')throw Error("isolation");for(const key of ["Depth","Nodes"]){const l={...wide,[key]:1};const c=factory(l);let failed=false;try{c.encode([0])}catch{failed=true}if(!failed||a.encode([0])!=="[0]")throw Error(key)};try{b.encode=()=>"null"}catch{};JSON.stringify=()=>"null";if(a.encode(1)!=="1")throw Error("tamper")})()`, 0)
	if e != nil {
		t.Fatal(e)
	}
}
func TestTransportProxyInterrupted(t *testing.T) {
	vm, _ := transportVM(t, transportLimits())
	if _, e := vm.Eval(`capture(new Proxy({}, {ownKeys(){while(true){}}}))`, 0); e == nil {
		t.Fatal("infinite trap completed")
	}
}
func TestTransportEscapedByteBound(t *testing.T) {
	l := transportLimits()
	l.Bytes = 8
	vm, _ := transportVM(t, l)
	if _, e := vm.Eval(`capture("\n".repeat(100000))`, 0); e == nil {
		t.Fatal("oversized escapes accepted")
	}
}

// An inherited "value" on descriptor objects must not disguise an accessor.
func TestTransportDescriptorPoisoning(t *testing.T) {
	vm, _ := transportVM(t, transportLimits())
	v, e := vm.Eval(`Object.prototype.value=7;globalThis.calls=0;let refused=false;try{testEncode({get x(){calls++;return 1}})}catch{refused=true};refused&&calls===0`, 0)
	if e != nil || v != true {
		t.Fatalf("accessor accepted under descriptor poisoning: %v %v", v, e)
	}
}

func TestTransportDescriptorGlobalsTampering(t *testing.T) {
	vm, s := transportVM(t, transportLimits())
	_, e := vm.Eval(`Object.prototype.get=()=>9;Object.prototype.set=()=>{};capture({a:1})`, 0)
	if e != nil || s.encoded != `{"a":1}` {
		t.Fatalf("descriptor globals changed encoding: %s %v", s.encoded, e)
	}
}

func TestTransportArrayKeyWork(t *testing.T) {
	for _, work := range []int{11, 10} {
		l := transportLimits()
		l.Work = work
		vm, _ := transportVM(t, l)
		_, e := vm.Eval(`testEncode([0])`, 0)
		if work == 11 && e != nil {
			t.Fatal(e)
		}
		if work == 10 && e == nil {
			t.Fatal("array property key code units not charged")
		}
	}
}

func TestTransportFactoryAfterTampering(t *testing.T) {
	vm, _ := transportVM(t, transportLimits())
	_, e := vm.Eval(`(()=>{const factory=`+transportSource+`;Array.prototype[Symbol.iterator]=function(){throw Error("tampered iterator")};Set.prototype.has=()=>true;Set.prototype.add=()=>{};Set.prototype.delete=()=>{};Object.defineProperty=()=>{throw Error("tampered define")};Object.prototype.hasOwnProperty=()=>false;const codec=factory({Bytes:100,Depth:10,Nodes:10,Properties:10,Items:10,Work:100});if(codec.encode({x:1})!=='{"x":1}')throw Error("tampered factory")})()`, 0)
	if e != nil {
		t.Fatal(e)
	}
}

// Fixed VM limits, not a timing ratio, expose per-code-unit chunk amplification.
func TestTransportLargeStrings(t *testing.T) {
	for _, row := range []struct{ name, text string }{
		{"unescaped_run", strings.Repeat("x", 256<<10)},
		{"unicode_escape_boundary", strings.Repeat("x", 4095) + "😀é\n\"\\" + strings.Repeat("y", 256<<10)},
		{"chunk_boundary", strings.Repeat("x", 4096)},
		{"chunk_boundary_plus_one", strings.Repeat("x", 4097)},
		{"escaped_runs", strings.Repeat("\n", 32<<10)},
	} {
		t.Run(row.name, func(t *testing.T) {
			vm, s := transportVM(t, transportLimits())
			if e := vm.SetEvalTimeout(transportLargeFixtureTimeout); e != nil {
				t.Fatal(e)
			}
			// Pass strings directly across the bridge; do not interpolate large source.
			if _, e := vm.Call("capture", row.text); e != nil {
				t.Fatalf("legal string failed under 8MiB/%s: %v", transportLargeFixtureTimeout, e)
			}
			v, e := decodeValue(context.Background(), s.encoded, transportLimits())
			if e != nil || v != row.text {
				t.Fatalf("roundtrip mismatch: %v", e)
			}
			var parsed string
			if e = json.Unmarshal([]byte(s.encoded), &parsed); e != nil || parsed != row.text {
				t.Fatalf("JSON mismatch: %v", e)
			}
		})
	}
}

func TestTransportEarlyByteRefusal(t *testing.T) {
	l := transportLimits()
	l.Bytes = 4096
	vm, _ := transportVM(t, l)
	for _, row := range []struct{ name, expr string }{
		{"unescaped_boundary_plus_one", `"x".repeat(4095)`},
		{"escape_heavy", `"\n".repeat(256*1024)`},
	} {
		t.Run(row.name, func(t *testing.T) {
			v, e := vm.Eval(`(()=>{try{testEncode(`+row.expr+`);return "accepted"}catch(e){return e.code}})()`, 0)
			if e != nil || v != "INVALID_VALUE" {
				t.Fatalf("wanted exact bounded refusal, got %v / %v", v, e)
			}
		})
	}
}

func TestTransportByteFailureProvenance(t *testing.T) {
	vm, _ := transportVM(t, ValueLimits{Bytes: 8, Depth: 16, Nodes: 100, Properties: 100, Items: 100, Work: 1000})
	// An independent captured codec receives the same finite policy.
	factory, err := vm.EvalValue(`(`+transportSource+`)({Bytes:8,Depth:16,Nodes:100,Properties:100,Items:100,Work:1000})`, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer factory.Free()
	if err = vm.RegisterFunc("__codecFixture", func() quickjs.Value { return factory.Dup() }, false); err != nil {
		t.Fatal(err)
	}
	got, err := vm.Eval(`(()=>{const c=__codecFixture();let size,unsupported;try{c.encode("1234567")}catch(e){size=[e.code,Object.getOwnPropertyDescriptor(e,"reason").value,c.isByteLimitError(e)]}try{c.encode(NaN)}catch(e){unsupported=[e.code,c.isByteLimitError(e)]}return JSON.stringify({size,unsupported,spoof:c.isByteLimitError({reason:"bytes"})});})()`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"size":["INVALID_VALUE","bytes",true],"unsupported":["INVALID_VALUE",false],"spoof":false}` {
		t.Fatalf("provenance: %v", got)
	}
}

// Deleting the negative-zero encoding arm loses its sign at both boundaries.
func TestTransportNegativeZero(t *testing.T) {
	for _, expr := range []string{`-0`, `[-0,0]`, `({n:-0,p:0})`} {
		t.Run(expr, func(t *testing.T) {
			vm, s := transportVM(t, transportLimits())
			if _, err := vm.Eval(`capture(`+expr+`)`, 0); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{`-0`: `-0`, `[-0,0]`: `[-0,0]`, `({n:-0,p:0})`: `{"n":-0,"p":0}`}[expr]
			if s.encoded != want {
				t.Fatalf("encoded=%q want=%q", s.encoded, want)
			}
			v, err := decodeValue(context.Background(), s.encoded, transportLimits())
			if err != nil {
				t.Fatal(err)
			}
			var n float64
			switch x := v.(type) {
			case float64:
				n = x
			case []any:
				n = x[0].(float64)
			case map[string]any:
				n = x["n"].(float64)
			}
			if !math.Signbit(n) {
				t.Fatal("host lost negative zero")
			}
			text, _ := json.Marshal(s.encoded)
			check := `Object.is(v,-0)`
			if expr == `[-0,0]` {
				check = `Object.is(v[0],-0)&&Object.is(v[1],0)&&Object.isFrozen(v)`
			}
			if expr == `({n:-0,p:0})` {
				check = `Object.is(v.n,-0)&&Object.is(v.p,0)&&Object.isFrozen(v)`
			}
			got, err := vm.Eval(`(()=>{const v=parseState(`+string(text)+`);return `+check+`;})()`, 0)
			if err != nil || got != true {
				t.Fatalf("parseFrozen=%v err=%v", got, err)
			}
		})
	}
}

// Legal record-heavy state must fit under the
// normal 8 MiB / one-second codec VM bounds (also pins own __proto__ data).
func TestTransportStrictOrdinaryRecords(t *testing.T) {
	vm, s := transportVM(t, transportLimits())
	if err := vm.SetEvalTimeout(transportLargeFixtureTimeout); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := vm.Eval(`capture(Array.from({length:1000},(_,i)=>JSON.parse('{"__proto__":null,"n":'+i+'}')))`, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("1000 ordinary records: %s, encoded bytes=%d", time.Since(start), len(s.encoded))
	v, err := decodeValue(context.Background(), s.encoded, transportLimits())
	if err != nil || len(v.([]any)) != 1000 {
		t.Fatalf("decode err=%v", err)
	}
}

func TestTransportStrictManyEmptyRecords(t *testing.T) {
	vm, _ := transportVM(t, transportLimits())
	if err := vm.SetEvalTimeout(transportLargeFixtureTimeout); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := vm.Eval(`capture(Array.from({length:9000},()=>({})))`, 0)
	t.Logf("9000 empty records: %s", time.Since(start))
	if err != nil {
		t.Fatal(err)
	}
}

// Hidden Map entries are deliberately not represented by visible-field transport.
func TestTransportOwnFieldProjectionLimitation(t *testing.T) {
	for _, proto := range []string{`Object.prototype`, `null`} {
		t.Run(proto, func(t *testing.T) {
			s, err := captureTransport(t, `(()=>{const v=new Map([["hidden",99]]);v.visible=7;Object.setPrototypeOf(v,`+proto+`);return v})()`)
			if err != nil || s.encoded != `{"visible":7}` {
				t.Fatalf("projection=%q err=%v", s.encoded, err)
			}
		})
	}
}
