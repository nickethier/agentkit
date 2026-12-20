package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickethier/agentkit/core"
)

// Every barrier is deadline-bounded and cleanup releases context-ignoring calls.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func await[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("barrier deadline")
		var zero T
		return zero
	}
}
func TestClassifySchedulingNoHeadOfLineBlocking(t *testing.T) {
	ctx := testContext(t)
	release, free := safeBarrier(t)
	started := make(chan string, 3)
	toolDone := make(chan struct{}, 1)
	toolSettled := make(chan struct{}, 1)
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		id, _ := in.State.(string)
		started <- id
		if id == "C1" {
			<-release
		}
		return simpleResult(in), nil
	})
	tool := core.NewTool("T1", "barrier", func(context.Context, noArgs) (string, error) { toolDone <- struct{}{}; return `"T1"`, nil })
	settled := core.NewTool("settled", "Confirms Promise settlement.", func(context.Context, noArgs) (string, error) {
		toolSettled <- struct{}{}
		return `"ok"`, nil
	})
	cm := newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1}}, tool, settled)
	done := make(chan error, 1)
	go func() {
		out, err := execute(t, ctx, cm, `const q=id=>({state:id,questions:{review:{type:"noul",instructions:"?"}}});const c1=classify(q("C1"));const c2=classify(q("C2"));const t1=tools.T1({});await t1;await tools.settled({});await Promise.all([c1,c2]);return "done";`)
		if err == nil && !strings.HasSuffix(out, "\ndone") {
			err = fmt.Errorf("out=%q", out)
		}
		done <- err
	}()
	if got := await(t, ctx, started); got != "C1" {
		t.Fatalf("first=%s", got)
	}
	await(t, ctx, toolDone)
	await(t, ctx, toolSettled)
	select {
	case id := <-started:
		t.Fatalf("class sublimit bypassed: %s", id)
	default:
	}
	free() // release once

	if err := await(t, ctx, done); err != nil {
		t.Fatal(err)
	}
}
func TestClassifyPerKindFIFO(t *testing.T) {
	// The actual selector pins admission ordering without confusing goroutine arrival order.
	s := &scriptState{callCtx: context.Background(), opts: Options{ClassificationLimits: ClassificationLimits{MaxActive: 1}}, classificationActive: 1, queue: []queuedCall{{id: 1, kind: classificationCall}, {id: 2, kind: toolCall}, {id: 3, kind: classificationCall}, {id: 4, kind: toolCall}}}
	if i := s.nextEligible(); i != 1 {
		t.Fatalf("blocked class must select first tool, index=%d", i)
	}
	s.classificationActive = 0
	if i := s.nextEligible(); i != 0 {
		t.Fatalf("first class overtaken index=%d", i)
	}
	s.inFlight = 16
	if i := s.nextEligible(); i != -1 {
		t.Fatalf("global saturated index=%d", i)
	}
}
func TestClassifyGlobalActiveLimit(t *testing.T) {
	ctx := testContext(t)
	release, free := safeBarrier(t)
	classStarts := make(chan struct{}, 100)
	toolStarts := make(chan struct{}, 100)
	toolTokens := make(chan struct{}, 1)
	var active, peak atomic.Int32
	enter := func() {
		n := active.Add(1)
		for p := peak.Load(); n > p; p = peak.Load() {
			if peak.CompareAndSwap(p, n) {
				break
			}
		}
	}
	d := decisionFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		enter()
		defer active.Add(-1)
		classStarts <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return simpleResult(in), nil
	})
	tool := core.NewTool("block", "barrier", func(ctx context.Context, _ noArgs) (string, error) {
		enter()
		defer active.Add(-1)
		toolStarts <- struct{}{}
		select {
		case <-toolTokens:
		case <-release:
		case <-ctx.Done():
		}
		return `"ok"`, nil
	})
	cm := newTool(t, Options{Decider: d}, tool)
	done := make(chan error, 1)
	go func() {
		_, err := execute(t, ctx, cm, simpleQuestion+`await Promise.all([...Array.from({length:5},()=>classify(q)),...Array.from({length:13},()=>tools.block({}))]);`)
		done <- err
	}()
	for i := 0; i < 4; i++ {
		await(t, ctx, classStarts)
	}
	for i := 0; i < 12; i++ {
		await(t, ctx, toolStarts)
	}
	select {
	case <-classStarts:
		t.Fatal("fifth class dispatched")
	default:
	}
	select {
	case <-toolStarts:
		t.Fatal("seventeenth operation dispatched")
	default:
	}
	if peak.Load() != 16 {
		t.Fatalf("peak=%d", peak.Load())
	}
	toolTokens <- struct{}{}
	await(t, ctx, toolStarts)
	select {
	case <-classStarts:
		t.Fatal("class cap freed by tool delivery")
	default:
	}
	free()
	if err := await(t, ctx, done); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 16 {
		t.Fatalf("final peak=%d", peak.Load())
	}
}
func safeBarrier(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(free)
	return ch, free
}
func TestClassifyQueuedAdmissionBudget(t *testing.T) {
	ctx := testContext(t)
	release, free := safeBarrier(t)
	started := make(chan struct{}, 3)
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		started <- struct{}{}
		<-release
		return simpleResult(in), nil
	})
	done := make(chan string, 1)
	go func() {
		out, err := execute(t, ctx, newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1, MaxCalls: 2}}), simpleQuestion+`const p=[classify(q),classify(q),classify(q)];const r=await Promise.allSettled(p);return r.map(x=>x.status==="fulfilled"?"ok":x.reason.message);`)
		if err != nil {
			out = err.Error()
		}
		done <- out
	}()
	await(t, ctx, started)
	select {
	case <-started:
		t.Fatal("second dispatched before release")
	default:
	}
	free()
	out := await(t, ctx, done)
	if !strings.HasSuffix(out, "\n"+`["ok","ok","classification call limit exceeded"]`) {
		t.Fatal(out)
	}
}
func TestClassifyPendingLimit(t *testing.T) {
	for _, classes := range []int{0, 64} {
		t.Run(fmt.Sprint(classes), func(t *testing.T) {
			ctx := testContext(t)
			release, free := safeBarrier(t)
			ready := make(chan struct{}, 1)
			var calls atomic.Int32
			d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				calls.Add(1)
				<-release
				return simpleResult(in), nil
			})
			tool := core.NewTool("block", "barrier", func(context.Context, noArgs) (string, error) {
				calls.Add(1)
				select {
				case ready <- struct{}{}:
				default:
				}
				<-release
				return `"ok"`, nil
			})
			cm := newTool(t, Options{Decider: d}, tool)
			done := make(chan string, 1)
			code := simpleQuestion + fmt.Sprintf(`const p=[];for(let i=0;i<%d;i++)p.push(classify(q));for(let i=0;i<%d;i++)p.push(tools.block({}));const overflow=await Promise.allSettled([tools.block({}),classify(q)]);text(overflow.map(x=>x.reason.message));await Promise.all(p);return "done";`, classes, 1024-classes)
			go func() {
				out, err := execute(t, ctx, cm, code)
				if err != nil {
					out = err.Error()
				}
				done <- out
			}()
			await(t, ctx, ready)
			free()
			out := await(t, ctx, done)
			if !strings.Contains(out, `["too many calls pending (limit 1024)","too many calls pending (limit 1024)"]`) {
				t.Fatal(out)
			}
			if calls.Load() != 1024 {
				t.Fatalf("starts=%d", calls.Load())
			}
		})
	}
}

func TestClassifyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(testContext(t))
	started := make(chan struct{}, 1)
	observed := make(chan struct{}, 1)
	var calls atomic.Int32
	d := decisionFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		calls.Add(1)
		started <- struct{}{}
		<-ctx.Done()
		observed <- struct{}{}
		return simpleResult(in), ctx.Err()
	})
	cm := newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1}})
	done := make(chan error, 1)
	go func() {
		_, err := execute(t, ctx, cm, simpleQuestion+`await Promise.all([classify(q),classify(q),classify(q)]);`)
		done <- err
	}()
	await(t, ctx, started)
	cancel()
	await(t, testContext(t), observed)
	err := await(t, testContext(t), done)
	if err == nil || !strings.Contains(err.Error(), "script cancelled") {
		t.Fatalf("err=%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("starts=%d", calls.Load())
	}
}
func TestClassifyTermination(t *testing.T) {
	for _, end := range []string{`return "done";`, `exit();`, `throw Error("done");`} {
		t.Run(end, func(t *testing.T) {
			ctx := testContext(t)
			release, free := safeBarrier(t)
			started := make(chan context.Context, 1)
			cancelled := make(chan struct{}, 1)
			var calls atomic.Int32
			d := decisionFunc(func(callCtx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
				calls.Add(1)
				started <- callCtx
				select {
				case <-callCtx.Done():
					cancelled <- struct{}{}
				case <-release:
				}
				return simpleResult(in), nil
			})
			out, err := execute(t, ctx, newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1}}), simpleQuestion+`for(let i=0;i<8;i++)classify(q);`+end)
			if strings.HasPrefix(end, "throw") {
				if err == nil || !strings.Contains(err.Error(), "done") {
					t.Fatalf("out=%s err=%v", out, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			activeCtx := await(t, ctx, started)
			if activeCtx.Err() == nil {
				t.Fatal("active classification not cancelled at script termination")
			}
			await(t, ctx, cancelled)
			free()
			if calls.Load() != 1 {
				t.Fatalf("queued starts=%d", calls.Load())
			}
		})
	}
}
func TestClassifyPreDispatchCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &scriptState{callCtx: ctx, opts: Options{ClassificationLimits: ClassificationLimits{MaxActive: 1}}, queue: []queuedCall{{kind: toolCall}}}
	if s.nextEligible() != -1 {
		t.Fatal("dispatch after cancellation")
	}
}
func TestClassifyPreDispatchSettlement(t *testing.T) {
	s := &scriptState{callCtx: context.Background(), settled: true, opts: Options{ClassificationLimits: ClassificationLimits{MaxActive: 1}}, queue: []queuedCall{{kind: toolCall}}}
	if s.nextEligible() != -1 {
		t.Fatal("dispatch after settlement")
	}
}
func TestClassifyWrapperAccounting(t *testing.T) {
	// Wrapper records before bridge sees an error; JS catches it without printing usage.
	ctx := testContext(t)
	recorded := make(chan core.DecisionUsage, 2)
	d := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		r := core.DecisionResult{Usage: &core.DecisionUsage{InputTokens: 7, OutputTokens: 3}}
		recorded <- *r.Usage
		return r, fmt.Errorf("private backend")
	})
	out, err := execute(t, ctx, newTool(t, Options{Decider: d}), simpleQuestion+`try{await classify(q);}catch(e){}return "done";`)
	if err != nil || !strings.HasSuffix(out, "\ndone") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	usage := await(t, ctx, recorded)
	if usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Fatal(usage)
	}
	// Context-ignoring backend can finish and account after Execute returns safely.
	release, free := safeBarrier(t)
	started := make(chan struct{}, 1)
	late := decisionFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		started <- struct{}{}
		<-release
		r := simpleResult(in)
		recorded <- *r.Usage
		return r, ctx.Err()
	})
	out, err = execute(t, ctx, newTool(t, Options{Decider: late}), simpleQuestion+`classify(q);return "done";`)
	if err != nil || !strings.HasSuffix(out, "\ndone") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	await(t, ctx, started)
	free()
	usage = await(t, ctx, recorded)
	if usage.InputTokens != 2 || usage.OutputTokens != 1 {
		t.Fatal(usage)
	}
}

