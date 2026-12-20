package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/nickethier/agentkit/core"
)

type decisionFunc func(context.Context, core.DecisionInput) (core.DecisionResult, error)

func (f decisionFunc) Decide(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
	return f(ctx, in)
}

func decisionFixture(t *testing.T) (json.RawMessage, core.DecisionResult) {
	t.Helper()
	b, err := os.ReadFile("../../core/testdata/decisions-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Input  json.RawMessage
		Result core.DecisionResult
	}
	if err = json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f.Input, f.Result
}
func TestClassifyInstallation(t *testing.T) {
	disabled := newTool(t, Options{})
	out, err := execute(t, context.Background(), disabled, `return typeof classify;`)
	if err != nil || !strings.HasSuffix(out, "\nundefined") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if disabled.Description() != buildDescription(DefaultName, nil, DefaultInlineBudget) {
		t.Fatal("disabled description changed")
	}
	enabled := newTool(t, Options{Decider: decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		return core.DecisionResult{}, nil
	})})
	out, err = execute(t, context.Background(), enabled, `return typeof classify;`)
	if err != nil || !strings.HasSuffix(out, "\nfunction") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}
func TestClassifyFixture(t *testing.T) {
	raw, result := decisionFixture(t)
	quoted, err := json.Marshal(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		if _, ok := in.Questions["__proto__"]; !ok {
			t.Error("proto question lost")
		}
		if _, ok := in.Questions["constructor"]; !ok {
			t.Error("constructor question lost")
		}
		if !strings.Contains(string(mustDecisionJSON(t, in.State)), `"large":"9007199254740993"`) || !strings.Contains(string(mustDecisionJSON(t, in.State)), `"n":9007199254740992`) {
			t.Errorf("state=%s", in.State)
		}
		return result, nil
	})
	code := `const q=JSON.parse(` + string(quoted) + `); const own=(o,k)=>Object.prototype.hasOwnProperty.call(o,k);
 if (!own(q.questions,"__proto__")||!own(q.questions,"constructor")) throw Error("question IDs lost");
 if(q.state.large!=="9007199254740993"||q.state.nested[0].n!==9007199254740992) throw Error("precision");
 const p=classify(q); if(typeof p.then!=="function"||typeof p.catch!=="function")throw Error("not Promise");
 const r=await p; if(!own(r.answers,"__proto__")||!own(r.answers,"constructor"))throw Error("answer IDs lost"); return r;`
	out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), code)
	if err != nil {
		t.Fatal(err)
	}
	var got core.DecisionResult
	_, body, _ := strings.Cut(out, "\n")
	if err = json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "reported-model" || got.ID == nil || *got.ID != "response-1" || got.Usage.InputTokens != 20 || got.Usage.OutputTokens != 5 || got.Provider != nil || got.Usage.Cost != nil {
		t.Fatalf("result=%s", body)
	}
	if strings.Contains(body, "confidence") || !strings.Contains(body, `"noul":0`) {
		t.Fatalf("result=%s", body)
	}
}
func TestClassifyCaughtBackendError(t *testing.T) {
	d := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		return core.DecisionResult{Usage: &core.DecisionUsage{InputTokens: 2, OutputTokens: 1}}, errors.New("SECRET_BACKEND_BODY")
	})
	out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), `const q={state:"synthetic",questions:{review:{type:"noul",instructions:"Review?"}}};const rs=await Promise.allSettled([classify(q)]); return [rs[0].status,rs[0].reason instanceof Error,rs[0].reason.message];`)
	if err != nil || !strings.HasSuffix(out, "\n"+`["rejected",true,"classification failed"]`) {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if strings.Contains(out, "SECRET_BACKEND_BODY") {
		t.Fatal("backend leaked")
	}
}

const simpleQuestion = `const q={state:"synthetic",questions:{review:{type:"noul",instructions:"Review?"}}};`

