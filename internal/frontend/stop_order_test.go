package frontend

import (
	"strings"
	"testing"

	"github.com/gfedyukovich/lifeline/internal/config"
	"github.com/gfedyukovich/lifeline/internal/engine"
)

// Regression tests for audit finding F7: LL1005 relates a group to the stop
// signals of the contexts its own workers use, and models deferred calls by
// when they actually run (at return, in reverse registration order).

const stopHeader = "package p\nimport (\"context\"; \"sync\")\nvar _ sync.WaitGroup\nfunc worker(ctx context.Context, wg *sync.WaitGroup) { defer wg.Done(); <-ctx.Done() }\n"

// one group, one context-using worker; body is the code after the setup.
func stopCase(body string) string {
	return stopHeader + `func f(parent context.Context, c bool) {
	ctx, cancel := context.WithCancel(parent)
	_, _ = ctx, cancel
	var wg sync.WaitGroup
` + body + "\n}\n"
}

const usesCtx = "wg.Add(1); go func() { defer wg.Done(); <-ctx.Done() }()"

func TestStopOrder_Matrix(t *testing.T) {
	cases := []struct{ name, body, want string }{
		// The audit's acceptance, one by one.
		{"explicit stop before wait stays clean", usesCtx + "; cancel(); wg.Wait()", ""},
		{"genuine wait before stop stays flagged", usesCtx + "; wg.Wait(); cancel()", "LL1005"},
		{"defer-only cancel with a plain Wait is flagged", "defer cancel(); " + usesCtx + "; wg.Wait()", "LL1005"},

		// Deferred execution order: later registration runs first.
		{"defer Wait registered before defer cancel: cancel runs first, clean", "wg.Add(1); go func() { defer wg.Done(); <-ctx.Done() }(); defer wg.Wait(); defer cancel()", ""},
		{"defer cancel registered before defer Wait: Wait runs first, flagged", "defer cancel(); wg.Add(1); go func() { defer wg.Done(); <-ctx.Done() }(); defer wg.Wait()", "LL1005"},
		{"deferred Wait with a plain cancel in the body is clean", "defer wg.Wait(); " + usesCtx + "; cancel()", ""},
		{"deferred Wait and a deferred cancel registered after it, with the worker started later", "defer wg.Wait(); defer cancel(); " + usesCtx, ""},

		// Independence: no contamination between groups and signals.
		{"an unrelated goroutine's deferred cancel does not make a finite group look late",
			"defer cancel(); go func() { <-ctx.Done() }(); wg.Add(1); go func() { defer wg.Done() }(); wg.Wait()", ""},
		{"a cancel whose context no worker of the group uses is not its signal",
			"wg.Add(1); go func() { defer wg.Done() }(); wg.Wait(); cancel()", ""},

		// More than one signal: unsafe only if every one comes after.
		{"an explicit cancel before Wait outweighs a later one", usesCtx + "; cancel(); wg.Wait(); cancel()", ""},
		{"a cancel before Wait outweighs a deferred safety net", "defer cancel(); " + usesCtx + "; cancel(); wg.Wait()", ""},
		{"a conditional cancel before Wait is not proof of a late stop", usesCtx + "; if c { cancel() }; wg.Wait(); cancel()", ""},
		{"two cancels, both after Wait", usesCtx + "; wg.Wait(); cancel(); cancel()", "LL1005"},
	}
	for _, c := range cases {
		if got := rulesOnly(findings(t, stopCase(c.body))); got != c.want {
			t.Errorf("%s: rules = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStopOrder_RequiresCancellationToComplete(t *testing.T) {
	tests := []struct{ name, worker, want string }{
		{"finite context-aware work", "if ctx.Err() != nil { return }", ""},
		{"context only forwarded to finite helper", "inspectContext(ctx)", ""},
		{"select can complete without cancellation", "select { case <-ctx.Done(): case <-ready: }", ""},
		{"optional blocking wait", "if c { <-ctx.Done() }", ""},
		{"only cancellation exits the loop", "for { select { case <-ctx.Done(): return; case <-ready: } }", "LL1005"},
		{"both branches wait on the same context", "if c { <-ctx.Done() } else { <-ctx.Done() }", "LL1005"},
		{"named helper must receive", "awaitContext(ctx)", "LL1005"},
		{"conditional helper receive", "maybeAwaitContext(ctx, c)", ""},
		{"worker can cancel", "if c { cancel() }; <-ctx.Done()", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := stopCase("ready := make(chan struct{}); close(ready); defer cancel(); "+
				"wg.Add(1); go func() { defer wg.Done(); "+tt.worker+" }(); wg.Wait()") + `
func inspectContext(ctx context.Context) { _ = ctx.Err() }
func awaitContext(ctx context.Context) { <-ctx.Done() }
func maybeAwaitContext(ctx context.Context, c bool) { if c { <-ctx.Done() } }
`
			if got := rulesOnly(findings(t, src)); got != tt.want {
				t.Fatalf("rules = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStopOrder_DoneBeforeContextWaitIsNotAJoinDependency(t *testing.T) {
	src := stopCase(`defer cancel()
	wg.Add(1)
	go func() { wg.Done(); <-ctx.Done() }()
	wg.Wait()
`)
	if got := rulesOnly(findings(t, src)); got != "" {
		t.Fatalf("rules = %q, want no findings", got)
	}
	src = stopCase(`defer cancel()
	wg.Add(1)
	go func() { <-ctx.Done(); wg.Done() }()
	wg.Wait()
`)
	if got := rulesOnly(findings(t, src)); got != "LL1005" {
		t.Fatalf("rules = %q, want LL1005", got)
	}
}

func TestStopOrder_TwoIndependentGroupsAndSignals(t *testing.T) {
	two := func(body string) string {
		return stopHeader + `func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func() { defer wg1.Done(); <-ctx1.Done() }()
	wg2.Add(1); go func() { defer wg2.Done(); <-ctx2.Done() }()
` + body + "\n}\n"
	}
	cases := []struct {
		name, body string
		wantGroups []string // the groups that must be reported
	}{
		{"each group is stopped before its own Wait", "cancel1(); wg1.Wait(); cancel2(); wg2.Wait()", nil},
		{"only the group waited before its own signal is reported", "cancel1(); wg1.Wait(); wg2.Wait(); cancel2()", []string{"wg2"}},
		{"the other group, mirrored", "wg1.Wait(); cancel1(); cancel2(); wg2.Wait()", []string{"wg1"}},
		{"a signal for one group before the other's Wait does not rescue it", "cancel2(); wg1.Wait(); cancel1(); wg2.Wait()", []string{"wg1"}},
		{"both late", "wg1.Wait(); wg2.Wait(); cancel1(); cancel2()", []string{"wg1", "wg2"}},
	}
	for _, c := range cases {
		var got []string
		for _, d := range analyzeSource(t, two(c.body)) {
			if d.RuleID != "LL1005" {
				t.Errorf("%s: unexpected %s", c.name, d.RuleID)
				continue
			}
			for _, g := range []string{"wg1", "wg2"} {
				if strings.Contains(d.Message, `"`+g+`"`) {
					got = append(got, g)
				}
			}
		}
		if strings.Join(got, ",") != strings.Join(c.wantGroups, ",") {
			t.Errorf("%s: reported groups %v, want %v", c.name, got, c.wantGroups)
		}
	}
}

func TestStopOrder_ContextsDerivedFromTheWorkersContextAreRelated(t *testing.T) {
	src := func(body string) string {
		return stopHeader + `func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	child, cancelChild := context.WithTimeout(ctx, 0)
	var wg sync.WaitGroup
	wg.Add(1); go func() { defer wg.Done(); <-child.Done() }()
` + body + "\n}\n"
	}
	cases := []struct{ name, body, want string }{
		{"both cancels after Wait", "defer cancelChild(); wg.Wait(); cancel()", "LL1005"},
		{"the parent's cancel before Wait stops the child's users too", "cancel(); wg.Wait(); cancelChild()", ""},
		{"the child's own cancel before Wait", "cancelChild(); wg.Wait(); cancel()", ""},
	}
	for _, c := range cases {
		if got := rulesOnly(findings(t, src(c.body))); got != c.want {
			t.Errorf("%s: rules = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStopOrder_WorkerShapes(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"named worker given the context: late cancel", stopHeader + `func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go worker(ctx, &wg)
	wg.Wait()
	cancel()
}`, "LL1005"},
		{"named worker given the context: early cancel", stopHeader + `func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go worker(ctx, &wg)
	cancel()
	wg.Wait()
}`, ""},
		{"WaitGroup.Go worker using the context: late cancel", stopHeader + `func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Go(func() { <-ctx.Done() })
	wg.Wait()
	cancel()
}`, "LL1005"},
		{"WaitGroup.Go worker using the context: early cancel", stopHeader + `func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Go(func() { <-ctx.Done() })
	cancel()
	wg.Wait()
}`, ""},
		{"a worker that never sees the context", stopHeader + `func f(parent context.Context) {
	_, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done() }()
	wg.Wait()
	cancel()
}`, ""},
	}
	for _, c := range cases {
		if got := rulesOnly(findings(t, c.src)); got != c.want {
			t.Errorf("%s: rules = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStopOrder_CorrelationIsReportedForWhatItIs(t *testing.T) {
	var contextGroup, wrapperGroup string
	for _, fn := range buildProgramFor(t, stopCase("wg.Add(1); go func() { defer wg.Done(); <-ctx.Done() }(); wg.Wait(); cancel()"), nil).Functions {
		for _, g := range fn.Groups {
			if g.StopAfterWait {
				contextGroup = g.StopCorrelation
			}
		}
	}
	if contextGroup != "worker-context" {
		t.Errorf("a context-correlated finding records StopCorrelation = %q, want worker-context", contextGroup)
	}
	_ = wrapperGroup

	src := `package p
import "sync"
func Shutdown() {}
func f() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done() }()
	wg.Wait()
	Shutdown()
}
`
	diags := analyzeSourceWithStopWrapper(t, src, "example.test/input.Shutdown")
	if len(diags) != 1 || diags[0].RuleID != "LL1005" {
		t.Fatalf("a stop wrapper called only after Wait must still be reported, got %#v", diags)
	}
	if !strings.Contains(diags[0].Message, "assumed") || strings.Contains(diags[0].Message, "its workers' own stop signal") {
		t.Errorf("a stop-wrapper finding must say the correlation is assumed, not assert it: %q", diags[0].Message)
	}
	found := false
	for _, ev := range diags[0].Evidence {
		if ev.Kind == "stop-after-wait" && strings.Contains(ev.Message, "not verified") {
			found = true
		}
	}
	if !found {
		t.Errorf("the evidence must carry the assumption: %#v", diags[0].Evidence)
	}
}

func TestStopOrder_DeferredStopWrapperFollowsDeferredOrder(t *testing.T) {
	mk := func(body string) string {
		return `package p
import "sync"
func Shutdown() {}
func f() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done() }()
` + body + "\n}\n"
	}
	cases := []struct {
		name, body string
		want       int
	}{
		{"deferred Wait registered first, deferred stop wrapper after: stop runs first", "defer wg.Wait(); defer Shutdown()", 0},
		{"deferred stop wrapper registered first, deferred Wait after: Wait runs first", "defer Shutdown(); defer wg.Wait()", 1},
		{"deferred stop wrapper with a plain Wait", "defer Shutdown(); wg.Wait()", 1},
		{"plain stop wrapper before Wait", "Shutdown(); wg.Wait()", 0},
	}
	for _, c := range cases {
		if got := len(analyzeSourceWithStopWrapper(t, mk(c.body), "example.test/input.Shutdown")); got != c.want {
			t.Errorf("%s: %d findings, want %d", c.name, got, c.want)
		}
	}
}

func TestStopOrder_ContextStoredInLocalStructField(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
type holder struct { ctx context.Context; other context.Context }
func fieldWorker(h holder, wg *sync.WaitGroup) { defer wg.Done(); <-h.ctx.Done() }
func finiteWorker(h holder, wg *sync.WaitGroup) { defer wg.Done(); _ = h }
`
	cases := []struct{ name, body, want string }{
		{"literal worker: late cancel through field", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-h.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"literal worker: early cancel through field", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-h.ctx.Done() }()
cancel(); wg.Wait()`, ""},
		{"direct field assignment is tracked", `
ctx, cancel := context.WithCancel(parent)
var h holder; h.ctx = ctx
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-h.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"unkeyed struct literal is tracked", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx, nil}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-h.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"local whole-value copy preserves context fields", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}; h2 := h
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-h2.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"named worker parameter: late cancel", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go fieldWorker(h, &wg)
wg.Wait(); cancel()`, "LL1005"},
		{"named worker parameter: early cancel", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go fieldWorker(h, &wg)
cancel(); wg.Wait()`, ""},
		{"named worker that does not read the context field stays uncorrelated", `
ctx, cancel := context.WithCancel(parent)
h := holder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go finiteWorker(h, &wg)
wg.Wait(); cancel()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f(parent context.Context) {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ContextStructFieldsStayIndependent(t *testing.T) {
	src := `package p
import ("context"; "sync")
type holder struct { a, b context.Context }
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	h := holder{a: ctx1, b: ctx2}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); <-h.a.Done() }()
	wg2.Add(1); go func(){ defer wg2.Done(); <-h.b.Done() }()
	cancel1(); wg1.Wait()
	wg2.Wait(); cancel2()
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_NestedContextFieldPathsCorrelate(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
type nestedHolder struct { ctx context.Context }
type service struct { worker nestedHolder }
func nestedContextWorker(s service, wg *sync.WaitGroup) { defer wg.Done(); <-s.worker.ctx.Done() }
func holderContextWorker(h nestedHolder, wg *sync.WaitGroup) { defer wg.Done(); <-h.ctx.Done() }
`
	cases := []struct{ name, body, want string }{
		{"nested literal worker: late cancel", `
ctx, cancel := context.WithCancel(parent)
s := service{worker: nestedHolder{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.worker.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"nested direct field assignment", `
ctx, cancel := context.WithCancel(parent)
var s service; s.worker.ctx = ctx
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.worker.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"nested unkeyed composite", `
ctx, cancel := context.WithCancel(parent)
s := service{nestedHolder{ctx}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.worker.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"nested whole-value copy", `
ctx, cancel := context.WithCancel(parent)
s1 := service{worker: nestedHolder{ctx: ctx}}; s2 := s1
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s2.worker.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"named worker reads nested path", `
ctx, cancel := context.WithCancel(parent)
s := service{worker: nestedHolder{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go nestedContextWorker(s, &wg)
wg.Wait(); cancel()`, "LL1005"},
		{"nested argument prefix composes with worker field", `
ctx, cancel := context.WithCancel(parent)
s := service{worker: nestedHolder{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go holderContextWorker(s.worker, &wg)
wg.Wait(); cancel()`, "LL1005"},
		{"early cancel stays safe", `
ctx, cancel := context.WithCancel(parent)
s := service{worker: nestedHolder{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go nestedContextWorker(s, &wg)
cancel(); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f(parent context.Context) {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_PromotedContextFieldsCorrelate(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
type embeddedCtx struct { ctx context.Context }
type embeddedService struct { embeddedCtx }
func promotedContextWorker(s embeddedService, wg *sync.WaitGroup) { defer wg.Done(); <-s.ctx.Done() }
`
	cases := []struct{ name, body, want string }{
		{"literal promoted read", `
ctx, cancel := context.WithCancel(parent)
s := embeddedService{embeddedCtx: embeddedCtx{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"promoted direct assignment", `
ctx, cancel := context.WithCancel(parent)
var s embeddedService; s.ctx = ctx
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"named worker promoted read", `
ctx, cancel := context.WithCancel(parent)
s := embeddedService{embeddedCtx: embeddedCtx{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go promotedContextWorker(s, &wg)
wg.Wait(); cancel()`, "LL1005"},
		{"pointer-embedded promoted context", `
ctx, cancel := context.WithCancel(parent)
type ptrService struct { *embeddedCtx }
s := ptrService{embeddedCtx: &embeddedCtx{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); <-s.ctx.Done() }()
wg.Wait(); cancel()`, "LL1005"},
		{"early cancel through promoted field is safe", `
ctx, cancel := context.WithCancel(parent)
s := embeddedService{embeddedCtx: embeddedCtx{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go promotedContextWorker(s, &wg)
cancel(); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f(parent context.Context) {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_PromotedContextFieldsStayIndependent(t *testing.T) {
	src := `package p
import ("context"; "sync")
type embeddedA struct { a context.Context }
type embeddedB struct { b context.Context }
type embeddedService struct { embeddedA; embeddedB }
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	s := embeddedService{embeddedA: embeddedA{a: ctx1}, embeddedB: embeddedB{b: ctx2}}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); <-s.a.Done() }()
	wg2.Add(1); go func(){ defer wg2.Done(); <-s.b.Done() }()
	cancel1(); wg1.Wait()
	wg2.Wait(); cancel2()
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_NestedContextFieldPathsStayIndependent(t *testing.T) {
	src := `package p
import ("context"; "sync")
type nestedHolder struct { ctx context.Context }
type service struct { a, b nestedHolder }
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	s := service{a: nestedHolder{ctx: ctx1}, b: nestedHolder{ctx: ctx2}}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); <-s.a.ctx.Done() }()
	wg2.Add(1); go func(){ defer wg2.Done(); <-s.b.ctx.Done() }()
	cancel1(); wg1.Wait()
	wg2.Wait(); cancel2()
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_ContextFieldsThroughHelpersCorrelate(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
type helperHolder struct { ctx context.Context }
type helperService struct { worker helperHolder }
func waitHolder(h helperHolder) { <-h.ctx.Done() }
func waitHolder2(h helperHolder) { waitHolder(h) }
func ignoreHolder(h helperHolder) { _ = h }
func delegatedContextWorker(h helperHolder, wg *sync.WaitGroup) { defer wg.Done(); waitHolder2(h) }
func ignoredContextWorker(h helperHolder, wg *sync.WaitGroup) { defer wg.Done(); ignoreHolder(h) }
`
	cases := []struct{ name, body, want string }{
		{"literal worker delegates whole holder", `
ctx, cancel := context.WithCancel(parent)
h := helperHolder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); waitHolder(h) }()
wg.Wait(); cancel()`, "LL1005"},
		{"literal worker delegates nested holder", `
ctx, cancel := context.WithCancel(parent)
s := helperService{worker: helperHolder{ctx: ctx}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); waitHolder(s.worker) }()
wg.Wait(); cancel()`, "LL1005"},
		{"named worker follows two helper hops", `
ctx, cancel := context.WithCancel(parent)
h := helperHolder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go delegatedContextWorker(h, &wg)
wg.Wait(); cancel()`, "LL1005"},
		{"early cancel through helper stays clean", `
ctx, cancel := context.WithCancel(parent)
h := helperHolder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go delegatedContextWorker(h, &wg)
cancel(); wg.Wait()`, ""},
		{"helper that ignores holder stays uncorrelated", `
ctx, cancel := context.WithCancel(parent)
h := helperHolder{ctx: ctx}
var wg sync.WaitGroup
wg.Add(1); go ignoredContextWorker(h, &wg)
wg.Wait(); cancel()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f(parent context.Context) {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ContextHelperRecursionDoesNotCachePartialSummary(t *testing.T) {
	src := `package p
import ("context"; "sync")
type cycleHolder struct { ctx context.Context }
func cycleA(h cycleHolder, n int) { if n > 0 { cycleB(h, n-1) }; <-h.ctx.Done() }
func cycleB(h cycleHolder, n int) { cycleA(h, n-1) }
func workerCycleA(h cycleHolder, wg *sync.WaitGroup) { defer wg.Done(); cycleA(h, 1) }
func workerCycleB(h cycleHolder, wg *sync.WaitGroup) { defer wg.Done(); cycleB(h, 1) }
func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	h := cycleHolder{ctx: ctx}
	var wgA, wgB sync.WaitGroup
	wgA.Add(1); go workerCycleA(h, &wgA)
	wgB.Add(1); go workerCycleB(h, &wgB)
	wgA.Wait(); wgB.Wait(); cancel()
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wgA", "wgB"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wgA,wgB" {
		t.Fatalf("reported groups %v, want [wgA wgB]", got)
	}
}

func TestStopOrder_HelperMediatedContextFieldsStayIndependent(t *testing.T) {
	src := `package p
import ("context"; "sync")
type pairHolder struct { a, b context.Context }
func waitA(h pairHolder) { <-h.a.Done() }
func waitB(h pairHolder) { <-h.b.Done() }
func workerA(h pairHolder, wg *sync.WaitGroup) { defer wg.Done(); waitA(h) }
func workerB(h pairHolder, wg *sync.WaitGroup) { defer wg.Done(); waitB(h) }
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	h := pairHolder{a: ctx1, b: ctx2}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go workerA(h, &wg1)
	wg2.Add(1); go workerB(h, &wg2)
	cancel1(); wg1.Wait()
	wg2.Wait(); cancel2()
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_ChannelCloseCorrelatesWithWorkerTermination(t *testing.T) {
	const hdr = `package p
import "sync"
func chanWorker(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-stop: return }
}
func rangeWorker(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	for range stop {}
}
`
	cases := []struct{ name, body, want string }{
		{"literal select worker: late close", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"literal select worker: early close", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
close(stop); wg.Wait()`, ""},
		{"named select worker: late close", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go chanWorker(stop, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"named range worker: late close", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go rangeWorker(stop, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"deferred close after plain Wait", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go chanWorker(stop, &wg)
defer close(stop); wg.Wait()`, "LL1005"},
		{"deferred close registered after deferred Wait runs first", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go chanWorker(stop, &wg)
defer wg.Wait(); defer close(stop)`, ""},
		{"deferred close registered before deferred Wait runs after", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go chanWorker(stop, &wg)
defer close(stop); defer wg.Wait()`, "LL1005"},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ChannelCloseRequiresTerminationShape(t *testing.T) {
	src := `package p
import "sync"
func f() {
	data := make(chan int, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); _ = <-data }()
	data <- 1
	wg.Wait()
	close(data)
}`
	if got := rulesOnly(findings(t, src)); got != "" {
		t.Fatalf("ordinary data receive must not make close(data) a stop signal, got %q", got)
	}
}

func TestStopOrder_ChannelSignalsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-stop1: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-stop2: return } }()
	close(stop1); wg1.Wait()
	wg2.Wait(); close(stop2)
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_ChannelCorrelationIsReported(t *testing.T) {
	src := `package p
import "sync"
func f() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
	wg.Wait(); close(stop)
}`
	program := buildProgramFor(t, src, nil)
	for _, fn := range program.Functions {
		for _, g := range fn.Groups {
			if g.StopAfterWait {
				if g.StopCorrelation != "worker-channel" {
					t.Fatalf("channel-correlated finding records StopCorrelation = %q, want worker-channel", g.StopCorrelation)
				}
				return
			}
		}
	}
	t.Fatal("expected a stop-after-wait group")
}

func TestStopOrder_ChannelAliasesAndFieldsCorrelate(t *testing.T) {
	const hdr = `package p
import "sync"
type holder struct { stop chan struct{} }
func holderWorker(h holder, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-h.stop: return }
}
`
	cases := []struct{ name, body, want string }{
		{"worker alias, close original", `
stop := make(chan struct{})
alias := stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-alias: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"worker original, close alias", `
stop := make(chan struct{})
alias := stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); close(alias)`, "LL1005"},
		{"literal reads field, close original", `
stop := make(chan struct{})
h := holder{stop: stop}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-h.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"literal reads field, close field", `
h := holder{stop: make(chan struct{})}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-h.stop: return } }()
wg.Wait(); close(h.stop)`, "LL1005"},
		{"named worker reads field", `
stop := make(chan struct{})
h := holder{stop: stop}
var wg sync.WaitGroup
wg.Add(1); go holderWorker(h, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"struct copy preserves field source", `
stop := make(chan struct{})
h1 := holder{stop: stop}
h2 := h1
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-h2.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"early close through alias is safe", `
stop := make(chan struct{})
alias := stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
close(alias); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ChannelFieldSignalsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	h1 := holder{stop: stop1}
	h2 := holder{stop: stop2}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-h1.stop: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-h2.stop: return } }()
	close(h1.stop); wg1.Wait()
	wg2.Wait(); close(h2.stop)
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_NestedChannelFieldPathsCorrelate(t *testing.T) {
	const hdr = `package p
import "sync"
type nestedStopHolder struct { stop chan struct{} }
type stopService struct { worker nestedStopHolder }
func nestedChannelWorker(s stopService, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-s.worker.stop: return }
}
func holderChannelWorker(h nestedStopHolder, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-h.stop: return }
}
`
	cases := []struct{ name, body, want string }{
		{"nested literal worker, close original", `
stop := make(chan struct{})
s := stopService{worker: nestedStopHolder{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.worker.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"nested literal worker, close nested field", `
s := stopService{worker: nestedStopHolder{stop: make(chan struct{})}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.worker.stop: return } }()
wg.Wait(); close(s.worker.stop)`, "LL1005"},
		{"nested direct field assignment", `
stop := make(chan struct{})
var s stopService; s.worker.stop = stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.worker.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"nested unkeyed composite", `
stop := make(chan struct{})
s := stopService{nestedStopHolder{stop}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.worker.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"nested whole-value copy", `
stop := make(chan struct{})
s1 := stopService{worker: nestedStopHolder{stop: stop}}; s2 := s1
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s2.worker.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"named worker reads nested path", `
stop := make(chan struct{})
s := stopService{worker: nestedStopHolder{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go nestedChannelWorker(s, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"nested argument prefix composes with worker field", `
stop := make(chan struct{})
s := stopService{worker: nestedStopHolder{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go holderChannelWorker(s.worker, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"early close stays safe", `
stop := make(chan struct{})
s := stopService{worker: nestedStopHolder{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go nestedChannelWorker(s, &wg)
close(s.worker.stop); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_PromotedChannelFieldsCorrelate(t *testing.T) {
	const hdr = `package p
import "sync"
type embeddedStop struct { stop chan struct{} }
type embeddedStopService struct { embeddedStop }
func promotedChannelWorker(s embeddedStopService, wg *sync.WaitGroup) { defer wg.Done(); select { case <-s.stop: return } }
`
	cases := []struct{ name, body, want string }{
		{"literal promoted receive, close original", `
stop := make(chan struct{})
s := embeddedStopService{embeddedStop: embeddedStop{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"promoted direct assignment and close", `
stop := make(chan struct{})
var s embeddedStopService; s.stop = stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.stop: return } }()
wg.Wait(); close(s.stop)`, "LL1005"},
		{"named worker promoted receive", `
stop := make(chan struct{})
s := embeddedStopService{embeddedStop: embeddedStop{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go promotedChannelWorker(s, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"pointer-embedded promoted channel", `
stop := make(chan struct{})
type ptrStopService struct { *embeddedStop }
s := ptrStopService{embeddedStop: &embeddedStop{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-s.stop: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"early promoted close is safe", `
stop := make(chan struct{})
s := embeddedStopService{embeddedStop: embeddedStop{stop: stop}}
var wg sync.WaitGroup
wg.Add(1); go promotedChannelWorker(s, &wg)
close(s.stop); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_PromotedChannelFieldsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
type embeddedStopA struct { a chan struct{} }
type embeddedStopB struct { b chan struct{} }
type embeddedStopService struct { embeddedStopA; embeddedStopB }
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	s := embeddedStopService{embeddedStopA: embeddedStopA{a: stop1}, embeddedStopB: embeddedStopB{b: stop2}}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-s.a: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-s.b: return } }()
	close(s.a); wg1.Wait()
	wg2.Wait(); close(s.b)
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_NestedChannelFieldPathsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
type nestedStopHolder struct { stop chan struct{} }
type stopService struct { a, b nestedStopHolder }
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	s := stopService{a: nestedStopHolder{stop: stop1}, b: nestedStopHolder{stop: stop2}}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-s.a.stop: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-s.b.stop: return } }()
	close(s.a.stop); wg1.Wait()
	wg2.Wait(); close(s.b.stop)
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_HelperMediatedChannelShutdown(t *testing.T) {
	const hdr = `package p
import "sync"
func waitStop(ch <-chan struct{}) { for range ch {} }
func waitStop2(ch <-chan struct{}) { waitStop(ch) }
func workerViaHelper(ch <-chan struct{}, wg *sync.WaitGroup) { defer wg.Done(); waitStop2(ch) }
func closeStop(ch chan struct{}) { close(ch) }
func closeStop2(ch chan struct{}) { closeStop(ch) }
type helperHolder struct { stop chan struct{} }
func workerFieldViaHelper(h helperHolder, wg *sync.WaitGroup) { defer wg.Done(); waitStop(h.stop) }
func maybeClose(ch chan struct{}, ok bool) { if ok { close(ch) } }
`
	cases := []struct{ name, body, want string }{
		{"literal delegates receive to helper", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); waitStop(stop) }()
wg.Wait(); close(stop)`, "LL1005"},
		{"named worker delegates receive through helper chain", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go workerViaHelper(stop, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"named worker passes channel field to helper", `
stop := make(chan struct{})
h := helperHolder{stop: stop}
var wg sync.WaitGroup
wg.Add(1); go workerFieldViaHelper(h, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"owner delegates close to helper", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); closeStop(stop)`, "LL1005"},
		{"owner delegates close through helper chain", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); closeStop2(stop)`, "LL1005"},
		{"must-close helper before wait is safe", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
closeStop(stop); wg.Wait()`, ""},
		{"conditional close helper is not promoted to a stop signal", `
stop := make(chan struct{})
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); maybeClose(stop, false)`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ConstantArrayChannelPathsCorrelate(t *testing.T) {
	const hdr = `package p
import "sync"
type arrayHolder struct { stops [2]chan struct{} }
func arrayWorker(stops [2]chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-stops[0]: return }
}
func holderArrayWorker(h arrayHolder, wg *sync.WaitGroup) {
	defer wg.Done()
	select { case <-h.stops[0]: return }
}
`
	cases := []struct{ name, body, want string }{
		{"array composite worker, close original", `
stop := make(chan struct{})
stops := [2]chan struct{}{stop, nil}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stops[0]: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"array element assignment", `
stop := make(chan struct{})
var stops [2]chan struct{}; stops[0] = stop
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stops[0]: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"close through array element", `
stop := make(chan struct{})
stops := [2]chan struct{}{stop, nil}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stop: return } }()
wg.Wait(); close(stops[0])`, "LL1005"},
		{"array copy preserves element source", `
stop := make(chan struct{})
stops1 := [2]chan struct{}{stop, nil}; stops2 := stops1
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-stops2[0]: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"pointer to local array preserves element source", `
stop := make(chan struct{})
stops := [2]chan struct{}{stop, nil}; p := &stops
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-p[0]: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"nested array field", `
stop := make(chan struct{})
h := arrayHolder{stops: [2]chan struct{}{stop, nil}}
var wg sync.WaitGroup
wg.Add(1); go func(){ defer wg.Done(); select { case <-h.stops[0]: return } }()
wg.Wait(); close(stop)`, "LL1005"},
		{"named worker reads constant array element", `
stop := make(chan struct{})
stops := [2]chan struct{}{stop, nil}
var wg sync.WaitGroup
wg.Add(1); go arrayWorker(stops, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"named worker reads nested array field", `
stop := make(chan struct{})
h := arrayHolder{stops: [2]chan struct{}{stop, nil}}
var wg sync.WaitGroup
wg.Add(1); go holderArrayWorker(h, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"array-valued argument prefix composes with worker index", `
stop := make(chan struct{})
h := arrayHolder{stops: [2]chan struct{}{stop, nil}}
var wg sync.WaitGroup
wg.Add(1); go arrayWorker(h.stops, &wg)
wg.Wait(); close(stop)`, "LL1005"},
		{"early close through array element is safe", `
stop := make(chan struct{})
stops := [2]chan struct{}{stop, nil}
var wg sync.WaitGroup
wg.Add(1); go arrayWorker(stops, &wg)
close(stops[0]); wg.Wait()`, ""},
	}
	for _, tc := range cases {
		src := hdr + "func f() {" + tc.body + "\n}\n"
		if got := rulesOnly(findings(t, src)); got != tc.want {
			t.Errorf("%s: rules = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStopOrder_ArrayChannelElementsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	stops := [2]chan struct{}{stop1, stop2}
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-stops[0]: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-stops[1]: return } }()
	close(stops[0]); wg1.Wait()
	wg2.Wait(); close(stops[1])
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_DynamicArrayIndexAndSlicesRemainConservative(t *testing.T) {
	cases := []string{
		`package p
import "sync"
func f(i int) {
	stop := make(chan struct{})
	stops := [2]chan struct{}{stop, stop}
	var wg sync.WaitGroup
	wg.Add(1); go func(){ defer wg.Done(); select { case <-stops[i]: return } }()
	wg.Wait(); close(stop)
}`,
		`package p
import "sync"
func f() {
	stop := make(chan struct{})
	stops := []chan struct{}{stop}
	var wg sync.WaitGroup
	wg.Add(1); go func(){ defer wg.Done(); select { case <-stops[0]: return } }()
	wg.Wait(); close(stop)
}`,
	}
	for i, src := range cases {
		if got := rulesOnly(findings(t, src)); got != "" {
			t.Fatalf("case %d: unsupported dynamic/container aliasing must withhold LL1005, got %q", i, got)
		}
	}
}

func TestStopOrder_HelperMediatedJoinAnchorsOrdering(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
func join(g *sync.WaitGroup) { g.Wait() }
func join2(g *sync.WaitGroup) { join(g) }
func maybeJoin(g *sync.WaitGroup, ok bool) { if ok { g.Wait() } }
`
	mk := func(body string) string {
		return hdr + `func f(parent context.Context, ok bool) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); <-ctx.Done() }()
` + body + "\n}\n"
	}
	cases := []struct {
		name, body, want string
	}{
		{"verified helper join before cancel is flagged", "join(&wg); cancel()", "LL1005"},
		{"cancel before verified helper join is clean", "cancel(); join(&wg)", ""},
		{"two-hop verified helper join before cancel is flagged", "join2(&wg); cancel()", "LL1005"},
		{"deferred cancel after plain helper join is flagged", "defer cancel(); join(&wg)", "LL1005"},
		{"deferred helper join registered before deferred cancel is clean", "defer join(&wg); defer cancel()", ""},
		{"deferred cancel registered before deferred helper join is flagged", "defer cancel(); defer join(&wg)", "LL1005"},
		{"conditional helper is not promoted to a definite wait site", "maybeJoin(&wg, ok); cancel()", "LL1003"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rulesOnly(findings(t, mk(c.body))); got != c.want {
				t.Fatalf("rules = %q, want %q", got, c.want)
			}
		})
	}
}

func TestStopOrder_HelperMediatedJoinKeepsGroupsIndependent(t *testing.T) {
	const src = `package p
import ("context"; "sync")
func join(g *sync.WaitGroup) { g.Wait() }
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func() { defer wg1.Done(); <-ctx1.Done() }()
	wg2.Add(1); go func() { defer wg2.Done(); <-ctx2.Done() }()
	cancel1(); join(&wg1)
	join(&wg2); cancel2()
}
`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			t.Fatalf("unexpected diagnostic %s: %s", d.RuleID, d.Message)
		}
		for _, name := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+name+`"`) {
				got = append(got, name)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func analyzeSourceWithJoinWrapper(t *testing.T, source, joinWrapper string) []engine.Diagnostic {
	t.Helper()
	program := buildProgramFor(t, source, func(cfg *config.Config) {
		cfg.JoinWrappers = []string{joinWrapper}
	})
	cfg := config.Default()
	cfg.JoinWrappers = []string{joinWrapper}
	return engine.Analyze(program, cfg)
}

func TestStopOrder_ConfiguredJoinWrapperAnchorsOrdering(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
func Join(g *sync.WaitGroup) {}
`
	mk := func(body string) string {
		return hdr + `func f(parent context.Context, ok bool) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); <-ctx.Done() }()
` + body + "\n}\n"
	}
	const wrapper = "example.test/input.Join"
	cases := []struct {
		name, body, want string
	}{
		{"configured join wrapper before cancel is flagged", "Join(&wg); cancel()", "LL1005"},
		{"cancel before configured join wrapper is clean", "cancel(); Join(&wg)", ""},
		{"conditional configured join wrapper is not an all-path join", "if ok { Join(&wg) }; cancel()", "LL1003"},
		{"deferred join wrapper registered before deferred cancel is clean", "defer Join(&wg); defer cancel()", ""},
		{"deferred cancel registered before deferred join wrapper is flagged", "defer cancel(); defer Join(&wg)", "LL1005"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var rules []string
			for _, d := range analyzeSourceWithJoinWrapper(t, mk(c.body), wrapper) {
				rules = append(rules, d.RuleID)
			}
			got := strings.Join(rules, ",")
			if got != c.want {
				t.Fatalf("rules = %q, want %q", got, c.want)
			}
		})
	}
}

func TestStopOrder_ConfiguredJoinWrapperKeepsGroupsIndependent(t *testing.T) {
	const src = `package p
import ("context"; "sync")
func Join(g *sync.WaitGroup) {}
func f(parent context.Context) {
	ctx1, cancel1 := context.WithCancel(parent)
	ctx2, cancel2 := context.WithCancel(parent)
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func() { defer wg1.Done(); <-ctx1.Done() }()
	wg2.Add(1); go func() { defer wg2.Done(); <-ctx2.Done() }()
	cancel1(); Join(&wg1)
	Join(&wg2); cancel2()
}
`
	var got []string
	for _, d := range analyzeSourceWithJoinWrapper(t, src, "example.test/input.Join") {
		if d.RuleID != "LL1005" {
			t.Fatalf("unexpected diagnostic %s: %s", d.RuleID, d.Message)
		}
		for _, name := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+name+`"`) {
				got = append(got, name)
			}
		}
		foundAssumption := false
		for _, ev := range d.Evidence {
			if ev.Kind == "join-wrapper-assumption" {
				foundAssumption = true
			}
		}
		if !foundAssumption {
			t.Fatalf("LL1005 from configured join wrapper must retain assumption evidence: %#v", d.Evidence)
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}

func TestStopOrder_StablePointerAliasChannelMutationCorrelates(t *testing.T) {
	src := `package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop := make(chan struct{})
	h := &holder{}
	alias := h
	alias.stop = stop
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); select { case <-h.stop: return } }()
	wg.Wait()
	close(stop)
}`
	if got := rulesOnly(findings(t, src)); got != "LL1005" {
		t.Fatalf("rules = %q, want LL1005", got)
	}
}

func TestStopOrder_StablePointerAliasContextMutationCorrelates(t *testing.T) {
	src := `package p
import ("context"; "sync")
type holder struct { ctx context.Context }
func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	h := &holder{}
	alias := h
	alias.ctx = ctx
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); <-h.ctx.Done() }()
	wg.Wait()
	cancel()
}`
	if got := rulesOnly(findings(t, src)); got != "LL1005" {
		t.Fatalf("rules = %q, want LL1005", got)
	}
}

func TestStopOrder_StablePointerAliasMultiHopCorrelates(t *testing.T) {
	src := `package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop := make(chan struct{})
	h := &holder{}
	a := h
	b := a
	b.stop = stop
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); for range h.stop {} }()
	wg.Wait()
	close(stop)
}`
	if got := rulesOnly(findings(t, src)); got != "LL1005" {
		t.Fatalf("rules = %q, want LL1005", got)
	}
}

func TestStopOrder_ReassignedPointerAliasRemainsConservative(t *testing.T) {
	cases := []string{
		`package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop := make(chan struct{})
	h1 := &holder{}
	h2 := &holder{}
	alias := h1
	alias = h2
	alias.stop = stop
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); for range h1.stop {} }()
	wg.Wait()
	close(stop)
}`,
		`package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop := make(chan struct{})
	h := &holder{}
	alias := h
	h = &holder{}
	alias.stop = stop
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); for range h.stop {} }()
	wg.Wait()
	close(stop)
}`,
	}
	for i, src := range cases {
		if got := rulesOnly(findings(t, src)); got != "" {
			t.Fatalf("case %d: mutable pointer alias must withhold LL1005, got %q", i, got)
		}
	}
}

func TestStopOrder_NamedWorkerStablePointerAliasFields(t *testing.T) {
	const hdr = `package p
import ("context"; "sync")
type holder struct { ctx context.Context; stop chan struct{} }
func waitCtx(h *holder, wg *sync.WaitGroup) { defer wg.Done(); alias := h; <-alias.ctx.Done() }
func waitStop(h *holder, wg *sync.WaitGroup) { defer wg.Done(); alias := h; select { case <-alias.stop: return } }
`
	cases := []struct{ body string }{
		{`func f(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	h := &holder{}
	alias := h
	alias.ctx = ctx
	var wg sync.WaitGroup
	wg.Add(1); go waitCtx(h, &wg)
	wg.Wait(); cancel()
}`},
		{`func f(parent context.Context) {
	_ = parent
	stop := make(chan struct{})
	h := &holder{}
	alias := h
	alias.stop = stop
	var wg sync.WaitGroup
	wg.Add(1); go waitStop(h, &wg)
	wg.Wait(); close(stop)
}`},
	}
	for i, tc := range cases {
		if got := rulesOnly(findings(t, hdr+tc.body)); got != "LL1005" {
			t.Fatalf("case %d: rules = %q, want LL1005", i, got)
		}
	}
}

func TestStopOrder_StablePointerAliasEarlyStopIsClean(t *testing.T) {
	src := `package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop := make(chan struct{})
	h := &holder{}
	alias := h
	alias.stop = stop
	var wg sync.WaitGroup
	wg.Add(1)
	go func(){ defer wg.Done(); select { case <-h.stop: return } }()
	close(stop)
	wg.Wait()
}`
	if got := rulesOnly(findings(t, src)); got != "" {
		t.Fatalf("rules = %q, want clean", got)
	}
}

func TestStopOrder_StablePointerAliasRootsStayIndependent(t *testing.T) {
	src := `package p
import "sync"
type holder struct { stop chan struct{} }
func f() {
	stop1 := make(chan struct{})
	stop2 := make(chan struct{})
	h1 := &holder{}
	h2 := &holder{}
	a1 := h1
	a2 := h2
	a1.stop = stop1
	a2.stop = stop2
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1); go func(){ defer wg1.Done(); select { case <-h1.stop: return } }()
	wg2.Add(1); go func(){ defer wg2.Done(); select { case <-h2.stop: return } }()
	close(stop1); wg1.Wait()
	wg2.Wait(); close(stop2)
}`
	var got []string
	for _, d := range analyzeSource(t, src) {
		if d.RuleID != "LL1005" {
			continue
		}
		for _, g := range []string{"wg1", "wg2"} {
			if strings.Contains(d.Message, `"`+g+`"`) {
				got = append(got, g)
			}
		}
	}
	if strings.Join(got, ",") != "wg2" {
		t.Fatalf("reported groups %v, want [wg2]", got)
	}
}