func TestClassifyPerKindFIFORealVM(t *testing.T) {
	ctx := testContext(t)
	slots := make(chan struct{}, 16)
	starts := make(chan string, 24)
	c1, freeC1 := safeBarrier(t)
	c2, freeC2 := safeBarrier(t)
	t1, freeT1 := safeBarrier(t)
	t2, freeT2 := safeBarrier(t)
	tool := core.NewTool("ordered", "ordering", func(ctx context.Context, in struct {
		ID string `json:"id"`
	}) (string, error) {
		starts <- in.ID
		var gate <-chan struct{}
		switch in.ID {
		case "T1":
			gate = t1
		case "T2":
			gate = t2
		default:
			gate = slots
		}
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return `"ok"`, nil
	})
	d := decisionFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		id, _ := in.State.(string)
		starts <- id
		gate := c1
		if id == "C2" {
			gate = c2
		}
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return simpleResult(in), nil
	})
	cm := newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1}}, tool)
	done := make(chan error, 1)
	go func() {
		_, err := execute(t, ctx, cm, `const p=Array.from({length:16},()=>tools.ordered({id:"slot"}));const q=id=>({state:id,questions:{review:{type:"noul",instructions:"?"}}});p.push(classify(q("C1")),tools.ordered({id:"T1"}),classify(q("C2")),tools.ordered({id:"T2"}));await Promise.all(p);`)
		done <- err
	}()
	for i := 0; i < 16; i++ {
		if got := await(t, ctx, starts); got != "slot" {
			t.Fatalf("early=%s", got)
		}
	}
	slots <- struct{}{}
	if got := await(t, ctx, starts); got != "C1" {
		t.Fatalf("first=%s", got)
	}
	slots <- struct{}{}
	if got := await(t, ctx, starts); got != "T1" {
		t.Fatalf("second=%s", got)
	}
	freeC1()
	if got := await(t, ctx, starts); got != "C2" {
		t.Fatalf("third=%s", got)
	}
	freeT1()
	if got := await(t, ctx, starts); got != "T2" {
		t.Fatalf("fourth=%s", got)
	}
	for i := 0; i < 14; i++ {
		slots <- struct{}{}
	}
	freeC2()
	freeT2()
	if err := await(t, ctx, done); err != nil {
		t.Fatal(err)
	}
}
func TestClassifyTightenedLimits(t *testing.T) {
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return simpleResult(in), nil
	})
	for _, tc := range []struct {
		limits     ClassificationLimits
		code, want string
	}{
		{ClassificationLimits{MaxInputBytes: 10}, simpleQuestion + `try{await classify(q);}catch(e){return e.message;}`, "classification input exceeds limit"},
		{ClassificationLimits{MaxQuestions: 1}, simpleQuestion + `q.questions.other=q.questions.review;try{await classify(q);}catch(e){return e.message;}`, "classification question limit exceeded"},
		{ClassificationLimits{MaxResultBytes: 10}, simpleQuestion + `try{await classify(q);}catch(e){return e.message;}`, "classification result exceeds limit"},
	} {
		out, err := execute(t, context.Background(), newTool(t, Options{Decider: d, ClassificationLimits: tc.limits}), tc.code)
		if err != nil || !strings.HasSuffix(out, "\n"+tc.want) {
			t.Fatalf("out=%q err=%v", out, err)
		}
	}
}
func TestClassifyInvalidDoesNotConsumeBudget(t *testing.T) {
	d := decisionFunc(func(_ context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		return simpleResult(in), nil
	})
	out, err := execute(t, context.Background(), newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxCalls: 1}}), simpleQuestion+`try{await classify({});}catch(e){}await classify(q);return "ok";`)
	if err != nil || !strings.HasSuffix(out, "\nok") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}