func simpleResult(in core.DecisionInput) core.DecisionResult {
	answers := map[string]core.DecisionAnswer{}
	for id := range in.Questions {
		answers[id] = &core.NoulAnswer{Noul: 0}
	}
	return core.DecisionResult{Model: "test-model", Answers: answers, Usage: &core.DecisionUsage{InputTokens: 2, OutputTokens: 1}}
}
func TestClassifyRejectsInvalidInput(t *testing.T) {
	cases := []string{`null`, `{}`, `{state:null,questions:{review:{type:"noul",instructions:"?"}}}`, `{state:1,questions:{review:{type:"noul",instructions:"?"}}}`, `{state:true,questions:{review:{type:"noul",instructions:"?"}}}`, `{state:"s",questions:null}`, `{state:"s",questions:[]}`, `{state:"s",questions:{x:{type:"bool",instructions:"?"}}}`, `{state:"s",questions:{x:{type:"noul"}}}`, `{state:"s",questions:{x:{type:"noul",instructions:null}}}`, `{state:"s",questions:{x:{type:"noul",instructions:3}}}`, `{state:"s",questions:{x:{type:"choice",instructions:"?",criteria:{}}}}`, `{state:"s",questions:{x:{type:"score",instructions:"?",criteria:[]}}}`}
	for _, key := range []string{"model", "provider", "session_id", "trace", "user", "questons"} {
		cases = append(cases, `{state:"s",questions:{x:{type:"noul",instructions:"?"}},`+key+`:"bad"}`)
	}
	for _, key := range []string{"model", "provider", "session_id", "trace", "user", "instruction"} {
		cases = append(cases, `{state:"s",questions:{x:{type:"noul",instructions:"?",`+key+`:"bad"}}}`)
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				if string(mustDecisionJSON(t, in.State)) != `"synthetic"` {
					t.Error("invalid input reached backend")
				}
				return simpleResult(in), nil
			})
			code := simpleQuestion + `let reason;try{await classify(` + input + `);}catch(e){reason=e;}const ok=await classify(q);return [reason instanceof Error,reason&&reason.message,ok.model==="test-model"];`
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxCalls: 1}}), code)
			if err != nil || !strings.HasSuffix(out, "\n"+`[true,"invalid classification input",true]`) {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
}
func TestClassifyRejectsUnsupportedSerialization(t *testing.T) {
	for _, input := range []string{`undefined`, `1n`, `()=>1`, `(()=>{const x={};x.x=x;return x})()`} {
		t.Run(input, func(t *testing.T) {
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				if string(mustDecisionJSON(t, in.State)) != `"synthetic"` {
					t.Error("unserializable input reached backend")
				}
				return simpleResult(in), nil
			})
			code := simpleQuestion + `let reason;try{await classify(` + input + `);}catch(e){reason=e;}const ok=await classify(q);return [reason instanceof TypeError,ok.model==="test-model"];`
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxCalls: 1}}), code)
			if err != nil || !strings.HasSuffix(out, "\n"+`[true,true]`) {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
}
func TestClassifyRejectsInvalidResult(t *testing.T) {
	raw, valid := decisionFixture(t)
	quoted, _ := json.Marshal(string(raw))
	cases := map[string]func(*core.DecisionResult){
		"missing":        func(r *core.DecisionResult) { delete(r.Answers, "review") },
		"extra":          func(r *core.DecisionResult) { r.Answers["extra"] = &core.NoulAnswer{} },
		"variant":        func(r *core.DecisionResult) { r.Answers["review"] = &core.ScoreAnswer{} },
		"score":          func(r *core.DecisionResult) { r.Answers["constructor"].(*core.ScoreAnswer).Score = 0 },
		"distribution":   func(r *core.DecisionResult) { r.Answers["__proto__"].(*core.ChoiceAnswer).Probabilities["other"] = 0 },
		"usage":          func(r *core.DecisionResult) { r.Usage = nil },
		"negative usage": func(r *core.DecisionResult) { r.Usage.InputTokens = -1 },
	}
	b, _ := json.Marshal(valid)
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var r core.DecisionResult
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatal(err)
			}
			change(&r)
			d := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) { return r, nil })
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), `try {await classify(JSON.parse(`+string(quoted)+`));return "accepted";}catch(e){return e.message;}`)
			if err != nil || !strings.HasSuffix(out, "\ninvalid classification result") {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
}

func TestClassifyInputLimits(t *testing.T) {
	for _, n := range []int{1 << 20, (1 << 20) + 1} {
		t.Run("bytes"+fmt.Sprint(n), func(t *testing.T) {
			base := `{"state":"","questions":{"review":{"type":"noul","instructions":"?"}}}`
			raw := strings.Replace(base, `"state":""`, `"state":"`+strings.Repeat("x", n-len(base))+`"`, 1)
			quoted, _ := json.Marshal(raw)
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				if n > 1<<20 {
					t.Error("oversize reached backend")
				}
				return simpleResult(in), nil
			})
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), `try {await classify(JSON.parse(`+string(quoted)+`));return "ok";}catch(e){return e.message;}`)
			want := "ok"
			if n > 1<<20 {
				want = "classification input exceeds limit"
			}
			if err != nil || !strings.HasSuffix(out, "\n"+want) {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
	for _, n := range []int{0, 32, 33} {
		t.Run("questions"+fmt.Sprint(n), func(t *testing.T) {
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				if n == 0 || n > 32 {
					t.Error("question limit reached backend")
				}
				return simpleResult(in), nil
			})
			code := `const questions={};for(let i=0;i<` + fmt.Sprint(n) + `;i++)questions[i]={type:"noul",instructions:"?"};try{await classify({state:"s",questions});return "ok";}catch(e){return e.message;}`
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), code)
			want := "ok"
			if n == 0 || n > 32 {
				want = "classification question limit exceeded"
			}
			if err != nil || !strings.HasSuffix(out, "\n"+want) {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
}
func TestClassifyResultLimit(t *testing.T) {
	for _, n := range []int{2 << 20, (2 << 20) + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				r := simpleResult(in)
				id := ""
				r.ID = &id
				b, err := json.Marshal(r)
				if err != nil {
					t.Error(err)
				}
				id = strings.Repeat("x", n-len(b))
				return r, nil
			})
			out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), simpleQuestion+`try{const r=await classify(q);return r.id.length;}catch(e){return e.message;}`)
			if err != nil {
				t.Fatal(err)
			}
			if n > 2<<20 {
				if !strings.HasSuffix(out, "\nclassification result exceeds limit") {
					t.Fatal(out)
				}
			} else if !strings.HasSuffix(out, "\n2097031") {
				t.Fatal(out)
			}
		})
	}
}
func TestClassifyAdmissionBudget(t *testing.T) {
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return simpleResult(in), nil
	})
	out, err := execute(t, context.Background(), newTool(t, Options{Decider: d}), simpleQuestion+`for(let i=0;i<64;i++)await classify(q);try{await classify(q);return "accepted";}catch(e){return e.message;}`)
	if err != nil || !strings.HasSuffix(out, "\nclassification call limit exceeded") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func mustDecisionJSON(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