func TestClassifyErrorDoesNotRefundBudget(t *testing.T) {
	d := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		return core.DecisionResult{}, fmt.Errorf("backend")
	})
	out, err := execute(t, context.Background(), newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxCalls: 1}}), simpleQuestion+`try{await classify(q);}catch(e){}try{await classify(q);}catch(e){return e.message;}`)
	if err != nil || !strings.HasSuffix(out, "\nclassification call limit exceeded") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestClassifyUnprintedWrapperUsage(t *testing.T) {
	ctx := testContext(t)
	recorded := make(chan core.DecisionUsage, 1)
	accounted := make(chan struct{})
	inner := decisionFunc(func(context.Context, core.DecisionInput) (core.DecisionResult, error) {
		return core.DecisionResult{Usage: &core.DecisionUsage{InputTokens: 9, OutputTokens: 4}}, fmt.Errorf("private")
	})
	wrapper := decisionFunc(func(ctx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		r, err := inner.Decide(ctx, in)
		if r.Usage != nil {
			recorded <- *r.Usage
		}
		close(accounted)
		return r, err
	})
	tool := core.NewTool("accounted", "wait for accounting", func(ctx context.Context, _ noArgs) (string, error) {
		select {
		case <-accounted:
			return `"ok"`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	out, err := execute(t, ctx, newTool(t, Options{Decider: wrapper}, tool), simpleQuestion+`classify(q).catch(()=>{});await tools.accounted({});return "done";`)
	if err != nil || !strings.HasSuffix(out, "\ndone") || strings.Contains(out, "usage") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	u := await(t, ctx, recorded)
	if u.InputTokens != 9 || u.OutputTokens != 4 {
		t.Fatal(u)
	}
}

// TestClassifyDeadline lets the deadline pass once the first decision has
// started, so it always starts and the queued second never does.
func TestClassifyDeadline(t *testing.T) {
	ctx := newExpiringContext()
	started := make(chan struct{}, 1)
	observed := make(chan struct{}, 1)
	var calls atomic.Int32
	d := decisionFunc(func(callCtx context.Context, in core.DecisionInput) (core.DecisionResult, error) {
		calls.Add(1)
		started <- struct{}{}
		ctx.expire()
		<-callCtx.Done()
		observed <- struct{}{}
		return simpleResult(in), callCtx.Err()
	})
	_, err := execute(t, ctx, newTool(t, Options{Decider: d, ClassificationLimits: ClassificationLimits{MaxActive: 1}}), simpleQuestion+`await Promise.all([classify(q),classify(q)]);`)
	if err == nil || !strings.Contains(err.Error(), "script timed out") {
		t.Fatalf("err=%v", err)
	}
	await(t, testContext(t), started)
	await(t, testContext(t), observed)
	if calls.Load() != 1 {
		t.Fatalf("starts=%d", calls.Load())
	}
}

func TestClassifyCleanupDropsQueuedInput(t *testing.T) {
	s := &scriptState{queue: []queuedCall{{kind: classificationCall, decision: core.DecisionInput{State: json.RawMessage(`"private"`)}}}}
	s.releasePending()
	if len(s.queue) != 0 {
		t.Fatal("terminated state retains queued input")
	}
}
