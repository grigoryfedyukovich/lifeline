package frontend

import (
	"context"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	flowgraph "github.com/gfedyukovich/lifeline/internal/cfg"
	"github.com/gfedyukovich/lifeline/internal/config"
	"github.com/gfedyukovich/lifeline/internal/localssa"
	"github.com/gfedyukovich/lifeline/internal/model"
)

// WorkStats records machine-independent frontend work counts for one Build/BuildContext call.
// It is intentionally separate from model.Program and user-facing reports: these counters
// are regression instrumentation for algorithmic scaling, not semantic analysis results.
// When Input.WorkStats is non-nil, BuildContext resets the pointed-to value at the start
// of the build and fills it as work is performed.
type WorkStats struct {
	// ParameterEffectEvaluations counts selected-function evaluations performed by
	// the dependency-driven parameter/Done fixed point. Re-evaluations happen only
	// when a callee summary grows.
	ParameterEffectEvaluations int

	// ConstructorEvaluations counts selected-function evaluations performed by
	// the dependency-driven returned-field/constructor fixed point.
	ConstructorEvaluations int

	// StructuralCFGBuilds counts cache misses in structuralCFG. Reuses of the same
	// function-body graph by later frontend passes do not increment it.
	StructuralCFGBuilds int

	// GroupBalanceStatementVisits counts statements that survive the per-group skip
	// index and are semantically visited by WaitGroup balance/round accounting.
	GroupBalanceStatementVisits int

	// RecursionSCCWork counts declaration/edge visits used to build the static
	// same-package call graph and compute its strongly connected components.
	// It is intentionally independent of the number of recursion queries: the
	// SCC partition is built once and then queried in O(1).
	RecursionSCCWork int
}

type Input struct {
	Fset  *token.FileSet
	Files []*ast.File
	Pkg   *types.Package
	Info  *types.Info

	// CollectIR opts into the flat local SSA-like instruction summary on
	// model.Function.IR. Production diagnostics do not consume this IR, so
	// ordinary analysis leaves it disabled to avoid an otherwise redundant
	// whole-body traversal and allocation for every function (audit finding
	// F11). Debug/inspection callers that explicitly need the legacy IR may
	// enable it.
	CollectIR bool

	// WorkStats is an optional test/benchmark instrumentation sink. BuildContext
	// resets it before analysis and records machine-independent work counts used by
	// scaling-regression tests. Production callers normally leave it nil.
	WorkStats *WorkStats

	// LookupFunctionSummary provides a version-validated lifecycle summary for
	// a direct function target whose source body is outside the current package.
	// The go/analysis adapter backs this with versioned object facts. Standalone
	// mode supplies the equivalent source-derived summary for requested packages
	// and same-main-module dependencies analyzed earlier in dependency order;
	// other external targets remain unsupported.
	LookupFunctionSummary func(*types.Func) (model.Goroutine, bool)

	// LookupParamConsumption is LookupFunctionSummary's counterpart for
	// argumentConsumed's question -- "does fn's own body consume the
	// parameter at this position" -- for a callee whose source lies
	// outside the current package, backed the same way by a versioned
	// object fact (FunctionFact.ParamConsumption). A same-package callee
	// never uses this: b.paramConsumption already answers it directly,
	// with the added benefit of the interprocedural fixed point (a fact
	// is a one-shot snapshot from whenever the callee's own package was
	// last analyzed, not something this build's own sweep can improve on
	// by trying again). Standalone mode backs this through its source-derived
	// per-function summary store for requested packages, non-standard source
	// dependencies, and direct standard-library imports selected by the driver;
	// an unavailable external summary still falls back to
	// "assume transferred" exactly as any other unresolvable callee does.
	//
	// LookupParamConsumption is the coarse, legacy form of
	// LookupParamEffects below: a bare "consumed somehow". It is consulted
	// only when LookupParamEffects is nil or has no answer, and reads
	// "consumed" as an opaque hand-off (the pre-effects meaning) and "not
	// consumed" as a checked absence of any effect.
	LookupParamConsumption func(fn *types.Func, paramIndex int) (consumed, ok bool)

	// ExcludedFiles is the number of files the caller removed with
	// FilterFiles before building (see Program.ExcludedFiles).
	ExcludedFiles int

	// LookupParamEffects is LookupParamConsumption with the distinctions
	// the engine needs (audit finding F6): what fn's body does with the
	// cancel-like or group-like parameter at this position, as a
	// model.ParamEffect set (may / must / returns / opaque), backed the
	// same way by a versioned object fact (FunctionFact.ParamEffects). A
	// same-package callee never uses this: b.paramEffects answers it
	// directly with the same semantics. Standalone mode supplies the same
	// hook from summaries computed dependency-first for source packages it
	// analyzes itself.
	LookupParamEffects func(fn *types.Func, paramIndex int) (effect model.ParamEffect, ok bool)

	// LookupParamDoneEffects is calleeDoneEffect's cross-package
	// counterpart, backed the same way by a versioned fact
	// (FunctionFact.ParamDoneEffects): does fn's own body call Done() on the
	// sync.WaitGroup parameter at this position on some paths
	// (model.EffectMay) or on every path (model.EffectMust), to any depth.
	// An observed Done somewhere is not a guarantee that it happens, let
	// alone exactly once (audit finding F6); only Must counts a spawned
	// worker's Done as matched. Standalone mode supplies this from its
	// dependency-first source summary store where available; otherwise
	// calleeDoneEffect reports no effect for that cross-package callee.
	LookupParamDoneEffects func(fn *types.Func, paramIndex int) (effect model.ParamEffect, ok bool)

	// LookupReturnFieldSites is the constructor/field-ownership counterpart
	// of the parameter-effect lookups. For a callee outside the current
	// package it returns the fields/results that carry lifecycle obligations,
	// plus the exporting function's final "does the caller still owe a
	// discharge?" state and a per-obligation identity.
	//
	// That final state makes cross-package constructor ownership
	// caller-attributable rather than merely observable: a caller that drops
	// an imported returned handle can receive the same LL1001/LL1003 finding
	// as a same-package caller, while a constructor that already discharged
	// its own binding does not manufacture a caller obligation. Distinct
	// returned bindings remain distinct even when they come from the same
	// function (audit finding F2).
	LookupReturnFieldSites func(fn *types.Func) ([]model.ReturnFieldSite, bool)
}

type funcSource struct {
	decl *ast.FuncDecl
	obj  *types.Func
	// lit is non-nil for a function literal analyzed as its own unit
	// (audit finding F5). decl is then a synthetic declaration sharing the
	// literal's type and body, and name is its stable identity
	// (`outer.func1`, `outer.func1.1`, ...), following the Go toolchain's
	// closure naming. Literal units only own the cancel and join-group
	// bindings declared inside them; they take no part in the
	// inter-procedural passes, which are about named functions.
	lit  *ast.FuncLit
	name string
}

type builder struct {
	ctx          context.Context
	err          error
	in           Input
	cfg          config.Config
	stats        *WorkStats
	funcs        map[*types.Func]*ast.FuncDecl
	analyzed     map[*types.Func]bool
	summaries    map[*types.Func]model.Goroutine
	asyncCalls   map[*ast.CallExpr]bool
	constantDead map[ast.Node]bool
	// fieldGroupObjects memoizes a synthetic *types.Var identity for each
	// (base local variable, group-typed field name) pair this build has
	// seen -- e.g. w.a and w.b for `var w struct{ a, b sync.WaitGroup }`
	// (audit item #6, "in-struct WaitGroup fields never tracked"). A
	// group-typed field has no declaring identifier of its own anywhere in
	// the source (it exists only as part of its struct's own zero value),
	// unlike every other binding this file tracks, so there is no real
	// types.Object to key a groupState on; this map's whole purpose is
	// minting one and guaranteeing every later lookup for the same pair
	// returns the identical pointer, since types.Object equality (needed
	// throughout this file to correlate an Add/Wait/Done call back to its
	// own group) is pointer identity. See fieldGroupObject.
	fieldGroupObjects map[fieldGroupKey]*types.Var
	// fieldGroupOwners is fieldGroupObjects' reverse index: from a
	// synthetic identity back to the (base variable, field name) pair it
	// stands for, so markFieldGroupEscapes can tell which of a function's
	// groups are synthetic field groups and what they belong to.
	fieldGroupOwners map[*types.Var]fieldGroupKey
	// paramConsumption records, for a cancel-like or group-like function
	// parameter's own *types.Var object, whether that function's own body
	// consumes it (calls it, or further transfers it) -- Phase 5 of the
	// AST->CFG migration (docs/cfg-migration-plan.md), "direct parameter
	// passing", extended to multiple hops by a small interprocedural fixed
	// point. Build solves it with a reverse-dependency worklist: every
	// selected function is evaluated once, and only callers of a function
	// whose summary grows are revisited. A missing map entry
	// means "not computed yet, possibly still converging", never "verified
	// not consumed" -- see argumentConsumed's pending return value, which
	// is what lets a chain resolve correctly regardless of which order
	// functions are declared in, instead of only as far as a single
	// declaration-order pass happens to have already reached a deeper
	// callee. Once Build's fixed-point loop finishes, every lookup here is
	// a pure, stable map read; argumentConsumed itself never triggers a
	// fresh computation, which is what keeps it non-recursive.
	paramEffects map[types.Object]model.ParamEffect
	// paramDoneEffects records, for a sync.WaitGroup-typed parameter, what
	// computeParamDoneEffects' own fixed point has established about Done():
	// model.EffectMay if it is called on some paths, model.EffectMust if on
	// every path, directly or via any number of further resolvable
	// same-package functions the group gets passed on to. Unlike
	// paramEffects, this needs no "pending" signal alongside it: a
	// not-yet-grown entry mid-sweep is the same safe default ("no evidence
	// yet") this analysis treats it as everywhere else, and is simply
	// corrected upward on a later sweep if warranted.
	paramDoneEffects map[types.Object]model.ParamEffect
	// inParamPrepass is true only while computeParameterEffects' own call
	// into observeFunctionBody is on the stack. It tells observeCall to
	// treat a "pending" dependency (argumentEffects' third return value: a
	// real, resolvable same-package callee whose own summary merely hasn't
	// been computed yet) as "no answer yet; revisit me when that callee
	// changes" rather than falling back to "assume
	// transferred" -- that fallback is correct once and for all for a
	// callee that can never be resolved (a different package, an
	// interface method, a function value, a `...` spread), but would
	// wrongly freeze a same-package chain's result at whatever the first
	// sweep happened to see, reintroducing the exact declaration-order
	// dependence the fixed point exists to remove.
	inParamPrepass bool
	// singleAssignTargets records, for the function body currently being
	// walked by observeFunctionBody, every local variable or parameter
	// assigned exactly once in that body, mapped to that one assignment's
	// right-hand side expression -- see singleAssignmentTargets for why
	// "exactly once" is what makes this sound. Set fresh at the top of
	// every observeFunctionBody call (both buildFunction's main pass and
	// computeParameterConsumption's scratch pre-pass; observeFunctionBody
	// is never called recursively for a nested function literal, so
	// there is no reentrancy to guard against here the way
	// inParamPrepass needs to). argumentConsumed's resolveCalleeFunc and
	// compositeLitOf are the only two readers.
	singleAssignTargets map[types.Object]ast.Expr
	// returnFieldInfo records, for a cancel/group binding's own local
	// identifier object (a cancelState.cancelObj or groupState.obj), the
	// narrow shape this file tracks for "constructor-returned objects"
	// (docs/roadmap.md item 3): that binding is stored into a named
	// struct field which is itself returned by *some* function, either
	// directly inline in the return statement, via a local variable
	// assigned the struct literal and then returned unconsumed, or --
	// discovered by computeConstructorCallerConsumption's own fixed
	// point, not computeFieldOwnership's initial pre-pass -- a further
	// function that itself receives the value from one of the sites
	// already known and does nothing but return it onward again.
	// Slice-valued, not a single site, for exactly that reason: the same
	// binding can be reachable through more than one function once a
	// chain of pass-through wrappers is involved (`New` directly, or
	// `Middle` which merely forwards `New`'s result, are both valid
	// "constructors" a caller of *either* one should be checked against).
	// Populated first by computeFieldOwnership's pre-pass (run once, for
	// every function, before any caller-side check -- covers every
	// function's own directly-declared binding), then grown further by
	// computeConstructorCallerConsumption's own dependency worklist (mirroring
	// computeParameterEffects' worklist: when a wrapper gains a returned-field
	// site, only callers of that wrapper are revisited, so pass-through chains
	// resolve regardless of declaration order without whole-package rescans) -- consumed by
	// computeConstructorCallerConsumption itself to know which functions
	// are "constructors" worth checking callers of, and by
	// recordReturnedField's own lookup into callerVerdicts below
	// once every function's callers have been checked.
	returnFieldInfo map[types.Object][]returnFieldSite
	// Final local obligation state, recorded after cleanup/join ordering.
	returnObligations map[types.Object]returnObligation
	// Stable synthetic identities for imported returned obligations.
	importedReturnBindings map[importedReturnKey]types.Object
	// importedObligations holds one final imported summary per synthetic
	// binding. It is resolved only after the constructor fixed point, so
	// aliases of the same returned obligation can be folded first.
	importedObligations map[types.Object]returnFieldSite
	// returnFieldsByFunc is the callee-oriented index of returnFieldInfo.
	// Constructor caller analysis is driven by calls to a particular
	// function, so looking up that function directly avoids scanning every
	// known binding/site for every call (audit finding F11). Entries are
	// maintained only through appendReturnFieldSite, keeping both views in
	// lockstep.
	returnFieldsByFunc map[*types.Func][]returnFieldBindingSite
	// structuralCFGs caches the purely structural (no trusted-stop edges)
	// control-flow graph and call-site index for each function body. The
	// parameter-effect, Done-effect, constructor-caller, and final ordering
	// passes all ask questions over the same structural graph; rebuilding it
	// independently in every pass was one of the repeated-allocation hotspots
	// called out by audit finding F11. Graphs and call-site maps are immutable
	// after construction, so sharing them is safe. Trusted lifecycle CFGs are
	// deliberately not stored here because their extra stop edges depend on
	// the function's tracked contexts.
	structuralCFGs map[*ast.BlockStmt]structuralCFG
	// callerVerdicts records, for the same binding-object keys as
	// returnFieldInfo, one verified verdict PER CONSTRUCTOR CALL SITE (and
	// per result/field site, for a binding reachable through several):
	// whether that specific call's returned handle is consumed by the
	// function containing the call, and if so whether on every path of
	// that function. Verdicts are deliberately not merged across call
	// sites. Each call creates a distinct runtime handle, so one caller
	// consuming its own handle says nothing about another caller's
	// (audit finding F2: a merged "true wins" flag let one good caller
	// hide every bad one). A site whose fate cannot be verified (the
	// handle is passed somewhere this check does not follow, or forwarded
	// onward by a pass-through wrapper) is recorded as unverified, so it
	// yields no finding either way. Populated by
	// computeConstructorCallerConsumption; consumed by recordReturnedField,
	// which turns the unconsumed/partially consumed sites into
	// caller-attributed findings (see callerFinding).
	callerVerdicts map[types.Object]map[callerSiteKey]callerVerdict
	// collectObligations is true only while buildFunction's real pass
	// runs, so recordReturnedField registers pendingObligations exactly
	// once per function and not from the scratch pre-passes that also
	// reach it. pendingObligations are resolved at the end of
	// buildFunction (once the constructor's own Called/Joined-on-all-paths
	// facts are final) into callerFindings, which Build attaches to the
	// callers' own functions after every function has been built.
	collectObligations bool
	// deadLiterals are the ranges of function literals that can never run
	// (see deadFuncLits) in the function body currently being built.
	deadLiterals []posRange
	// prepassFunc is the function whose parameters computeParameterEffects
	// is analyzing right now. recursionSCC is the same-package static call
	// graph's strongly connected component partition, built once on first
	// recursion-cycle query and then reused in O(1).
	prepassFunc        *types.Func
	recursionSCC       map[*types.Func]int
	pendingObligations []pendingObligation
	callerFindings     []callerFinding
	contextInterface   *types.Interface
	contextFactories   map[string]struct{}
	startWrappers      map[string]struct{}
	joinWrappers       map[string]struct{}
	stopWrappers       map[string]struct{}

	// receiverSummaries memoizes handleSummaryOf's per-local-variable
	// result (what a same-package function body does with one of its own
	// receiver or parameter variables), keyed by that variable's own
	// object so a method's receiver and a plain function's parameter
	// share one cache and one cycle guard uniformly. receiverStack is the
	// chain of such variables currently being summarized -- the cycle
	// guard that keeps a mutually recursive chain (methods, functions, or
	// a mix) from looping forever. See handleSummaryOf.
	receiverSummaries map[types.Object]*receiverSummary
	receiverStack     []types.Object

	// channelParamReceiveMemo and channelParamCloseMemo memoize the narrow
	// same-package helper summaries used by LL1005 channel correlation. They
	// distinguish direct/recursive helper delegation from arbitrary callbacks:
	// a receive summary means the parameter participates in a close-dependent
	// termination shape; a close summary means every normal return path closes
	// the parameter. Values use 1=visiting, 2=false, 3=true so recursion cycles
	// terminate conservatively without manufacturing an effect.
	channelParamReceiveMemo map[channelParamKey]uint8
	channelParamCloseMemo   map[channelParamKey]uint8
	// contextFieldUseMemo memoizes acyclic explicit context-field summaries
	// for visible same-package helpers. Recursive queries use a per-query stack
	// and are deliberately not cached when a cycle is encountered, so an early
	// query cannot freeze an incomplete cycle result for a later worker.
	contextFieldUseMemo map[channelParamKey]map[string]bool
}

type structuralCFG struct {
	graph     *model.CFG
	callSites map[*ast.CallExpr]flowgraph.CallSite
}

// structuralCFG returns the one purely structural CFG for body used by all
// frontend passes. The name is display metadata only in internal/cfg and does
// not affect graph structure, so the body pointer is the correct cache key.
// Failed or cancelled builds are never cached: callers see the error and a
// later analysis cannot accidentally reuse a partial graph as complete.
func (b *builder) structuralCFG(name string, body *ast.BlockStmt) (*model.CFG, map[*ast.CallExpr]flowgraph.CallSite, error) {
	if body == nil {
		return flowgraph.BuildContext(b.ctx, name, b.in.Fset, body, b.in.Info, nil)
	}
	if cached, ok := b.structuralCFGs[body]; ok {
		return cached.graph, cached.callSites, nil
	}
	if b.structuralCFGs == nil {
		b.structuralCFGs = map[*ast.BlockStmt]structuralCFG{}
	}
	if b.stats != nil {
		b.stats.StructuralCFGBuilds++
	}
	g, sites, err := flowgraph.BuildContext(b.ctx, name, b.in.Fset, body, b.in.Info, nil)
	if err != nil {
		return g, sites, err
	}
	b.structuralCFGs[body] = structuralCFG{graph: g, callSites: sites}
	return g, sites, nil
}

func (b *builder) cancelled() bool {
	if b.err != nil {
		return true
	}
	if err := b.ctx.Err(); err != nil {
		b.err = err
		return true
	}
	return false
}

func (b *builder) inspect(root ast.Node, visit func(ast.Node) bool) {
	if b.cancelled() {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		if b.cancelled() {
			return false
		}
		if b.constantDead[n] {
			return false
		}
		return visit(n)
	})
}

// returnFieldSite is the shape computeFieldOwnership records into
// b.returnFieldInfo: which field of which function's own return value
// carries a specific cancel/group binding out of the function that
// created it, for computeConstructorCallerConsumption to verify against
// that function's own direct callers.
type returnFieldSite struct {
	fieldName   string
	resultIndex int
	fn          *types.Func
	// kind ("cancel", "waitgroup", or "errgroup") travels with the site
	// itself rather than being re-derived from bindingObj's own static
	// type at each use: bindingObj is a real cancel/group-typed variable
	// only for a site computeFieldOwnership registered directly: once
	// computeConstructorCallerConsumption's own fixed-point worklist chains
	// through a cross-package-originated site (whose bindingObj is a
	// *types.Func substitute -- see Input.LookupReturnFieldSites' doc
	// comment -- not a real variable), re-deriving kind from that
	// substitute's own type would silently fail (a function's signature
	// is never itself cancel-like or group-like), breaking any further
	// same-package hop through it. Carrying kind explicitly on the site
	// means that break can't happen regardless of which bindingObj a
	// given site happens to be keyed under.
	kind string
	// obligationKnown is true for a site imported from a completed
	// cross-package summary (or propagated from one through a local wrapper).
	// Same-package sites get their final state from returnObligations.
	obligationKnown         bool
	requiresCallerDischarge bool
	groupStarts             int
	groupCountMismatch      bool
}

type returnObligation struct {
	requiresCallerDischarge bool
	groupStarts             int
	groupCountMismatch      bool
}

type importedReturnKey struct {
	fn           *types.Func
	obligationID int
	resultIndex  int
	fieldName    string
	kind         string
}

// returnFieldBindingSite is the callee-indexed view of one
// returnFieldInfo entry. Keeping the original binding identity beside the
// site lets constructor caller analysis update the same per-binding verdict
// maps without a global scan to recover that identity.
type returnFieldBindingSite struct {
	bindingObj types.Object
	site       returnFieldSite
}

// fieldCapture records a lifecycle binding (a cancel function or a join
// group) stored into a specific named field of a struct value, either
// held by a single local variable (varObj set, returnIndex -1) or
// constructed directly inline in a return statement (varObj nil,
// returnIndex the result position) -- the two shapes collectFieldCaptures
// recognizes for "selected struct fields" (docs/roadmap.md item 3). This
// is a narrow, identity-tracked alternative to the unconditional "stored
// in a composite value => escaped" fallback (observeContainerEscape):
// instead of assuming the obligation was discharged the instant it is
// stored, resolveFieldCaptures verifies whether the same variable's field
// is later read back and consumed (a call through the field for a cancel
// function, or a Wait/Add/Go call through the field for a group) before
// falling back to the prior conservative assume-transferred behavior for
// anything more indirect than that. It deliberately does not follow an
// arbitrary alias graph: only this one specific shape (a single named
// local variable, or a direct return) is tracked, exactly as
// docs/limitations.md's "aliasing is shallow" boundary describes for
// every other escape form in this file.
type fieldCapture struct {
	varObj      types.Object
	fieldName   string
	cancel      *cancelState
	group       *groupState
	returnIndex int
	// startPos and supersededAt bound the span of source positions over
	// which this specific generation of (varObj, fieldName) is the value
	// classifyFieldCaptureUse should attribute a read through the field
	// to -- see captureFieldReassignment. token.NoPos (the zero value)
	// leaves that end of the span open: a literal-established capture's
	// startPos is always NoPos (live from the start of the body), and a
	// capture's supersededAt is NoPos for as long as it is the most
	// recent generation of that field.
	startPos     token.Pos
	supersededAt token.Pos
}

// generatedFilePattern matches the standard Go convention for marking a
// source file as generated: https://go.dev/s/generatedcode. Tools that
// modify or lint source are expected to recognize and skip such files.
var generatedFilePattern = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// IsGeneratedFile reports whether file carries the standard generated-code
// marker comment. It checks parsed comments rather than raw source text, so
// it works from an already-parsed *ast.File without re-reading the file.
func IsGeneratedFile(file *ast.File) bool {
	if file == nil {
		return false
	}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if generatedFilePattern.MatchString(strings.TrimSpace(c.Text)) {
				return true
			}
		}
	}
	return false
}

// FilterFiles narrows files to those that should actually be walked for
// lifecycle constructs: unless cfg.IncludeTests is set it excludes _test.go
// files, it excludes files matching cfg.IgnorePaths (matched against the file's
// path relative to moduleRoot, falling back to the absolute path if moduleRoot
// is empty or unrelated), and it excludes files carrying the standard
// generated-code marker (see IsGeneratedFile). This is meant to run after
// type-checking, not before: type-checking should still see every file in the
// package, since excluding a file there could break resolution of symbols other
// files in the same package legitimately depend on. Only the lifecycle analysis
// pass itself skips them.
func FilterFiles(fset *token.FileSet, files []*ast.File, cfg config.Config, moduleRoot string) []*ast.File {
	out := files[:0:0]
	for _, f := range files {
		// Use the physical parser filename, not a //line-adjusted position: a
		// directive inside a test must not make vet analyze that test as a
		// production file.
		filename := fset.PositionFor(f.Pos(), false).Filename
		if !cfg.IncludeTests && strings.HasSuffix(filename, "_test.go") {
			continue
		}
		if IsGeneratedFile(f) {
			continue
		}
		if len(cfg.IgnorePaths) > 0 {
			path := filename
			rel := path
			if moduleRoot != "" {
				if r, err := filepath.Rel(moduleRoot, path); err == nil {
					rel = r
				}
			}
			if cfg.MatchesIgnorePath(rel) {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// parseSuppressionComment accepts an inline suppression only when the
// directive begins the comment body (after the comment delimiter and optional
// whitespace). Rule lists are all-or-nothing: every listed ID must be a known
// finding rule, and empty list elements are invalid. Optional audit text must
// follow a "--" separator. Keeping the parsed reason with the directive avoids
// turning near-miss prose or malformed rule lists into blanket suppressions.
func parseSuppressionComment(text string) (model.Suppression, bool) {
	text = strings.TrimSpace(text)
	switch {
	case strings.HasPrefix(text, "//"):
		text = strings.TrimSpace(text[2:])
	case strings.HasPrefix(text, "/*") && strings.HasSuffix(text, "*/"):
		text = strings.TrimSpace(text[2 : len(text)-2])
	default:
		return model.Suppression{}, false
	}
	if strings.ContainsAny(text, "\r\n") {
		return model.Suppression{}, false
	}

	const prefix = "lifeline:ignore"
	if !strings.HasPrefix(text, prefix) {
		return model.Suppression{}, false
	}
	rest := text[len(prefix):]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return model.Suppression{}, false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return model.Suppression{Rules: []string{"*"}}, true
	}

	ruleText, reason := rest, ""
	if i := strings.Index(rest, "--"); i >= 0 {
		if i > 0 && rest[i-1] != ' ' && rest[i-1] != '\t' {
			return model.Suppression{}, false
		}
		if i+2 < len(rest) && rest[i+2] != ' ' && rest[i+2] != '\t' {
			return model.Suppression{}, false
		}
		ruleText = strings.TrimSpace(rest[:i])
		reason = strings.TrimSpace(rest[i+2:])
	}
	if ruleText == "" {
		if !strings.HasPrefix(rest, "--") {
			return model.Suppression{}, false
		}
		return model.Suppression{Rules: []string{"*"}, Reason: reason}, true
	}

	parts := strings.Split(ruleText, ",")
	rules := make([]string, 0, len(parts))
	for _, part := range parts {
		id := strings.ToUpper(strings.TrimSpace(part))
		if id == "" || !knownInlineSuppressionRule(id) {
			return model.Suppression{}, false
		}
		rules = append(rules, id)
	}
	return model.Suppression{Rules: rules, Reason: reason}, true
}

func knownInlineSuppressionRule(id string) bool {
	switch id {
	case "LL1001", "LL1002", "LL1003", "LL1004", "LL1005":
		return true
	default:
		return false
	}
}

// collectSuppressions scans every comment in files for an anchored, valid
// suppression directive and returns a file -> line -> directives index. The
// directive is matched by the comment's own line, so it is expected on the
// same source line as the construct it applies to.
func collectSuppressions(fset *token.FileSet, files []*ast.File) map[string]map[int][]model.Suppression {
	out := map[string]map[int][]model.Suppression{}
	for _, file := range files {
		for _, group := range file.Comments {
			for _, c := range group.List {
				directive, ok := parseSuppressionComment(c.Text)
				if !ok {
					continue
				}
				pos := fset.Position(c.Pos())
				byLine := out[pos.Filename]
				if byLine == nil {
					byLine = map[int][]model.Suppression{}
					out[pos.Filename] = byLine
				}
				byLine[pos.Line] = append(byLine[pos.Line], directive)
			}
		}
	}
	return out
}

func Build(in Input, cfg config.Config) (model.Program, error) {
	return BuildContext(context.Background(), in, cfg)
}

// BuildContext is Build with cooperative cancellation. Standalone analysis uses
// it so a configured deadline is observed inside frontend fixed points, AST
// walks, CFG construction, and local SSA construction instead of only between
// packages. Build remains the compatibility wrapper for go/analysis and tests.
func BuildContext(ctx context.Context, in Input, cfg config.Config) (model.Program, error) {
	if in.Fset == nil || in.Pkg == nil || in.Info == nil {
		return model.Program{}, fmt.Errorf("frontend requires file set, package, and type information")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.WorkStats != nil {
		*in.WorkStats = WorkStats{}
	}
	b := &builder{
		ctx:                    ctx,
		in:                     in,
		cfg:                    cfg,
		stats:                  in.WorkStats,
		funcs:                  map[*types.Func]*ast.FuncDecl{},
		analyzed:               map[*types.Func]bool{},
		summaries:              map[*types.Func]model.Goroutine{},
		asyncCalls:             map[*ast.CallExpr]bool{},
		fieldGroupObjects:      map[fieldGroupKey]*types.Var{},
		fieldGroupOwners:       map[*types.Var]fieldGroupKey{},
		paramEffects:           map[types.Object]model.ParamEffect{},
		paramDoneEffects:       map[types.Object]model.ParamEffect{},
		returnFieldInfo:        map[types.Object][]returnFieldSite{},
		returnObligations:      map[types.Object]returnObligation{},
		importedReturnBindings: map[importedReturnKey]types.Object{},
		importedObligations:    map[types.Object]returnFieldSite{},
		returnFieldsByFunc:     map[*types.Func][]returnFieldBindingSite{},
		structuralCFGs:         map[*ast.BlockStmt]structuralCFG{},
		callerVerdicts:         map[types.Object]map[callerSiteKey]callerVerdict{},
		contextInterface:       findContextInterface(in.Pkg),
		contextFactories:       stringSet(cfg.ContextWrappers),
		startWrappers:          stringSet(cfg.StartWrappers),
		joinWrappers:           stringSet(cfg.JoinWrappers),
		stopWrappers:           stringSet(cfg.StopWrappers),
		receiverSummaries:      map[types.Object]*receiverSummary{},
	}
	var sources []funcSource
	for _, file := range in.Files {
		if err := ctx.Err(); err != nil {
			return model.Program{}, err
		}
		b.indexSource(file)
		for _, d := range file.Decls {
			if err := ctx.Err(); err != nil {
				return model.Program{}, err
			}
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			obj, _ := in.Info.Defs[fd.Name].(*types.Func)
			if obj != nil {
				b.funcs[obj] = fd
			}
			sources = append(sources, funcSource{decl: fd, obj: obj})
		}
	}

	// Function literals are analysis units of their own (audit finding F5):
	// enumerated after every declaration, in source order with the nesting
	// parent first, and counted against the same max_functions bound, so a
	// truncated run drops closures before it drops named functions.
	var lits []funcSource
	for _, source := range sources {
		more, err := literalSourcesContext(ctx, source)
		if err != nil {
			return model.Program{}, err
		}
		lits = append(lits, more...)
	}
	total := len(sources) + len(lits)
	if err := ctx.Err(); err != nil {
		return model.Program{PackagePath: in.Pkg.Path(), FunctionCount: total, ExcludedFiles: in.ExcludedFiles}, err
	}
	program := model.Program{PackagePath: in.Pkg.Path(), FunctionCount: total, ExcludedFiles: in.ExcludedFiles, Suppressions: collectSuppressions(in.Fset, in.Files)}
	limit := len(sources)
	if limit > cfg.MaxFunctions {
		limit = cfg.MaxFunctions
	}
	litLimit := len(lits)
	if litLimit > cfg.MaxFunctions-limit {
		litLimit = cfg.MaxFunctions - limit
	}
	if limit+litLimit < total {
		program.Truncated = true
	}
	for _, source := range sources[:limit] {
		if source.obj != nil {
			b.analyzed[source.obj] = true
		}
	}
	// Pre-pass (Phase 5, docs/cfg-migration-plan.md): compute which
	// cancel-like/group-like parameters each function's own body consumes,
	// before any buildFunction call cross-references another function's
	// result. A caller may depend on a callee declared later, so this is a
	// monotone interprocedural fixed point. Do not solve it by repeatedly
	// rescanning every selected function: computeParameterEffectFixedPoint
	// indexes direct and supported single-assignment call dependencies once
	// and only re-enqueues callers whose callee summary actually grew
	// (audit finding F11). This preserves declaration-order independence and
	// recursive convergence while avoiding whole-package rescans for a long
	// delegation chain.
	if err := b.computeParameterEffectFixedPoint(sources[:limit]); err != nil {
		return program, err
	}
	// Two further pre-passes, run in this order and each over every
	// function before the next begins, behind the "constructor-returned
	// objects" half of field/constructor ownership tracking
	// (docs/roadmap.md item 3) -- the same "isolated pre-pass, not folded
	// into buildFunction's main loop" reasoning computeParameterConsumption
	// above already documents, extended one step further: a constructor's
	// own returned-field shape (computeFieldOwnership) must be known
	// before any of its callers can be checked (computeConstructorCallerConsumption),
	// regardless of which one is declared first in source order, and every
	// caller must in turn be checked before buildFunction's real pass
	// below looks up the answer.
	for _, source := range sources[:limit] {
		if err := ctx.Err(); err != nil {
			return program, err
		}
		b.computeFieldOwnership(source)
	}
	if err := b.computeConstructorConsumptionFixedPoint(sources[:limit]); err != nil {
		return program, err
	}
	b.resolveImportedObligations()
	for _, source := range sources[:limit] {
		if err := ctx.Err(); err != nil {
			return program, err
		}
		fn := b.buildFunction(source)
		if b.err != nil {
			return program, b.err
		}
		program.Functions = append(program.Functions, fn)
	}
	for _, source := range lits[:litLimit] {
		if err := ctx.Err(); err != nil {
			return program, err
		}
		fn := b.buildFunction(source)
		if b.err != nil {
			return program, b.err
		}
		program.Functions = append(program.Functions, fn)
	}
	// Export returned-obligation facts only after all selected named
	// functions have reached their final cleanup/join state. This keeps
	// wrapper facts declaration-order independent.
	for i, source := range sources[:limit] {
		program.Functions[i].ReturnFieldSites = b.exportedReturnFieldSites(source.obj)
	}
	b.attachCallerFindings(&program)
	return program, nil
}

type cancelState struct {
	binding   model.CancelBinding
	ctxObj    types.Object
	cancelObj types.Object
	// acquireCall is the factory call (`context.WithCancel(...)`) that
	// created this cancel function: the point where the obligation to call
	// it begins. computeOrdering asks "does every path reach a call
	// AFTER this point", never "does every path from function entry",
	// since a path that never acquired the resource owes nothing (audit
	// finding F3). Nil for bindings with no local acquisition (parameters,
	// constructor-result stand-ins), which are never ordering-checked.
	acquireCall *ast.CallExpr
	// returned is set when the cancel function is returned from the
	// function (observeReturn). For a parameter this becomes EffectReturns.
	returned bool
	// mayCalls are calls to a callee whose own effect on the passed cancel
	// function is only EffectMay: it cancels on some of its paths. They are
	// not discharges (the condition inside the callee must not be erased),
	// and they are what lets computeOrdering say "called on some but not
	// every path" instead of staying silent (audit finding F6).
	mayCalls []*ast.CallExpr
	// recCalls are calls that pass this parameter on to a function in the
	// same recursion cycle as the one being analyzed; see isRecursivePass.
	recCalls []*ast.CallExpr
	// errObj is the error variable assigned by the same statement as the
	// cancel function, when the factory also returns an error (a
	// configured context wrapper returning `(ctx, cancel, err)`). On the
	// branch where it is non-nil the factory is assumed to have created
	// nothing to cancel; see errorBranchSkipper.
	errObj types.Object
	// callSites records every direct call to cancelObj itself (the "cancel-
	// call" evidence case in observeCall), in AST-node identity form rather
	// than just the span already on Evidence. computeOrdering
	// (docs/cfg-migration-plan.md, Phase 3 completion) uses this to find
	// which CFG block a candidate "stop signal" call landed in, via
	// Build's call-site map -- a lookup that needs the exact node, not a
	// span, since a defer-wrapped call's own span differs from its
	// underlying *ast.CallExpr's.
	callSites []*ast.CallExpr
	// pendingAliasEscapes records every other cancel binding this one's
	// cancel function was assigned into (`other := cancel` or `other =
	// cancel`), where that other identifier is itself a separately
	// tracked cancel binding rather than some arbitrary, untracked
	// variable. See resolveAliasEscapes for why this is deferred rather
	// than decided immediately in observeEscapeAssignment.
	pendingAliasEscapes []*cancelState
}

type groupState struct {
	group model.JoinGroup
	obj   types.Object
	// startCalls records every Add/Go call that starts worker accounting
	// for this group, in AST-node form. A group's join obligation begins
	// at such an event, not where the variable is declared or where the
	// function is entered; computeOrdering checks for a Wait() on every
	// path from each of these (audit finding F3).
	startCalls []*ast.CallExpr
	// returned, mayJoinCalls and helperJoinCalls mirror cancelState's
	// returned, mayCalls and the callee-must call sites: a group passed to
	// a helper that joins it on every path (helperJoinCalls, a discharge at
	// that call), on some paths only (mayJoinCalls, never a discharge), or
	// that returns it.
	returned         bool
	mayJoinCalls     []*ast.CallExpr
	helperJoinCalls  []*ast.CallExpr
	wrapperJoinCalls []*ast.CallExpr
	recCalls         []*ast.CallExpr
	// waitCallSites is the same kind of AST-node record as
	// cancelState.callSites above, for the same reason: finding each
	// Wait() call's CFG block by identity, not by span.
	waitCallSites []*ast.CallExpr
	// pendingAliasEscapes is groupState's analogue of
	// cancelState.pendingAliasEscapes above, for `other := &wg` / `other
	// = &wg` where other is itself a separately tracked group binding.
	pendingAliasEscapes []*groupState
}

// literalSources enumerates every function literal inside source's body, in
// source order with a literal before the literals nested in it, naming them
// as the Go toolchain does: `outer.func1`, `outer.func2`, and
// `outer.func1.1` for a literal inside the first one. The enumeration is
// stable for a given source text, which is what lets a finding in a closure
// keep its identity from run to run.
func literalSources(source funcSource) []funcSource {
	out, _ := literalSourcesContext(context.Background(), source)
	return out
}

func literalSourcesContext(ctx context.Context, source funcSource) ([]funcSource, error) {
	outer := source.decl.Name.Name
	if source.obj != nil {
		outer = source.obj.FullName()
	}
	var out []funcSource
	var walkErr error
	var walk func(parent string, nested bool, root ast.Node)
	walk = func(parent string, nested bool, root ast.Node) {
		if walkErr != nil {
			return
		}
		n := 0
		ast.Inspect(root, func(x ast.Node) bool {
			if walkErr != nil {
				return false
			}
			if err := ctx.Err(); err != nil {
				walkErr = err
				return false
			}
			lit, ok := x.(*ast.FuncLit)
			if !ok || x == root {
				return true
			}
			n++
			name := fmt.Sprintf("%s.func%d", parent, n)
			if nested {
				name = fmt.Sprintf("%s.%d", parent, n)
			}
			decl := &ast.FuncDecl{Name: ast.NewIdent(name), Type: lit.Type, Body: lit.Body}
			out = append(out, funcSource{decl: decl, lit: lit, name: name})
			walk(name, true, lit.Body)
			return false // nested literals were handled by the recursive walk
		})
	}
	walk(outer, false, source.decl.Body)
	return out, walkErr
}

// posRange is a half-open source range.
type posRange struct{ from, to token.Pos }

func (b *builder) inDeadLiteral(pos token.Pos) bool {
	for _, r := range b.deadLiterals {
		if pos >= r.from && pos < r.to {
			return true
		}
	}
	return false
}

// deadFuncLits returns the source ranges of function literals in body that
// can never run: a literal assigned to the blank identifier, or held by a
// local variable whose every use is itself a blank assignment. Defining a
// closure is not invoking it, so what such a literal's body does (a
// captured cancel function called inside it, say) must not discharge any
// outer obligation (audit finding F5).
//
// This helper is deliberately only the cheap "definitely never runs"
// classifier used by a few pre-passes.  The main owner walk no longer treats
// every other literal as if its body executed: synchronous IIFEs and
// single-assignment stored calls are summarized at their actual invocation
// call sites, while a callback passed elsewhere is an ownership hand-off and
// an uninvoked local literal discharges nothing (audit finding F5).
func (b *builder) deadFuncLits(body *ast.BlockStmt) []posRange {
	if body == nil {
		return nil
	}
	info := b.in.Info
	isBlank := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "_"
	}
	var dead []posRange
	held := map[types.Object]*ast.FuncLit{} // local variable -> the literal it was initialized with
	blankUse := map[*ast.Ident]bool{}       // identifiers appearing as the whole RHS of `_ = x`
	record := func(lhs, rhs ast.Expr) {
		if lit, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
			if isBlank(lhs) {
				dead = append(dead, posRange{lit.Pos(), lit.End()})
			} else if id, ok := lhs.(*ast.Ident); ok {
				if v, ok := info.ObjectOf(id).(*types.Var); ok {
					held[v] = lit
				}
			}
			return
		}
		if id, ok := ast.Unparen(rhs).(*ast.Ident); ok && isBlank(lhs) {
			blankUse[id] = true
		}
	}
	b.inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if (x.Tok == token.ASSIGN || x.Tok == token.DEFINE) && len(x.Lhs) == len(x.Rhs) {
				for i := range x.Lhs {
					record(x.Lhs[i], x.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(x.Names) == len(x.Values) {
				for i := range x.Names {
					record(x.Names[i], x.Values[i])
				}
			}
		}
		return true
	})
	if len(held) > 0 {
		alive := map[types.Object]bool{}
		b.inspect(body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if obj := info.Uses[id]; obj != nil && held[obj] != nil && !blankUse[id] {
					alive[obj] = true
				}
			}
			return true
		})
		for obj, lit := range held {
			if !alive[obj] {
				dead = append(dead, posRange{lit.Pos(), lit.End()})
			}
		}
	}
	return dead
}

func (b *builder) buildFunction(source funcSource) model.Function {
	fd := source.decl
	name := fd.Name.Name
	if source.obj != nil {
		name = source.obj.FullName()
	}
	fn := model.Function{Name: name, Span: b.span(fd)}
	fn.ParamEffects = b.exportedParamEffects(fd)
	fn.ParamDoneEffects = b.exportedParamDoneEffects(fd)
	contexts := map[types.Object]string{}
	b.collectContextParams(fd.Type, contexts)
	states, groups := b.collectBindings(fd, contexts)
	if b.cancelled() {
		return fn
	}
	if source.lit != nil {
		// A literal owns only what it declares. A cancel function or group
		// that is assigned inside it but declared outside is used outside
		// too, where this unit cannot see, so judging it here would report
		// uses it never saw (audit finding F5).
		states, groups = b.declaredWithin(source.lit, states, groups)
	}
	b.deadLiterals = b.deadFuncLits(fd.Body)
	if b.cancelled() {
		return fn
	}
	defer func() { b.deadLiterals = nil }()

	fn.BodyLifecycle = b.newLifecycleSummary(fd.Body, contexts, "function-body", b.span(fd.Body), false)
	var err error
	fn.BodyLifecycle.CFG, _, err = flowgraph.BuildContext(b.ctx, name, b.in.Fset, fd.Body, b.in.Info, b.trustedTerminator(contexts))
	if err != nil {
		b.err = err
		return fn
	}
	b.collectObligations = true
	b.observeFunctionBody(fd.Body, contexts, states, groups, &fn, source.obj)
	if b.cancelled() {
		return fn
	}
	b.collectObligations = false
	b.markFieldGroupEscapes(fd.Body, groups)
	if b.cancelled() {
		return fn
	}
	resolveAliasEscapes(states, groups)
	groupIndex := buildGroupBalanceIndex(fd.Body, groups, b.in.Info)
	b.computeGroupBalances(groups, fd.Body, b.in.Info, groupIndex)
	b.computeGroupRoundBalances(groups, fd.Body, b.in.Info, groupIndex)
	if b.cancelled() {
		return fn
	}
	// computeOrdering needs real control-flow reachability, not
	// fn.BodyLifecycle.CFG's own trusted-stop edges: those model "a call
	// receiving a tracked context is trusted to be able to end the
	// worker", calibrated for LL1002's loop-escape question, where an
	// assumed extra edge to the function's exit is a reasonable
	// abstraction. It is not a reasonable one here -- ReachableAvoiding
	// asks "is there a path from entry to exit that skips this call", and
	// the assumed edge out of the extremely common `ctx, cancel :=
	// context.WithCancel(parent)` idiom would be exactly such a path,
	// making every cleanup look skippable. (The trusted call itself no
	// longer hides the code after it -- see internal/cfg's Build -- but
	// the extra exit edge still would distort this question.) So this
	// uses the body's cached purely structural CFG (nil trust predicate)
	// rather than fn.BodyLifecycle.CFG. Earlier pre-passes may already have
	// built this graph, so ordering does not allocate another copy (audit
	// finding F11).
	orderingCFG, orderingCallBlocks, err := b.structuralCFG(name, fd.Body)
	if err != nil {
		b.err = err
		return fn
	}
	b.computeOrdering(groups, states, fd.Body, orderingCFG, orderingCallBlocks)
	if b.cancelled() {
		return fn
	}
	b.recordReturnObligations(states, groups)
	b.resolveObligations()
	if source.obj != nil {
		b.summaries[source.obj] = cloneGoroutine(fn.BodyLifecycle)
	}

	for _, name := range contexts {
		fn.Contexts = append(fn.Contexts, name)
	}
	sort.Strings(fn.Contexts)
	for _, s := range states {
		fn.Cancels = append(fn.Cancels, s.binding)
	}
	for _, g := range groups {
		fn.Groups = append(fn.Groups, g.group)
	}
	sort.Slice(fn.Cancels, func(i, j int) bool { return fn.Cancels[i].Span.StartOffset < fn.Cancels[j].Span.StartOffset })
	sort.Slice(fn.Groups, func(i, j int) bool { return fn.Groups[i].Span.StartOffset < fn.Groups[j].Span.StartOffset })

	if source.lit != nil {
		// What the declaration that contains this literal already reports,
		// it reports once: its walk descends into closures for goroutine
		// starts, and its summary describes the whole body. The literal
		// unit exists for the cancel and join-group bindings declared in
		// it, so nothing else is carried (and nothing is reported twice).
		fn.Goroutines = nil
		fn.BodyLifecycle = model.Goroutine{}
		fn.ParamEffects = nil
		fn.ParamDoneEffects = nil
		return fn
	}
	if b.in.CollectIR {
		ir, err := localssa.BuildContext(b.ctx, name, fd.Body, b.in.Info)
		if err != nil {
			b.err = err
			return fn
		}
		fn.IR = make([]model.Instruction, 0, len(ir.Instructions))
		for _, in := range ir.Instructions {
			fn.IR = append(fn.IR, model.Instruction{
				Index: in.Index, Op: string(in.Op), Span: spanPositions(b.in.Fset, in.Pos, in.End),
				Callee: in.Callee, Defines: append([]string(nil), in.Defines...), Uses: append([]string(nil), in.Uses...),
			})
		}
	}
	return fn
}

// declaredWithin keeps the bindings whose variable is declared inside lit.
// A blank cancel result has no variable and is always local to the
// statement that discarded it.
func (b *builder) declaredWithin(lit *ast.FuncLit, states []*cancelState, groups []*groupState) ([]*cancelState, []*groupState) {
	inside := func(obj types.Object) bool {
		return obj.Pos() >= lit.Body.Pos() && obj.Pos() < lit.Body.End()
	}
	var ks []*cancelState
	for _, s := range states {
		if s.cancelObj == nil || inside(s.cancelObj) {
			ks = append(ks, s)
		}
	}
	var kg []*groupState
	for _, g := range groups {
		if g.obj == nil || inside(g.obj) {
			kg = append(kg, g)
		}
	}
	return ks, kg
}

func (b *builder) collectContextParams(ft *ast.FuncType, contexts map[types.Object]string) {
	if ft == nil || ft.Params == nil {
		return
	}
	for _, field := range ft.Params.List {
		for _, id := range field.Names {
			obj := b.in.Info.Defs[id]
			if obj != nil && isContextType(obj.Type(), b.contextInterface) {
				contexts[obj] = id.Name
			}
		}
	}
}

// collectBindings combines cancellation and join-group definition discovery in
// one traversal. Nested function literals have independent locals and are not
// folded into the enclosing function's ownership model.
// isCancelFuncType reports whether t is context.CancelFunc, context's
// related CancelCauseFunc, or a plausible stand-in for one: any function
// type with no results and at most one parameter. The permissive fallback
// exists because a configured context_wrapper is not required to use the
// named context types, only to behave like context.WithCancel: return a
// context alongside a callable that ends it.
func isCancelFuncType(t types.Type) bool {
	if t == nil {
		return false
	}
	if named, ok := t.(*types.Named); ok {
		if obj := named.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "context" &&
			(obj.Name() == "CancelFunc" || obj.Name() == "CancelCauseFunc") {
			return true
		}
	}
	sig, ok := t.Underlying().(*types.Signature)
	return ok && sig.Results().Len() == 0 && sig.Params().Len() <= 1
}

// contextFactoryRoles finds which results of a context-factory call are the
// context and the cancel function by their static types rather than by
// position. context.WithCancel's own signature happens to return them in
// (context, cancel) order, which is also the near-universal convention for
// wrapper functions that mimic it, but nothing here assumes that order: a
// wrapper is free to return them in either order, and free to return
// additional results (e.g. a trailing error) as long as exactly one result
// is context-typed and exactly one other result looks like a cancel
// function. Returns -1, -1 if the roles can't be identified with
// confidence; collectBindings treats that as "not a recognized factory
// shape" and does not guess.
func contextFactoryRoles(callType types.Type, contextInterface *types.Interface) (ctxIdx, cancelIdx int) {
	ctxIdx, cancelIdx = -1, -1
	tuple, ok := callType.(*types.Tuple)
	if !ok {
		return
	}
	for i := 0; i < tuple.Len(); i++ {
		if isContextType(tuple.At(i).Type(), contextInterface) {
			ctxIdx = i
			break
		}
	}
	if ctxIdx == -1 {
		return
	}
	if tuple.Len() == 2 {
		cancelIdx = 1 - ctxIdx
		return
	}
	for i := 0; i < tuple.Len(); i++ {
		if i == ctxIdx {
			continue
		}
		if isCancelFuncType(tuple.At(i).Type()) {
			cancelIdx = i
			return
		}
	}
	return
}

// cancelCallableWithoutArguments reports whether the cancel function at
// index idx of a factory call's result tuple can be invoked as `f()`: the
// suggested fix defers exactly that. A context.CancelCauseFunc takes the
// cause as an argument, so the same edit would not compile.
func cancelCallableWithoutArguments(t types.Type, idx int) bool {
	tuple, ok := t.(*types.Tuple)
	if !ok || idx < 0 || idx >= tuple.Len() {
		return false
	}
	sig, ok := tuple.At(idx).Type().Underlying().(*types.Signature)
	return ok && sig.Params().Len() == 0
}

// fixableAssignments returns the short assignments in fd where rewriting
// `ctx, _ := factory(...)` into `ctx, name := factory(...); defer name()`
// is valid Go that preserves the resource's scope and lifetime. An
// assignment qualifies only when it is a standalone statement in a
// statement list (a block, `case` or `select` clause body), which excludes
// the init statements of `if`, `for`, `switch` and `type switch`, where
// inserting `; defer ...` would not even parse, and it qualifies only when
// nothing around it can run it more than once per call: not inside a `for`
// or `range` body, not under a label, and not in a function that uses
// `goto` at all. A `defer` runs when the function returns, so in a loop it
// would retain every iteration's context until then instead of releasing
// each one, which is the very leak the diagnostic is about. Function
// literals are not entered (their bodies are not analyzed here).
func (b *builder) fixableAssignments(fd *ast.FuncDecl) map[*ast.AssignStmt]bool {
	out := map[*ast.AssignStmt]bool{}
	if fd.Body == nil {
		return out
	}
	usesGoto := false
	var stack []ast.Node
	b.inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if br, ok := n.(*ast.BranchStmt); ok && br.Tok == token.GOTO {
			usesGoto = true
		}
		stack = append(stack, n)
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(stack) < 2 {
			return true
		}
		switch stack[len(stack)-2].(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
		default:
			return true // if/for/switch init, labeled statement, etc.
		}
		for _, anc := range stack[:len(stack)-1] {
			switch anc.(type) {
			case *ast.ForStmt, *ast.RangeStmt, *ast.LabeledStmt:
				return true
			}
		}
		out[as] = true
		return true
	})
	if usesGoto {
		return map[*ast.AssignStmt]bool{}
	}
	return out
}

// fixable computes fixableAssignments at most once per function, on the
// first blank-cancel assignment that needs it.
func (b *builder) fixable(fd *ast.FuncDecl, cache *map[*ast.AssignStmt]bool) map[*ast.AssignStmt]bool {
	if *cache == nil {
		*cache = b.fixableAssignments(fd)
	}
	return *cache
}

func (b *builder) collectBindings(fd *ast.FuncDecl, contexts map[types.Object]string) ([]*cancelState, []*groupState) {
	var states []*cancelState
	var groups []*groupState
	seenGroups := map[types.Object]bool{}
	var allNames map[string]bool         // computed only for the rare blank-cancel fix
	var fixable map[*ast.AssignStmt]bool // computed only for the rare blank-cancel fix

	b.inspect(fd.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt, *ast.ValueSpec:
			var lhs, rhs []ast.Expr
			var assignment *ast.AssignStmt
			switch x := x.(type) {
			case *ast.AssignStmt:
				assignment, lhs, rhs = x, x.Lhs, x.Rhs
			case *ast.ValueSpec:
				lhs, rhs = valueSpecLHS(x), x.Values
			}
			if len(rhs) != 1 || len(lhs) < 2 {
				break
			}
			call, ok := rhs[0].(*ast.CallExpr)
			if !ok {
				break
			}
			factory := b.callName(call)
			if !b.isContextFactory(factory) {
				break
			}
			ctxIdx, cancelIdx := contextFactoryRoles(b.in.Info.TypeOf(call), b.contextInterface)
			if ctxIdx == -1 || cancelIdx == -1 || ctxIdx >= len(lhs) || cancelIdx >= len(lhs) {
				break // roles could not be identified by type; do not guess positionally
			}
			ctxID, ctxOK := lhs[ctxIdx].(*ast.Ident)
			cancelID, cancelOK := lhs[cancelIdx].(*ast.Ident)
			if !ctxOK || !cancelOK {
				break // field/container ownership is explicit and not guessed
			}
			state := &cancelState{binding: model.CancelBinding{Factory: factory, Span: b.span(x)}, acquireCall: call, errObj: b.errorLHSObject(lhs)}
			if ctxID.Name != "_" {
				state.ctxObj = b.in.Info.ObjectOf(ctxID)
				state.binding.ContextName = ctxID.Name
				if state.ctxObj != nil {
					contexts[state.ctxObj] = ctxID.Name
				}
			}
			if cancelID.Name == "_" {
				state.binding.Discarded = true
				// The automatic edit is emitted only where the exact
				// transformation is known to be valid Go that keeps the
				// resource's scope and lifetime: see fixableAssignments
				// and cancelCallableWithoutArguments (audit finding F4).
				// Everywhere else the diagnostic stands without a fix.
				if assignment != nil && assignment.Tok == token.DEFINE && cancelCallableWithoutArguments(b.in.Info.TypeOf(call), cancelIdx) && b.fixable(fd, &fixable)[assignment] {
					if allNames == nil {
						allNames = identifierNames(fd)
					}
					name := uniqueName("lifelineCancel", allNames)
					allNames[name] = true // a second fix in this function must not reuse (or shadow) it
					state.binding.SuggestedFix = &model.SuggestedFix{
						Message: "retain and defer the cancellation function",
						Edits: []model.FixEdit{
							{Span: b.span(cancelID), NewText: name},
							{Span: zeroWidthAtEnd(b.span(assignment)), NewText: "; defer " + name + "()"},
						},
					}
				}
				state.binding.Evidence = append(state.binding.Evidence, model.Evidence{Kind: "discard", Message: "the cancellation result is assigned to the blank identifier", Span: ptrSpan(b.span(cancelID))})
			} else {
				state.cancelObj = b.in.Info.ObjectOf(cancelID)
				state.binding.CancelName = cancelID.Name
				if isNamedResult(fd.Type, state.cancelObj, b.in.Info) {
					state.binding.Escapes = true
					state.binding.Evidence = append(state.binding.Evidence, model.Evidence{Kind: "return-ownership", Message: "cancellation function is returned to the caller", Span: ptrSpan(b.span(cancelID))})
				}
			}
			states = append(states, state)
		case *ast.Ident:
			if x.Name == "_" {
				break
			}
			obj := b.in.Info.Defs[x]
			if obj == nil || seenGroups[obj] {
				break
			}
			kind := groupKind(obj.Type())
			if kind == "" {
				// Not itself a group -- but a local struct variable
				// whose own direct fields include group-typed ones
				// (`var w struct{ a, b sync.WaitGroup }`) is, for each
				// such field, its own independent group with no
				// declaring identifier anywhere in the source (audit
				// item #6). Mint one synthetic identity per field
				// (fieldGroupObject) so resolveGroupReceiver can later
				// correlate `w.a.Add(...)`/`w.a.Wait()` back to it.
				// Limited to a *local variable* with a struct or
				// struct-pointer type: a function parameter's own
				// declaring identifier lives in fd.Type.Params, outside
				// the body this walk covers.
				if _, isVar := obj.(*types.Var); isVar {
					seenGroups[obj] = true
					for _, f := range structGroupFields(obj.Type()) {
						fieldKind := groupKind(f.Type())
						synth := b.fieldGroupObject(obj, f.Name(), f.Type())
						groups = append(groups, &groupState{obj: synth, group: model.JoinGroup{Kind: fieldKind, Name: x.Name + "." + f.Name(), Span: b.span(x)}})
					}
				}
				break
			}
			seenGroups[obj] = true
			groups = append(groups, &groupState{obj: obj, group: model.JoinGroup{Kind: kind, Name: x.Name, Span: b.span(x)}})
		}
		return true
	})
	return states, groups
}

// closureCallTarget resolves a call of a function literal either directly
// (`func(){...}()`) or through the same narrow, single-assignment local
// variable shape used elsewhere in the frontend (`f := func(){...}; f()`).
// It intentionally does not follow arbitrary aliases or function-valued
// fields: those remain ownership transfers/unknowns rather than invented
// invocations (audit finding F5).
func closureValueTarget(expr ast.Expr, info *types.Info, singleAssign map[types.Object]ast.Expr) *ast.FuncLit {
	if expr == nil {
		return nil
	}
	if lit, ok := ast.Unparen(expr).(*ast.FuncLit); ok {
		return lit
	}
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return nil
	}
	obj := info.ObjectOf(id)
	if obj == nil {
		return nil
	}
	lit, _ := ast.Unparen(singleAssign[obj]).(*ast.FuncLit)
	return lit
}

func closureCallTarget(call *ast.CallExpr, info *types.Info, singleAssign map[types.Object]ast.Expr) *ast.FuncLit {
	if call == nil {
		return nil
	}
	return closureValueTarget(call.Fun, info, singleAssign)
}

// objectReferencedInLiteral reports whether lit closes over obj.  It does
// not treat a declaration of a same-named inner object as a capture because
// identity comes from go/types rather than spelling.
func objectReferencedInLiteral(lit *ast.FuncLit, obj types.Object, info *types.Info) bool {
	if lit == nil || obj == nil {
		return false
	}
	found := false
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if nested, ok := n.(*ast.FuncLit); ok && nested != lit {
			// A nested closure is a further transfer unless its invocation is
			// separately modeled inside this literal.  The summary below marks
			// such a reference opaque, so there is no need to descend here.
			return false
		}
		if id, ok := n.(*ast.Ident); ok && info.Uses[id] == obj {
			found = true
			return false
		}
		return true
	})
	return found
}

// argumentEffectsWithTargets is argumentEffects with an explicit local
// single-assignment environment.  Closure summaries need the assignments
// from the literal body, while the enclosing function's normal walk keeps
// its own environment in b.singleAssignTargets.
func (b *builder) argumentEffectsWithTargets(call *ast.CallExpr, obj types.Object, singleAssign map[types.Object]ast.Expr) (effect model.ParamEffect, verified, pending bool) {
	funcObj := b.resolveCalleeFuncWithTargets(call.Fun, singleAssign)
	if funcObj == nil {
		return 0, false, false
	}
	index := argumentIndexOf(call, obj, funcObj, b.in.Info, singleAssign)
	if index == -1 {
		return 0, false, false
	}
	if decl := b.funcs[funcObj]; decl != nil {
		paramObj := paramObjectAtIndex(b.in.Info, decl, index)
		if paramObj == nil {
			return 0, false, false
		}
		paramEffect, known := b.paramEffects[paramObj]
		return paramEffect, known, !known
	}
	if b.in.LookupParamEffects != nil {
		if paramEffect, known := b.in.LookupParamEffects(funcObj, index); known {
			return paramEffect, true, false
		}
	}
	if b.in.LookupParamConsumption != nil {
		if consumed, known := b.in.LookupParamConsumption(funcObj, index); known {
			if consumed {
				return model.EffectOpaque, true, false
			}
			return 0, true, false
		}
	}
	return 0, false, false
}

// resolveCalleeFuncWithTargets is resolveCalleeFunc parameterized by the
// single-assignment environment used for a particular body.
func (b *builder) resolveCalleeFuncWithTargets(fun ast.Expr, singleAssign map[types.Object]ast.Expr) *types.Func {
	if fn, ok := calledObject(fun, b.in.Info).(*types.Func); ok {
		return fn
	}
	id, ok := ast.Unparen(fun).(*ast.Ident)
	if !ok {
		return nil
	}
	obj := b.in.Info.ObjectOf(id)
	if obj == nil {
		return nil
	}
	target, ok := ast.Unparen(singleAssign[obj]).(*ast.Ident)
	if !ok {
		return nil
	}
	fn, _ := b.in.Info.ObjectOf(target).(*types.Func)
	return fn
}

// closureCaptureEffect summarizes what one invocation of lit does to a
// captured outer lifecycle object.  Calls are interpreted in the literal's
// own structural CFG; the resulting effect is later applied at the OUTER
// invocation call site.  This is the essential F5 distinction: defining a
// closure, or merely finding cleanup text inside it, is not an event in the
// owner's control flow.
//
// kind is "cancel" for a context.CancelFunc-like value or a group kind for
// WaitGroup/errgroup.  The summary deliberately follows only direct calls
// and the same parameter-effect contracts already supported for ordinary
// helpers.  Nested closure capture or an unresolvable hand-off widens to
// EffectOpaque rather than pretending cleanup happened.
func (b *builder) closureCaptureEffect(lit *ast.FuncLit, obj types.Object, kind string) model.ParamEffect {
	if lit == nil || lit.Body == nil || obj == nil || !objectReferencedInLiteral(lit, obj, b.in.Info) {
		return 0
	}
	g, sites, err := b.structuralCFG("closure-capture", lit.Body)
	if err != nil {
		b.err = err
		return 0
	}
	localAssign := singleAssignmentTargets(lit.Body, b.in.Info)
	deferred := deferredCallSet(lit.Body)
	var discharge, may []*ast.CallExpr
	opaque := false

	var walk func(ast.Node)
	walk = func(root ast.Node) {
		if root == nil || b.cancelled() {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			if n == nil || b.cancelled() {
				return false
			}
			if nested, ok := n.(*ast.FuncLit); ok && nested != lit {
				if objectReferencedInLiteral(nested, obj, b.in.Info) {
					opaque = true
				}
				return false
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				if kind == "cancel" {
					if calledObject(x.Fun, b.in.Info) == obj {
						discharge = append(discharge, x)
						return true
					}
				} else if b.resolveGroupReceiver(x.Fun) == obj && selectorMethod(x.Fun) == "Wait" {
					discharge = append(discharge, x)
					return true
				}
				args := objectsUsedInExpressions(x.Args, b.in.Info, true)
				if hasObject(args, obj) || spreadArgumentContains(x, obj, b.in.Info, localAssign) {
					if eff, verified, _ := b.argumentEffectsWithTargets(x, obj, localAssign); verified {
						switch {
						case eff.Has(model.EffectMust):
							discharge = append(discharge, x)
						case eff.Has(model.EffectMay):
							may = append(may, x)
						}
						if eff.Hands() {
							opaque = true
						}
					} else {
						opaque = true
					}
				}
			case *ast.ReturnStmt:
				if hasObject(objectsUsedInExpressions(x.Results, b.in.Info, true), obj) {
					opaque = true
				}
			case *ast.SendStmt:
				if directlyTransferredObject(x.Value, b.in.Info) == obj {
					opaque = true
				}
			}
			return true
		})
	}
	walk(lit.Body)

	var effect model.ParamEffect
	reach := g.Reachable(g.Entry)
	live := make([]*ast.CallExpr, 0, len(discharge))
	for _, c := range discharge {
		if site, ok := sites[c]; ok && reach[site.Block] && !site.Async {
			live = append(live, c)
		} else if ok && site.Async && kind == "cancel" {
			opaque = true
		}
	}
	liveMay := false
	for _, c := range may {
		if site, ok := sites[c]; ok && reach[site.Block] && !site.Async {
			liveMay = true
			break
		}
	}
	if len(live) > 0 || liveMay {
		effect |= model.EffectMay
	}
	if len(live) > 0 {
		plain, deferredSites := splitDeferred(live, deferred, sites)
		origin := []flowgraph.CallSite{{Block: g.Entry, Index: -1}}
		if bypassed, known := liveExitReachable(g, origin, plain, deferredSites, nil); known && !bypassed {
			effect |= model.EffectMust
		}
	}
	if opaque {
		effect |= model.EffectOpaque
	}
	return effect
}

// closureGroupStarts counts directly visible worker-start operations on a
// captured group in one literal invocation.  It deliberately does not descend
// into nested literals: those have their own invocation semantics.  Mapping
// these starts to the outer invocation site preserves the pre-F5 ability to
// notice a group started inside a goroutine literal without pretending the
// inner Add/Go node itself belongs to the owner's CFG.
func (b *builder) closureGroupStarts(lit *ast.FuncLit, obj types.Object) int {
	if lit == nil || lit.Body == nil || obj == nil {
		return 0
	}
	starts := 0
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if nested, ok := n.(*ast.FuncLit); ok && nested != lit {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || b.resolveGroupReceiver(call.Fun) != obj {
			return true
		}
		switch selectorMethod(call.Fun) {
		case "Add", "Go":
			starts++
		}
		return true
	})
	return starts
}

// observeClosureArgumentTransfers records ownership movement when a closure
// value capturing a cancel function is passed to another call.  We do not
// claim the callback ran; we only stop attributing the captured cleanup to
// the current owner.  This preserves the analyzer's conservative hand-off
// semantics while fixing the old, stronger (and incorrect) claim that text
// inside the callback was an observed cancel call.
func (b *builder) observeClosureArgumentTransfers(call *ast.CallExpr, cancels []*cancelState) {
	for _, arg := range call.Args {
		lit := closureValueTarget(arg, b.in.Info, b.singleAssignTargets)
		if lit == nil {
			continue
		}
		for _, c := range cancels {
			if c.cancelObj == nil || !objectReferencedInLiteral(lit, c.cancelObj, b.in.Info) {
				continue
			}
			c.binding.Escapes = true
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "closure-transfer", Message: "a closure capturing the cleanup value is passed to another call; ownership is transferred without claiming the callback was invoked", Span: ptrSpan(b.span(call))})
		}
	}
}

// applyClosureInvocation applies a literal's capture effects at the call
// expression that actually invokes it.  This makes the owner's existing
// acquisition-relative/all-path machinery reason about the invocation's
// true position rather than an unreachable inner call node.
func (b *builder) applyClosureInvocation(call *ast.CallExpr, lit *ast.FuncLit, async bool, cancels []*cancelState, groups []*groupState) {
	for _, c := range cancels {
		if c.cancelObj == nil {
			continue
		}
		eff := b.closureCaptureEffect(lit, c.cancelObj, "cancel")
		if eff == 0 {
			continue
		}
		if async {
			// A started goroutine owns the captured cleanup; do not claim the
			// call happened before the owner returned.
			c.binding.Escapes = true
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "closure-transfer", Message: "cleanup is captured by an asynchronously started closure; ownership is transferred, not treated as a call in this function", Span: ptrSpan(b.span(call))})
			continue
		}
		if eff.Hands() {
			c.binding.Escapes = true
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "closure-transfer", Message: "an invoked closure hands the cleanup value onward; ownership is transferred rather than treated as discharged here", Span: ptrSpan(b.span(call))})
		}
		switch {
		case eff.Has(model.EffectMust):
			c.binding.Called = true
			c.callSites = append(c.callSites, call)
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "closure-consumes", Message: "the invoked closure calls the cleanup value on every path", Span: ptrSpan(b.span(call))})
		case eff.Has(model.EffectMay):
			c.binding.Called = true
			c.mayCalls = append(c.mayCalls, call)
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "closure-may-consume", Message: "the invoked closure calls the cleanup value only on some of its paths", Span: ptrSpan(b.span(call))})
		}
	}
	for _, gr := range groups {
		if gr.obj == nil {
			continue
		}
		if starts := b.closureGroupStarts(lit, gr.obj); starts > 0 {
			gr.group.Starts += starts
			gr.startCalls = append(gr.startCalls, call)
			gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "closure-worker-start", Message: "the invoked closure starts worker accounting for this captured group", Span: ptrSpan(b.span(call))})
		}
		if async {
			continue // an async Wait does not join before the owner returns
		}
		eff := b.closureCaptureEffect(lit, gr.obj, gr.group.Kind)
		if eff == 0 {
			continue
		}
		switch {
		case eff.Has(model.EffectMust):
			gr.group.Joined = true
			gr.helperJoinCalls = append(gr.helperJoinCalls, call)
			gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "closure-joins", Message: "the invoked closure joins the group on every path", Span: ptrSpan(b.span(call))})
		case eff.Has(model.EffectMay):
			gr.group.Joined = true
			gr.mayJoinCalls = append(gr.mayJoinCalls, call)
			gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "closure-may-join", Message: "the invoked closure joins the group only on some of its paths", Span: ptrSpan(b.span(call))})
		case eff.Hands():
			// Preserve literal count/ordering diagnostics exactly as the
			// ordinary parameter hand-off path does: this is not a verified
			// Wait, but ownership may have moved.
			gr.group.Joined = true
			gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "closure-transfer", Message: "the invoked closure hands the group onward; treated as transferred without a verified join", Span: ptrSpan(b.span(call))})
		}
	}
}

func (b *builder) observeFunctionBody(body *ast.BlockStmt, contexts map[types.Object]string, cancels []*cancelState, groups []*groupState, fn *model.Function, fnObj *types.Func) {
	launchTargets := map[types.Object]ast.Expr{}
	b.singleAssignTargets = collectAssignmentTargets(body, b.in.Info, launchTargets)
	observeGo := func(stmt *ast.GoStmt) {
		lit := closureCallTarget(stmt.Call, b.in.Info, launchTargets)
		g := b.buildGoroutine(stmt, stmt.Call, lit, contexts, "go")
		fn.Goroutines = append(fn.Goroutines, g)
		b.markChildUses(stmt.Call, lit, cancels)
	}
	asyncClosureCalls := b.asyncCalls
	// Field/constructor ownership tracking (docs/roadmap.md item 3): find
	// every "stored struct" or "constructor" field-capture shape in body
	// up front, before the main traversal below runs, so the generic
	// unconditional composite-literal/return escape fallbacks
	// (observeContainerEscape, observeReturn) know via claimed which
	// specific bindings not to mark Escapes=true for -- their fate is
	// instead settled by resolveFieldCaptures at the end of this
	// function, once the whole body has been seen.
	captures, claimed := b.collectFieldCaptures(body, cancels, groups)
	// Same reasoning, for the same reason, for the direct-parameter-
	// passing spread case (argumentIndexOf/compositeLitOf): a cancel
	// placed in a composite literal that is itself spread into some
	// call's variadic argument is also, unavoidably, "stored in a
	// composite literal" as far as observeContainerEscape's generic walk
	// is concerned, and would otherwise be marked transferred before
	// observeCall's own, more precise argumentConsumed check ever gets a
	// say -- this claim just defers to that more precise check once the
	// call node is actually visited, below; it does not decide the
	// verdict itself.
	collectSpreadClaims(body, cancels, b.in.Info, b.singleAssignTargets, claimed)
	// Same claimed mechanism again, this time for the slice/map half of
	// "storing a cancel/group value into an arbitrary container is still
	// treated as an unverified ownership transfer" (docs/limitations.md):
	// a cancel value placed into a slice or map literal that is itself
	// assigned, exactly once, to a local variable later ranged over and
	// called is verified directly by collectContainerCaptures, which also
	// claims it so observeContainerEscape's generic fallback doesn't
	// pre-empt that verdict with an unconditional "transferred" the
	// moment the literal is seen.
	b.collectContainerCaptures(body, cancels, b.in.Info, b.singleAssignTargets, claimed)
	// The same traversal observes lifecycle uses and goroutine start sites. A
	// small depth stack keeps the enclosing function's own termination summary
	// from inheriting loops or exits from nested function literals.
	funcDepth := 0
	var nodeIsFuncLit []bool
	labels := labeledLoops(body)
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			last := len(nodeIsFuncLit) - 1
			if last >= 0 {
				if nodeIsFuncLit[last] {
					funcDepth--
				}
				nodeIsFuncLit = nodeIsFuncLit[:last]
			}
			return true
		}
		_, isFuncLit := n.(*ast.FuncLit)
		nodeIsFuncLit = append(nodeIsFuncLit, isFuncLit)
		if isFuncLit {
			funcDepth++
		}
		if funcDepth == 0 {
			b.observeLifecycleNode(n, contexts, labels, &fn.BodyLifecycle)
		}
		if b.inDeadLiteral(n.Pos()) {
			return true // a literal that never runs has no effects (see deadFuncLits)
		}
		// Nested literal bodies are separate control-flow units.  Keep
		// descending so nested goroutines are still attributed to the
		// enclosing declaration, but never let ordinary calls/returns/
		// assignments inside the literal directly mutate the OUTER
		// obligation state.  A real invocation is summarized and applied at
		// its call site below (audit finding F5).
		if funcDepth > 0 {
			if x, ok := n.(*ast.GoStmt); ok {
				observeGo(x)
			}
			return true
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			// Passing a closure that captures cleanup is an ownership transfer
			// regardless of whether the callee is itself another local closure.
			// Keep that question separate from applying the invoked closure's own
			// capture effects below.
			b.observeClosureArgumentTransfers(x, cancels)
			if lit := closureCallTarget(x, b.in.Info, b.singleAssignTargets); lit != nil {
				b.applyClosureInvocation(x, lit, asyncClosureCalls[x], cancels, groups)
			}
			// A local literal may also receive tracked cleanup through a formal
			// argument. applyClosureInvocation summarizes captures only, so the
			// normal argument-transfer path must still run for every call.
			b.observeCall(x, cancels, groups, asyncClosureCalls[x])
			if b.isConfigured(x, b.startWrappers) {
				if target := firstStartTarget(x.Args, b.in.Info); target != nil {
					g := b.buildGoroutine(x, &ast.CallExpr{Fun: target}, nil, contexts, "configured-start")
					fn.Goroutines = append(fn.Goroutines, g)
					b.markChildUses(x, nil, cancels)
				}
			}
		case *ast.ReturnStmt:
			b.observeReturn(x, cancels, groups, claimed)
		case *ast.AssignStmt:
			b.observeEscapeAssignment(x, cancels, groups)
		case *ast.SendStmt:
			// Sending the cancel function itself through a channel transfers
			// ownership to the receiver. Merely mentioning it while computing a
			// different sent value does not: `ch <- helper(cancel)` transfers the
			// helper's result, not cancel. We intentionally stop at this direct
			// syntactic handoff; recovering aliases at the receiving side would
			// require the broader alias analysis outside Lifeline's model.
			sentObj := directlyTransferredObject(x.Value, b.in.Info)
			for _, c := range cancels {
				if c.cancelObj == nil || sentObj != c.cancelObj {
					continue
				}
				c.binding.Escapes = true
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "channel-transfer", Message: "cleanup is sent through a channel; ownership is transferred to the receiver", Span: ptrSpan(b.span(x))})
			}
		case *ast.CompositeLit:
			b.observeContainerEscape(x, cancels, groups, claimed)
		case *ast.ValueSpec:
			b.observeContainerEscape(x, cancels, groups, claimed)
		case *ast.GoStmt:
			observeGo(x)
		}
		return true
	})
	b.resolveFieldCaptures(fnObj, body, captures)
	b.singleAssignTargets = nil
}

// computeParameterEffectFixedPoint solves the same monotone parameter-
// effect and WaitGroup-Done equations as the old whole-package sweep, but
// revisits only functions whose inputs can have changed. Every selected
// function is evaluated once initially. If its summary grows, only its
// same-package callers are re-enqueued. A recursive edge naturally puts a
// function/SCC back on the queue until it stabilizes.
//
// The reverse dependency index intentionally mirrors the call shapes the
// effect analysis can resolve: ordinary direct functions/methods plus the
// narrow single-assignment function-variable form supported by
// resolveCalleeFunc. Over-approximating dependencies is harmless (it only
// causes an extra recomputation); missing one would be unsound because a
// caller could otherwise retain a stale summary.
func (b *builder) computeParameterEffectFixedPoint(sources []funcSource) error {
	if len(sources) == 0 {
		return nil
	}

	indexByFunc := make(map[*types.Func]int, len(sources))
	for i, source := range sources {
		if source.obj != nil {
			indexByFunc[source.obj] = i
		}
	}

	// reverse[callee] contains selected caller indices. Keep each edge once
	// even when the same caller invokes the same callee multiple times.
	reverse := make([][]int, len(sources))
	for callerIndex, source := range sources {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		if source.decl == nil || source.decl.Body == nil {
			continue
		}
		single := singleAssignmentTargets(source.decl.Body, b.in.Info)
		seen := map[int]struct{}{}
		b.inspect(source.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := calledFuncForEffectDependency(call.Fun, b.in.Info, single)
			calleeIndex, ok := indexByFunc[callee]
			if !ok {
				return true
			}
			if _, duplicate := seen[calleeIndex]; duplicate {
				return true
			}
			seen[calleeIndex] = struct{}{}
			reverse[calleeIndex] = append(reverse[calleeIndex], callerIndex)
			return true
		})
		if b.err != nil {
			return b.err
		}
	}

	queue := make([]int, len(sources))
	queued := make([]bool, len(sources))
	for i := range sources {
		queue[i] = i
		queued[i] = true
	}
	for head := 0; head < len(queue); head++ {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		i := queue[head]
		queued[i] = false
		if b.stats != nil {
			b.stats.ParameterEffectEvaluations++
		}
		source := sources[i]
		changed := b.computeParameterEffects(source.decl)
		if b.err != nil {
			return b.err
		}
		if b.computeParamDoneEffects(source.decl) {
			changed = true
		}
		if b.err != nil {
			return b.err
		}
		if !changed {
			continue
		}
		for _, caller := range reverse[i] {
			if queued[caller] {
				continue
			}
			queued[caller] = true
			queue = append(queue, caller)
		}
	}
	return nil
}

// calledFuncForEffectDependency resolves exactly the local call-target forms
// that can make a caller's parameter-effect summary depend on a callee's
// summary. The function-variable case deliberately matches resolveCalleeFunc:
// only a bare local identifier whose single assignment is a bare function
// identifier is followed.
func calledFuncForEffectDependency(fun ast.Expr, info *types.Info, single map[types.Object]ast.Expr) *types.Func {
	if fn, ok := calledObject(fun, info).(*types.Func); ok {
		return fn
	}
	id, ok := fun.(*ast.Ident)
	if !ok {
		return nil
	}
	obj := info.ObjectOf(id)
	if obj == nil {
		return nil
	}
	target, ok := single[obj].(*ast.Ident)
	if !ok {
		return nil
	}
	fn, _ := info.ObjectOf(target).(*types.Func)
	return fn
}

// computeParameterConsumption (re)computes, for every cancel-like or
// group-like parameter of fd, whether fd's own body consumes it, by
// running the same Called/Escapes detection machinery used for
// locally-declared cancel and group bindings (observeFunctionBody)
// against fd's own body, with those parameters standing in for what
// would otherwise be locally-declared bindings. This is Phase 5's
// "direct parameter passing" support (docs/cfg-migration-plan.md): it
// lets argumentConsumed later tell whether a cancel/group value passed
// as an argument is actually consumed by the callee, rather than
// unconditionally trusting that passing it anywhere discharges the
// caller's own obligation.
//
// Build calls this from a dependency-driven fixed-point worklist, not
// just once: fd's own body may itself pass a parameter to another function
// whose result is not known yet on the first visit. That call contributes
// nothing until the callee summary grows, at which point the reverse call
// dependency re-enqueues fd (see inParamPrepass and argumentEffects' pending
// result). Recording is monotone -- merged with whatever was already
// there, via OR, never overwritten with a lower value -- both because
// that is the only direction new information moves in this analysis
// (something already shown to be consumed stays consumed) and because
// it is what makes the fixed point well-defined regardless of how many
// times or in what order this runs. reportChanged is true iff this call
// caused any entry to change (including a first-time recording of
// "false"; recording that a callee's result is known, even if the
// answer is "not consumed", is itself new information a caller depends
// on -- see argumentConsumed's pending case), which is what tells
// Build's loop whether another sweep is needed.
//
// The resulting model.Function is discarded: this call exists only for
// its side effect on b.paramConsumption, not to produce a second copy of
// fd's own diagnostics (buildFunction does that, separately, for fd's own
// locally-declared bindings, once the fixed point above has fully
// converged).
func (b *builder) computeParameterEffects(fd *ast.FuncDecl) (reportChanged bool) {
	if fd.Type.Params == nil {
		return false
	}
	var paramCancels []*cancelState
	var paramGroups []*groupState
	for _, field := range fd.Type.Params.List {
		for _, name := range field.Names {
			obj := b.in.Info.ObjectOf(name)
			if obj == nil || name.Name == "_" {
				continue
			}
			if isCancelFuncType(obj.Type()) {
				paramCancels = append(paramCancels, &cancelState{cancelObj: obj, binding: model.CancelBinding{CancelName: name.Name}})
				continue
			}
			if kind := groupKind(obj.Type()); kind != "" {
				paramGroups = append(paramGroups, &groupState{obj: obj, group: model.JoinGroup{Kind: kind, Name: name.Name}})
			}
		}
	}
	// variadicCancelParam is the one remaining shape this checks: a
	// trailing `...context.CancelFunc`-like parameter, whose element type
	// -- not the parameter itself -- is cancel-like. This is what a `...`
	// spread call ultimately lands on (see argumentIndexOf and
	// compositeLitOf): `dropAll([]context.CancelFunc{cancel}...)` calling
	// `func dropAll(cancels ...context.CancelFunc)`. Its own Called/
	// Escapes machinery doesn't apply -- there's no single scalar value
	// to track -- so this is checked separately, below, via
	// variadicCancelElementCalled. Deliberately scoped to only the actual
	// trailing variadic parameter (never a same-shaped plain, non-`...`
	// slice parameter elsewhere in the list): a `...` spread can only
	// ever target that one position, so tracking any other slice-typed
	// parameter here would answer a question argumentIndexOf never asks.
	var variadicCancelParam types.Object
	if params := fd.Type.Params.List; len(params) > 0 {
		last := params[len(params)-1]
		if _, ok := last.Type.(*ast.Ellipsis); ok && len(last.Names) > 0 {
			name := last.Names[len(last.Names)-1]
			if obj := b.in.Info.ObjectOf(name); obj != nil && name.Name != "_" {
				if slice, ok := obj.Type().(*types.Slice); ok && isCancelFuncType(slice.Elem()) {
					variadicCancelParam = obj
				}
			}
		}
	}
	if len(paramCancels) == 0 && len(paramGroups) == 0 && variadicCancelParam == nil {
		return false
	}
	if variadicCancelParam != nil {
		// `for _, v := range param { v() }` calls every element: a must
		// effect on the collection. (Whether the collection is empty is the
		// caller's business, as it always was.)
		var next model.ParamEffect
		if variadicCancelElementCalled(fd.Body, variadicCancelParam, b.in.Info) {
			next = model.EffectMay | model.EffectMust
		}
		if b.recordParamEffects(variadicCancelParam, next) {
			reportChanged = true
		}
	}
	if len(paramCancels) == 0 && len(paramGroups) == 0 {
		return reportChanged
	}
	contexts := map[types.Object]string{}
	b.collectContextParams(fd.Type, contexts)
	var scratch model.Function
	// fnObj is nil here: this scratch run exists only for its side effect
	// on b.paramEffects (see the doc comment above), and constructor-
	// field tracking is keyed off a binding's *declaring* function, which
	// for a parameter-standing-in-for-a-binding like this is meaningless
	// -- there is no separate function that "returns" this parameter's
	// own value out of itself. recordReturnedField treats a nil fnObj as
	// a no-op for exactly this reason.
	//
	// A literal that never runs has no effects here either (see
	// deadFuncLits): a cancel call inside an uncalled closure cannot make
	// the parameter consumed (audit finding F6).
	b.deadLiterals = b.deadFuncLits(fd.Body)
	b.prepassFunc, _ = b.in.Info.Defs[fd.Name].(*types.Func)
	b.inParamPrepass = true
	b.observeFunctionBody(fd.Body, contexts, paramCancels, paramGroups, &scratch, nil)
	b.inParamPrepass = false
	b.prepassFunc = nil
	defer func() { b.deadLiterals = nil }() // usedInLiveLiteral below still needs the ranges

	// The effects are decided on the function's own structural CFG, from
	// its entry (a parameter is already owned when the body starts) to its
	// exit: a discharge only counts if some normal path actually reaches
	// it, and is a must effect only if no path avoids every one.
	name := fd.Name.Name
	if obj, ok := b.in.Info.Defs[fd.Name].(*types.Func); ok && obj != nil {
		name = obj.FullName()
	}
	cfgraph, sites, err := b.structuralCFG(name, fd.Body)
	if err != nil {
		b.err = err
		return reportChanged
	}
	deferred := deferredCallSet(fd.Body)
	for _, c := range paramCancels {
		next := b.paramEffectOf(fd.Body, cfgraph, sites, deferred, c.cancelObj, c.callSites, c.mayCalls, c.recCalls, c.binding.Escapes, c.returned)
		if b.recordParamEffects(c.cancelObj, next) {
			reportChanged = true
		}
	}
	for _, g := range paramGroups {
		next := b.paramEffectOf(fd.Body, cfgraph, sites, deferred, g.obj, append(append([]*ast.CallExpr(nil), g.waitCallSites...), g.helperJoinCalls...), g.mayJoinCalls, g.recCalls, g.group.Escapes, g.returned)
		if b.recordParamEffects(g.obj, next) {
			reportChanged = true
		}
	}
	return reportChanged
}

// paramEffectOf turns what observeFunctionBody recorded about one
// parameter into its ParamEffect.
//
// discharges are the calls that consume it (direct calls or Waits, plus
// calls to callees whose own effect is must); mayCalls are calls to callees
// that only may consume it. Only a discharge in code some normal path can
// reach counts: cleanup after an unconditional return is not cleanup. May is
// "some reachable discharge or may-call"; must is "no path from entry to
// the exit avoids every reachable discharge" (a deferred discharge covers
// every path that registered it).
//
// Anything else that happens to the value is an opaque hand-off, with two
// refinements: being returned is its own effect, and a capture by a literal
// whose invocation cannot be mapped to a direct call site is opaque. Direct
// IIFEs and single-assignment stored calls are summarized at their invocation
// sites, so their may/must cleanup is part of this function's own CFG question
// instead of being flattened into an unplaced closure use (audit finding F5).
func (b *builder) paramEffectOf(body *ast.BlockStmt, g *model.CFG, sites map[*ast.CallExpr]flowgraph.CallSite, deferred map[*ast.CallExpr]bool, obj types.Object, discharges, mayCalls, recCalls []*ast.CallExpr, escapes, returned bool) model.ParamEffect {
	var effect model.ParamEffect
	reach := g.Reachable(g.Entry)
	reachable := func(calls []*ast.CallExpr) []*ast.CallExpr {
		var out []*ast.CallExpr
		for _, c := range calls {
			if site, ok := sites[c]; ok && reach[site.Block] && !site.Async {
				out = append(out, c)
			}
		}
		return out
	}
	live := reachable(discharges)
	if len(live) > 0 || len(reachable(mayCalls)) > 0 {
		effect |= model.EffectMay
	}
	if len(live) > 0 {
		// A call that hands the parameter on to a function in the same
		// recursion cycle counts as a discharge for the must question, but
		// only in a function that has a real discharge of its own: the
		// recursion either bottoms out in one, or never returns. Without
		// that, `countdown(c, n-1)` on the recursive branch would make
		// every self-recursive consumer look conditional. A cycle with no
		// real discharge anywhere stays a leak (it has no live set).
		withRec := append(append([]*ast.CallExpr(nil), live...), reachable(recCalls)...)
		plain, deferredSites := splitDeferred(withRec, deferred, sites)
		origin := []flowgraph.CallSite{{Block: g.Entry, Index: -1}}
		if bypassed, known := liveExitReachable(g, origin, plain, deferredSites, nil); known && !bypassed {
			effect |= model.EffectMust
		}
	}
	if returned {
		effect |= model.EffectReturns
	} else if escapes {
		effect |= model.EffectOpaque
	}
	if b.usedInUnresolvedLiteral(body, obj) {
		effect |= model.EffectOpaque
	}
	return effect
}

// isRecursivePass reports whether call, made while a function's parameters
// are being analyzed, calls a function in the same recursion cycle as that
// function. The caller itself has the call edge to callee, so this is exactly
// an SCC-membership question; no per-query reachability search is needed.
func (b *builder) isRecursivePass(call *ast.CallExpr) bool {
	if !b.inParamPrepass || b.prepassFunc == nil {
		return false
	}
	callee := b.resolveCalleeFunc(call.Fun)
	if callee == nil || b.funcs[callee] == nil {
		return false
	}
	return b.sameRecursionCycle(callee, b.prepassFunc)
}

// sameRecursionCycle reports whether from and to belong to one strongly
// connected component of the selected same-package static call graph. The
// partition is computed once, on demand, so repeated parameter/Done queries do
// not re-walk long call chains.
func (b *builder) sameRecursionCycle(from, to *types.Func) bool {
	if from == nil || to == nil || b.funcs[from] == nil || b.funcs[to] == nil {
		return false
	}
	if !b.ensureRecursionSCCs() {
		return false
	}
	fromID, fromOK := b.recursionSCC[from]
	toID, toOK := b.recursionSCC[to]
	return fromOK && toOK && fromID == toID
}

// ensureRecursionSCCs builds the selected-function call graph and computes one
// SCC partition with iterative Kosaraju traversals. WorkStats charges each
// selected declaration and each unique call edge once during graph building,
// then each node/edge once per SCC pass. This makes the work budget linear in
// graph size instead of linear per recursion query.
func (b *builder) ensureRecursionSCCs() bool {
	if b.recursionSCC != nil {
		return true
	}

	graph := make(map[*types.Func][]*types.Func, len(b.funcs))
	reverse := make(map[*types.Func][]*types.Func, len(b.funcs))
	for fn := range b.funcs {
		graph[fn] = nil
		reverse[fn] = nil
	}
	for fn, decl := range b.funcs {
		if b.cancelled() {
			return false
		}
		if b.stats != nil {
			b.stats.RecursionSCCWork++
		}
		if decl == nil || decl.Body == nil {
			continue
		}
		seen := map[*types.Func]bool{}
		singleAssign := singleAssignmentTargets(decl.Body, b.in.Info)
		b.inspect(decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := b.resolveCalleeFuncWithTargets(call.Fun, singleAssign)
			if callee == nil || b.funcs[callee] == nil || seen[callee] {
				return true
			}
			seen[callee] = true
			graph[fn] = append(graph[fn], callee)
			reverse[callee] = append(reverse[callee], fn)
			if b.stats != nil {
				b.stats.RecursionSCCWork++
			}
			return true
		})
		if b.cancelled() {
			return false
		}
	}

	// First pass: iterative DFS postorder over the forward graph.
	type frame struct {
		fn   *types.Func
		next int
	}
	visited := make(map[*types.Func]bool, len(graph))
	order := make([]*types.Func, 0, len(graph))
	for root := range graph {
		if visited[root] {
			continue
		}
		visited[root] = true
		if b.stats != nil {
			b.stats.RecursionSCCWork++
		}
		stack := []frame{{fn: root}}
		for len(stack) > 0 {
			if b.cancelled() {
				return false
			}
			top := &stack[len(stack)-1]
			edges := graph[top.fn]
			if top.next < len(edges) {
				next := edges[top.next]
				top.next++
				if b.stats != nil {
					b.stats.RecursionSCCWork++
				}
				if !visited[next] {
					visited[next] = true
					if b.stats != nil {
						b.stats.RecursionSCCWork++
					}
					stack = append(stack, frame{fn: next})
				}
				continue
			}
			order = append(order, top.fn)
			stack = stack[:len(stack)-1]
		}
	}

	// Second pass over reversed edges assigns one component ID per SCC.
	components := make(map[*types.Func]int, len(graph))
	assigned := make(map[*types.Func]bool, len(graph))
	componentID := 0
	for i := len(order) - 1; i >= 0; i-- {
		root := order[i]
		if assigned[root] {
			continue
		}
		assigned[root] = true
		components[root] = componentID
		if b.stats != nil {
			b.stats.RecursionSCCWork++
		}
		stack := []*types.Func{root}
		for len(stack) > 0 {
			if b.cancelled() {
				return false
			}
			last := len(stack) - 1
			fn := stack[last]
			stack = stack[:last]
			for _, next := range reverse[fn] {
				if b.stats != nil {
					b.stats.RecursionSCCWork++
				}
				if assigned[next] {
					continue
				}
				assigned[next] = true
				components[next] = componentID
				if b.stats != nil {
					b.stats.RecursionSCCWork++
				}
				stack = append(stack, next)
			}
		}
		componentID++
	}
	b.recursionSCC = components
	return true
}

// usedInUnresolvedLiteral reports whether obj is captured by a function
// literal whose execution is not represented by a direct invocation call
// site in body.  Direct IIFEs and single-assignment locals called as
// `f()` are modeled at those call sites by applyClosureInvocation, so they
// are not opaque merely because a literal exists.  A literal that is only
// stored/passed/returned remains an ownership hand-off (EffectOpaque).
func (b *builder) usedInUnresolvedLiteral(body *ast.BlockStmt, obj types.Object) bool {
	if body == nil || obj == nil {
		return false
	}
	single := singleAssignmentTargets(body, b.in.Info)
	invoked := map[*ast.FuncLit]bool{}
	b.inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if lit := closureCallTarget(call, b.in.Info, single); lit != nil {
			invoked[lit] = true
		}
		return true
	})
	found := false
	b.inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		lit, ok := n.(*ast.FuncLit)
		if !ok {
			return true
		}
		if b.inDeadLiteral(lit.Pos()) {
			return false
		}
		if objectReferencedInLiteral(lit, obj, b.in.Info) && !invoked[lit] {
			found = true
		}
		return false
	})
	return found
}

// recordParamEffects merges next into b.paramEffects[obj] by union and
// reports whether the recorded state changed: either the set grew, or this
// is the first time obj has been recorded at all (a lookup miss and a
// recorded empty set are different things -- argumentEffects' pending
// result depends on telling them apart -- so recording the empty set for
// the first time is still a real change dependents need to see).
//
// Union is what keeps the interprocedural fixed point well-defined: a
// callee's effect only ever grows as more of its own callees resolve, and
// the caller's effect is derived from it monotonically, so every sweep can
// only add bits and the loop terminates.
func (b *builder) recordParamEffects(obj types.Object, next model.ParamEffect) bool {
	prev, existed := b.paramEffects[obj]
	merged := prev | next
	b.paramEffects[obj] = merged
	return !existed || merged != prev
}

// argumentEffects reports what the callee does with obj, passed directly as call's argument
// at some position -- a direct argument, or one element of a `...`-spread
// composite literal (see argumentIndexOf) -- is consumed by the callee's
// own body: for a same-package callee, a pure lookup into
// b.paramConsumption, populated by computeParameterConsumption's
// fixed-point loop; for a callee outside the current package, a
// versioned fact via Input.LookupParamConsumption, the same way
// Input.LookupFunctionSummary already answers the equivalent question for
// goroutine targets. This never triggers a fresh analysis of the
// callee's body (unlike, say, functionSummary's on-demand fallback),
// which is what keeps it safe from recursion regardless of how functions
// call each other: a lookup miss just means verified is false, not that
// anything gets computed here.
//
// verified is false for two quite different reasons, which pending tells
// apart:
//
//   - pending == false: the check can never be made with confidence for
//     this call, no matter how many times it's retried -- the callee
//     can't be resolved at all (see resolveCalleeFunc: not a statically
//     named function, nor a local variable/parameter provably assigned
//     to one exactly once), or obj isn't found at a resolvable argument
//     position (see argumentIndexOf: not a direct argument expression,
//     and not an element of a directly- or once-assigned composite
//     literal spread into a matching variadic parameter). Callers should
//     fall back to the prior unconditional "assume the obligation was
//     transferred" behavior here, never assume a leak from an inability
//     to check.
//   - pending == true: the callee is a real, resolvable same-package
//     function and its parameter was identified, but computeParameterConsumption
//     hasn't recorded a result for that parameter yet -- either this
//     iteration of Build's fixed-point loop hasn't reached it yet, or (if
//     the fixed point has already finished, i.e. outside computeParameterConsumption's
//     own call into observeFunctionBody) the pre-pass never reached the
//     callee at all, e.g. max_functions truncation. Inside the fixed
//     point, this should be treated as "no answer yet" and retried on a
//     later sweep, not as "assume transferred", or the fixed point would
//     just reproduce the old single-pass, declaration-order-dependent
//     result. Once the fixed point has finished, a lingering pending case
//     can only be the truncation scenario, and should fall back the same
//     as the never-resolvable case. A cross-package callee is never
//     pending: a fact is either present (verified) or absent (falls
//     back) on the spot -- there is no sweep to wait for, since this
//     build has no way to ever compute that package's own result itself.
func (b *builder) argumentEffects(call *ast.CallExpr, obj types.Object) (effect model.ParamEffect, verified, pending bool) {
	return b.argumentEffectsWithTargets(call, obj, b.singleAssignTargets)
}

// resolveCalleeFunc resolves call's callee to a *types.Func for
// argumentConsumed's purposes: first via the ordinary calledObject
// resolution (a directly, statically named function or method), then,
// only if that fails, via singleAssignTargets' narrow single-assignment
// local/parameter resolution -- `var f func(context.CancelFunc) = drop`
// (or the equivalent `:=` or plain `=` form), never reassigned anywhere
// else in the function, called later as `f(cancel)`. This is
// deliberately scoped to this one check: it does not change how a direct
// call to the tracked cancel/group value itself is recognized
// (observeCall's own funObj match still only matches a bare identifier
// via calledObject), nor how a goroutine's target function is resolved
// (buildGoroutine keeps its own, separately-reasoned, more conservative
// behavior for a local variable of function type; see firstStartTarget's
// doc comment for why that one stays as is).
func (b *builder) resolveCalleeFunc(fun ast.Expr) *types.Func {
	return b.resolveCalleeFuncWithTargets(fun, b.singleAssignTargets)
}

// argumentIndexOf returns the parameter index obj is passed at: either a
// direct argument (a bare identifier expression, matching the previous,
// unconditional behavior exactly), or, when call uses `...`, the
// callee's variadic parameter index (necessarily its last parameter,
// since that is the only position `...` can ever target) when the
// spread expression -- directly, or through one single-assignment level
// of indirection (see compositeLitOf) -- is a composite literal listing
// obj as one of its elements and the callee's variadic element type is
// itself cancel-like (computeParameterConsumption's variadicCancelParam
// is what will have computed *that* parameter's own consumed value, via
// variadicCancelElementCalled, not the ordinary scalar Called/Escapes
// check). Any other spread source (a slice built by append, returned
// from a call, or reassigned more than once) is not attempted -- that
// would mean tracing how the slice was built or flowed, a fundamentally
// larger analysis than this narrow, purely syntactic check -- and
// returns -1, same as any other unresolvable shape.
func argumentIndexOf(call *ast.CallExpr, obj types.Object, funcObj *types.Func, info *types.Info, singleAssign map[types.Object]ast.Expr) int {
	if call.Ellipsis.IsValid() {
		if len(call.Args) == 0 {
			return -1
		}
		lit := spreadCompositeLitOf(call.Args[len(call.Args)-1], info, singleAssign)
		if lit == nil || !compositeLitContainsObject(lit, obj, info) {
			return -1
		}
		sig, ok := funcObj.Type().Underlying().(*types.Signature)
		if !ok || !sig.Variadic() {
			return -1
		}
		return sig.Params().Len() - 1
	}
	for i, arg := range call.Args {
		if identObject(arg, info) == obj {
			return i
		}
	}
	return -1
}

// collectSpreadClaims marks every entry in cancels whose object appears
// (directly, or via one single-assignment level of indirection -- see
// spreadCompositeLitOf) inside a composite literal spread (`...`) into
// some call's last argument, as claimed: observeContainerEscape's
// generic "stored in any composite literal => transferred" fallback must
// not decide this binding's fate, the same way it already defers to
// collectFieldCaptures for the struct-field-capture shape. The real
// verdict is decided precisely, per call, by observeCall's own
// argumentConsumed check when that call node is visited during the main
// walk -- this claim only stops the generic fallback from pre-empting
// that more precise answer with an unconditional "yes, transferred". It
// does not matter here whether the callee turns out resolvable: an
// unresolvable callee still correctly falls back to "assume transferred"
// inside observeCall itself (argumentConsumed reports verified=false
// there too), just via the intended path instead of this blunter one
// firing first.
// collectContainerCaptures finds every local variable in body that is
// assigned exactly once (singleAssignmentTargets) to a slice or map
// composite literal -- keyed or unkeyed, key-vs-position makes no
// difference to a container's own elements -- containing one or more of
// cancels' own tracked objects as an element (slice) or value (map), and
// verifies each such binding directly against whether that same variable
// is later ranged over and called anywhere in body via the single
// recognized idiom `for _, v := range container { v() }`
// (variadicCancelElementCalled, which already only depends on the
// object being ranged over, not on it being a function parameter
// specifically, so it is reused here unchanged). This is the slice/map
// half of "storing a cancel/group value into an arbitrary container is
// still treated as an unverified ownership transfer" (docs/limitations.md)
// -- narrowly extended, not removed: a container built by append,
// returned from a call, or reassigned more than once is left unresolved
// by singleAssignmentTargets the same as it is everywhere else this file
// uses it; a container passed on to a further function instead of ranged
// over directly in the same function falls back to the ordinary
// unverified default; and group values are deliberately not covered at
// all here -- Wait()/Add()/Done() is a multi-call protocol, not the
// single per-element call this idiom checks for, and a slice of group
// values has no equivalent single recognized consuming shape.
func (b *builder) collectContainerCaptures(body *ast.BlockStmt, cancels []*cancelState, info *types.Info, singleAssign map[types.Object]ast.Expr, claimed map[types.Object]bool) {
	if len(cancels) == 0 {
		return
	}
	for obj, rhs := range singleAssign {
		lit, ok := rhs.(*ast.CompositeLit)
		if !ok {
			continue
		}
		var contained []*cancelState
		for _, c := range cancels {
			if c.cancelObj != nil && !claimed[c.cancelObj] && compositeLitContainsObject(lit, c.cancelObj, info) {
				contained = append(contained, c)
			}
		}
		if len(contained) == 0 {
			continue
		}
		consumed := variadicCancelElementCalled(body, obj, info)
		// A container not (yet) shown to be range-consumed is only a
		// confirmed drop if it also has no other escaping use anywhere in
		// body -- passed to a further function, returned, or stored into
		// another container. Any of those means this container's fate
		// isn't decided within this one function, so it must not be
		// claimed at all: the existing unverified "assume transferred"
		// default is the safe, correct answer there, the same one-hop
		// boundary every other direct-verification path in this file
		// already stops at, rather than a false "definitely leaked".
		if !consumed && containerHasOtherEscapingUse(body, obj, info) {
			continue
		}
		for _, c := range contained {
			claimed[c.cancelObj] = true
			if consumed {
				c.binding.Escapes = true
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "parameter-consumed", Message: "stored in a slice/map literal that is later ranged over and called", Span: ptrSpan(b.span(lit))})
			} else {
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "parameter-not-consumed", Message: "stored in a slice/map literal, but that variable is never ranged over and called", Span: ptrSpan(b.span(lit))})
			}
		}
	}
}

// containerHasOtherEscapingUse reports whether obj (a container variable
// already known to be assigned exactly once, to a composite literal) is
// used anywhere in body in a way collectContainerCaptures cannot itself
// resolve: passed as an argument to some call, returned, or stored as an
// element of another composite literal. A range statement's own `range
// obj` slot is a different node kind (*ast.RangeStmt, not matched by any
// case below) and so never counts as an "other" use here -- that is the
// one shape collectContainerCaptures already resolves directly via
// variadicCancelElementCalled, not something this needs to also flag.
func containerHasOtherEscapingUse(body ast.Node, obj types.Object, info *types.Info) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			for _, arg := range x.Args {
				if identObject(arg, info) == obj {
					found = true
					return false
				}
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				if identObject(r, info) == obj {
					found = true
					return false
				}
			}
		case *ast.CompositeLit:
			if compositeLitContainsObject(x, obj, info) {
				found = true
				return false
			}
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if identObject(rhs, info) != obj {
					continue
				}
				// `_ = obj` is the standard explicit-discard idiom, not a
				// real further use -- excluding it is what lets the
				// genuinely-dropped case (a container built and then
				// discarded, with no range consumption anywhere) still be
				// reported, rather than this check itself suppressing it.
				if i < len(x.Lhs) {
					if id, ok := x.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
						continue
					}
				}
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func collectSpreadClaims(body *ast.BlockStmt, cancels []*cancelState, info *types.Info, singleAssign map[types.Object]ast.Expr, claimed map[types.Object]bool) {
	if len(cancels) == 0 {
		return
	}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !call.Ellipsis.IsValid() || len(call.Args) == 0 {
			return true
		}
		lit := spreadCompositeLitOf(call.Args[len(call.Args)-1], info, singleAssign)
		if lit == nil {
			return true
		}
		for _, c := range cancels {
			if c.cancelObj != nil && compositeLitContainsObject(lit, c.cancelObj, info) {
				claimed[c.cancelObj] = true
			}
		}
		return true
	})
}

// spreadCompositeLitOf resolves expr to a composite literal: directly, or
// (when expr is a bare identifier) through exactly one local,
// single-assignment level of indirection via singleAssign --
// `args := []T{cancel}; f(args...)` is exactly as staticaly readable as
// `f([]T{cancel}...)`, just one control-flow-free step further back.
// Distinct from the unrelated, unwrap-through-`&`/parens compositeLitOf
// above (that one is for the constructor/field-ownership feature's
// different question -- "what literal does this expression construct" --
// and does not resolve through a variable at all).
func spreadCompositeLitOf(expr ast.Expr, info *types.Info, singleAssign map[types.Object]ast.Expr) *ast.CompositeLit {
	if lit, ok := expr.(*ast.CompositeLit); ok {
		return lit
	}
	id, ok := expr.(*ast.Ident)
	if !ok {
		return nil
	}
	obj := info.ObjectOf(id)
	if obj == nil {
		return nil
	}
	lit, _ := singleAssign[obj].(*ast.CompositeLit)
	return lit
}

// compositeLitContainsObject reports whether obj appears as one of lit's
// elements, unwrapping a keyed element's value (`[]T{0: cancel}`) the
// same as a plain one.
func compositeLitContainsObject(lit *ast.CompositeLit, obj types.Object, info *types.Info) bool {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
		}
		if identObject(elt, info) == obj {
			return true
		}
	}
	return false
}

// singleAssignmentTargets finds every local variable or parameter in
// body that is assigned exactly once, anywhere in body (including inside
// nested function literals -- an assignment there still counts, since
// it's the same underlying object and this needs to rule out every
// possible write, not just top-level ones), and records that one
// assignment's right-hand side expression, whatever shape it turns out
// to be. This is a narrow, purely syntactic (no control-flow, no
// points-to) resolution: "exactly once" is what makes it sound without
// needing to trace which assignment reaches which use -- if a variable
// is written in only one place in the entire function, whatever value it
// holds at any later use must be either that write's value or the
// type's zero value (a nil func or nil slice, meaning any use through it
// would already panic, or range over nothing, before this analysis is
// ever consulted). Consumers interpret the recorded expression narrowly
// for their own purpose, without following arbitrary aliases.
func singleAssignmentTargets(body *ast.BlockStmt, info *types.Info) map[types.Object]ast.Expr {
	return collectAssignmentTargets(body, info, nil)
}

// collectAssignmentTargets optionally records the stricter subset used to
// resolve a local closure at a go statement. Its only write must be a
// declaration initialized by a literal. Reject address-taking and range
// assignments as well: either can replace the stored value.
func collectAssignmentTargets(body *ast.BlockStmt, info *types.Info, launchTargets map[types.Object]ast.Expr) map[types.Object]ast.Expr {
	counts := map[types.Object]int{}
	targets := map[types.Object]ast.Expr{}
	var blocked map[types.Object]bool
	if launchTargets != nil {
		blocked = map[types.Object]bool{}
	}
	block := func(expr ast.Expr) {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		if !ok {
			return
		}
		if obj := info.ObjectOf(id); obj != nil {
			if _, isFunc := obj.Type().Underlying().(*types.Signature); isFunc {
				blocked[obj] = true
			}
		}
	}
	record := func(lhs, rhs ast.Expr) {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok || id.Name == "_" {
			return
		}
		obj := info.ObjectOf(id)
		if obj == nil {
			return
		}
		counts[obj]++
		if counts[obj] == 1 && rhs != nil {
			targets[obj] = rhs
			if launchTargets != nil && info.Defs[id] == obj {
				if _, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
					launchTargets[obj] = rhs
				}
			}
		} else {
			delete(targets, obj)
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if i < len(x.Rhs) {
					record(lhs, x.Rhs[i])
				} else {
					record(lhs, nil)
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i < len(x.Values) {
					record(name, x.Values[i])
				} else {
					record(name, nil)
				}
			}
		case *ast.RangeStmt:
			if blocked != nil && x.Tok == token.ASSIGN {
				block(x.Key)
				block(x.Value)
			}
		case *ast.UnaryExpr:
			if blocked != nil && x.Op == token.AND {
				block(x.X)
			}
		}
		return true
	})
	for obj := range launchTargets {
		if targets[obj] == nil || blocked[obj] {
			delete(launchTargets, obj)
		}
	}
	return targets
}

// variadicCancelElementCalled reports whether body demonstrably calls
// every element of containerObj -- a variadic parameter or plain local
// slice/map variable, either way whose element type is cancel-like -- via
// the single recognized idiom `for _, v := range container { v() }` (any
// range-loop variable name; called with no arguments; matched by the
// loop variable's own object, not its name). Despite the name (kept for
// its original, narrower call site -- computeParameterConsumption's
// variadic-parameter case), this only depends on containerObj being
// ranged over, not on it being a parameter specifically, so
// collectContainerCaptures also reuses it unchanged for a plain local
// slice/map variable. This is deliberately narrow, the collection
// equivalent of the direct-call check already used for a scalar cancel
// binding: it does not follow the loop variable any further (storing it,
// passing it on, or calling it only conditionally within the loop body
// are all left unrecognized, falling back exactly like an unresolvable
// case would), and it does not attempt index-based access
// (`container[i]()`) or a range target reached through any indirection.
func variadicCancelElementCalled(body *ast.BlockStmt, containerObj types.Object, info *types.Info) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		rng, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		if identObject(rng.X, info) != containerObj {
			return true
		}
		loopVar, ok := rng.Value.(*ast.Ident)
		if !ok || loopVar.Name == "_" {
			return true
		}
		loopObj := info.Defs[loopVar]
		if loopObj == nil {
			return true
		}
		ast.Inspect(rng.Body, func(m ast.Node) bool {
			if found {
				return false
			}
			call, ok := m.(*ast.CallExpr)
			if ok && len(call.Args) == 0 && identObject(call.Fun, info) == loopObj {
				found = true
				return false
			}
			return true
		})
		return false
	})
	return found
}

// exportedParamEffects returns, for each of fd's own cancel-like,
// group-like, or variadic-cancel-collection parameters, by position, the
// effects computeParameterEffects' fixed point (already fully converged by
// the time buildFunction runs -- Build's pre-pass sweep loop always
// finishes before its main per-function loop begins) recorded for it. This
// becomes model.Function.ParamEffects, which a cross-package caller
// consults with exactly the semantics argumentEffects gives b.paramEffects
// for a same-package one -- see analyzer.go's fact export and
// Input.LookupParamEffects.
func (b *builder) exportedParamEffects(fd *ast.FuncDecl) map[int]model.ParamEffect {
	if fd.Type.Params == nil {
		return nil
	}
	var out map[int]model.ParamEffect
	record := func(index int, obj types.Object) {
		effect, ok := b.paramEffects[obj]
		if !ok {
			return
		}
		if out == nil {
			out = map[int]model.ParamEffect{}
		}
		out[index] = effect
	}
	index := 0
	params := fd.Type.Params.List
	for fieldIdx, field := range params {
		for nameIdx, name := range field.Names {
			obj := b.in.Info.ObjectOf(name)
			if obj != nil && name.Name != "_" {
				if isCancelFuncType(obj.Type()) || groupKind(obj.Type()) != "" {
					record(index, obj)
				} else if fieldIdx == len(params)-1 && nameIdx == len(field.Names)-1 {
					if _, ok := field.Type.(*ast.Ellipsis); ok {
						if slice, ok := obj.Type().(*types.Slice); ok && isCancelFuncType(slice.Elem()) {
							record(index, obj)
						}
					}
				}
			}
			index++
		}
		if len(field.Names) == 0 {
			index++
		}
	}
	return out
}

// exportedParamDoneEffects returns, for each of fd's own
// sync.WaitGroup-typed parameters, by position, the Done() effects
// computeParamDoneEffects' fixed point (already fully converged by the time
// buildFunction runs) recorded for it. This becomes
// model.Function.ParamDoneEffects -- see analyzer.go's fact export and
// Input.LookupParamDoneEffects.
func (b *builder) exportedParamDoneEffects(fd *ast.FuncDecl) map[int]model.ParamEffect {
	if fd.Type.Params == nil {
		return nil
	}
	var out map[int]model.ParamEffect
	index := 0
	for _, field := range fd.Type.Params.List {
		for _, name := range field.Names {
			obj := b.in.Info.ObjectOf(name)
			if obj != nil && name.Name != "_" && groupKind(obj.Type()) == "waitgroup" {
				if effect, ok := b.paramDoneEffects[obj]; ok && effect != 0 {
					if out == nil {
						out = map[int]model.ParamEffect{}
					}
					out[index] = effect
				}
			}
			index++
		}
		if len(field.Names) == 0 {
			index++
		}
	}
	return out
}

// paramObjectAtIndex returns the *types.Var for fd's parameter at the
// given zero-based position, flattening multi-name parameter groups
// (func f(a, b context.CancelFunc) has a at 0, b at 1). Returns nil for an
// unnamed parameter (nothing to resolve) or an out-of-range index.
func paramObjectAtIndex(info *types.Info, fd *ast.FuncDecl, index int) types.Object {
	if fd.Type.Params == nil {
		return nil
	}
	i := 0
	for _, field := range fd.Type.Params.List {
		if len(field.Names) == 0 {
			if i == index {
				return nil
			}
			i++
			continue
		}
		for _, name := range field.Names {
			if i == index {
				return info.ObjectOf(name)
			}
			i++
		}
	}
	return nil
}

// spreadArgumentContains reports whether obj appears inside the
// composite literal that call's spread argument resolves to via exactly
// one single-assignment level of indirection (spreadCompositeLitOf) --
// the one case objectsUsedInExpressions' plain identifier walk cannot
// already see on its own, since it has no reason to follow a variable to
// its own, single, prior assignment. A composite literal spelled out
// directly at the call site is already found by that ordinary walk
// (ast.Inspect descends straight into it) and does not need this.
func spreadArgumentContains(call *ast.CallExpr, obj types.Object, info *types.Info, singleAssign map[types.Object]ast.Expr) bool {
	if !call.Ellipsis.IsValid() || len(call.Args) == 0 {
		return false
	}
	id, ok := call.Args[len(call.Args)-1].(*ast.Ident)
	if !ok {
		return false
	}
	spreadObj := info.ObjectOf(id)
	if spreadObj == nil {
		return false
	}
	lit, ok := singleAssign[spreadObj].(*ast.CompositeLit)
	if !ok {
		return false
	}
	return compositeLitContainsObject(lit, obj, info)
}

func (b *builder) observeCall(call *ast.CallExpr, cancels []*cancelState, groups []*groupState, async bool) {
	name := b.callName(call)
	funObj := calledObject(call.Fun, b.in.Info)
	argObjects := objectsUsedInExpressions(call.Args, b.in.Info, true)
	for _, c := range cancels {
		if async && c.cancelObj != nil && (funObj == c.cancelObj || hasObject(argObjects, c.cancelObj) || spreadArgumentContains(call, c.cancelObj, b.in.Info, b.singleAssignTargets)) {
			c.binding.Escapes = true
			c.callSites = append(c.callSites, call)
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "async-transfer", Message: "cleanup is passed to a goroutine; completion is not ordered before the owner returns", Span: ptrSpan(b.span(call))})
			continue
		}
		if c.cancelObj != nil && funObj == c.cancelObj {
			c.binding.Called = true
			c.callSites = append(c.callSites, call)
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "cancel-call", Message: "cancellation function is called", Span: ptrSpan(b.span(call))})
		}
		// Passing a cancel function as an argument is treated as a
		// conservative ownership transfer, UNLESS Phase 5's direct-
		// parameter-passing check (docs/cfg-migration-plan.md) can verify
		// what actually happens: when the callee is a resolvable
		// same-package function and its own body demonstrably never
		// consumes the corresponding parameter, that is a real, checked
		// leak, not an unverified pass-through -- Escapes stays false and
		// LL1001 fires. Whenever the check can't be made with confidence,
		// argumentConsumed reports verified=false and this falls back to
		// the prior unconditional behavior -- except mid-fixed-point,
		// where a pending (not yet computed, but real and resolvable)
		// dependency must be left alone rather than assumed transferred,
		// or the interprocedural fixed point (computeParameterConsumption)
		// would just freeze at whatever a single declaration-order pass
		// happened to see, reintroducing the order dependence it exists to
		// remove. Whether the call's result is discarded is unrelated to
		// the callee receiving the function, so no assignment-context
		// guard applies either way.
		if c.cancelObj != nil && (hasObject(argObjects, c.cancelObj) || spreadArgumentContains(call, c.cancelObj, b.in.Info, b.singleAssignTargets)) {
			if b.isRecursivePass(call) {
				c.recCalls = append(c.recCalls, call)
			}
			if effect, verified, pending := b.argumentEffects(call, c.cancelObj); verified {
				// Apply the callee's effect at THIS call (audit finding
				// F6), not as a blanket "consumed" that erases the
				// obligation wherever it happened.
				switch {
				case effect.Hands():
					// The callee may keep or return it: not ours to
					// discharge any more, and nothing finer is known.
					c.binding.Escapes = true
					c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "parameter-transferred", Message: "passed as an argument; the callee hands it on (stores, returns or otherwise transfers it) rather than consuming it itself", Span: ptrSpan(b.span(call))})
				case effect.Has(model.EffectMust):
					// The callee cancels on every path: this call IS a
					// cancel call for the owner, with its own place in
					// the owner's control flow.
					c.binding.Called = true
					c.callSites = append(c.callSites, call)
					c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "callee-consumes", Message: "passed as an argument; the callee's own body calls it on every path", Span: ptrSpan(b.span(call))})
				case effect.Has(model.EffectMay):
					// The callee cancels only under a condition of its
					// own. That condition is not erased: this call is
					// never a discharge, only a possible one.
					c.binding.Called = true
					c.mayCalls = append(c.mayCalls, call)
					c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "callee-may-consume", Message: "passed as an argument; the callee's own body calls it only on some of its paths", Span: ptrSpan(b.span(call))})
				default:
					c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "parameter-not-consumed", Message: "passed as an argument, but the callee's own body never calls or further transfers it", Span: ptrSpan(b.span(call))})
				}
			} else if pending && b.inParamPrepass {
				// No answer yet on this worklist visit; leave the binding
				// as-is. If the callee summary grows, its reverse dependency
				// re-enqueues this function and the result rises to match.
			} else {
				c.binding.Escapes = true
			}
		}
	}
	for _, g := range groups {
		receiver := b.resolveGroupReceiver(call.Fun)
		if receiver == g.obj {
			switch selectorMethod(call.Fun) {
			case "Add", "Go":
				g.group.Starts++
				g.startCalls = append(g.startCalls, call)
				g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "worker-start", Message: "worker accounting starts here", Span: ptrSpan(b.span(call))})
			case "Wait":
				if async {
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "async-join", Message: "asynchronous Wait does not join before the owner returns", Span: ptrSpan(b.span(call))})
				} else {
					g.group.Joined = true
					g.waitCallSites = append(g.waitCallSites, call)
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "join", Message: "group is joined here", Span: ptrSpan(b.span(call))})
				}
			}
		}
		usesGroup := hasObject(argObjects, g.obj)
		if b.hasWrapper(b.joinWrappers, name) && usesGroup {
			if async {
				g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "async-join", Message: "asynchronous wrapper does not join before the owner returns", Span: ptrSpan(b.span(call))})
			} else {
				g.group.Joined = true
				g.wrapperJoinCalls = append(g.wrapperJoinCalls, call)
				g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "join-wrapper-assumption", Message: "configured join wrapper is assumed to wait for this group when called", Span: ptrSpan(b.span(call))})
			}
		}
		if receiver != g.obj && usesGroup && !b.hasWrapper(b.joinWrappers, name) {
			// Same Phase 5 verification as cancels above, applied to a
			// group passed as an argument rather than joined directly --
			// but with one deliberate divergence from the cancel case: a
			// cancel binding has only one further-life question worth
			// asking ("does something eventually call it"), so Escapes is
			// the right signal there regardless of *how* consumption was
			// verified. A group has several more questions Escapes was
			// silently answering wrong for: count-interval accounting
			// (CountMismatch, computeGroupBalances) and the ordering
			// checks (computeOrdering) are each independently
			// verified from the group's own recorded Add/Done/Wait call
			// sites and do not depend on *who* calls Wait -- but engine.go
			// skips a group's diagnostics entirely whenever Escapes is
			// set, before any of those other checks are even consulted.
			// Recording a verified helper-mediated join as Escapes (as if
			// it were an unverified pass-elsewhere, the same as the
			// cancel case) silently discarded a real, already-computed
			// CountMismatch finding along with it -- a group passed to a
			// helper that calls Wait() on it, but started with an Add(n)
			// no spawned Done() actually matches, was reported clean.
			// Recording it as Joined instead keeps that finding live: an
			// outstanding literal imbalance is exactly as real regardless
			// of whether Wait() is called directly or through a helper.
			// (A verified helper-mediated join records this call as its join site,
			// so JoinedOnAllPaths and stop-before-wait ordering can reason
			// about the owner's real control flow at the helper call. A
			// configured join_wrapper remains assumption-based about callee
			// semantics, but its caller-side call site is recorded separately so
			// all-path and stop-ordering checks can verify the surrounding flow.)
			if b.isRecursivePass(call) {
				g.recCalls = append(g.recCalls, call)
			}
			if effect, verified, pending := b.argumentEffects(call, g.obj); verified {
				if async && (effect.Has(model.EffectMust) || effect.Has(model.EffectMay)) {
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "async-join", Message: "asynchronous helper does not join before the owner returns", Span: ptrSpan(b.span(call))})
					continue
				}
				switch {
				case effect.Has(model.EffectMust):
					// The callee joins on every path: a Wait for the
					// owner, at this call.
					g.group.Joined = true
					g.helperJoinCalls = append(g.helperJoinCalls, call)
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "callee-joins", Message: "passed as an argument; the callee's own body joins it on every path", Span: ptrSpan(b.span(call))})
				case effect.Hands():
					// Unchanged from before effects were distinguished:
					// the callee may hand the group on, which is kept
					// as "joined" so a literal count imbalance stays
					// live (see the long note above). It is labeled
					// for what it is, a hand-off, not a join.
					g.group.Joined = true
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "parameter-transferred", Message: "passed as an argument; the callee hands it on (or joins it only conditionally and hands it on), so it is treated as joined without a verified join", Span: ptrSpan(b.span(call))})
				case effect.Has(model.EffectMay):
					g.group.Joined = true
					g.mayJoinCalls = append(g.mayJoinCalls, call)
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "callee-may-join", Message: "passed as an argument; the callee's own body joins it only on some of its paths", Span: ptrSpan(b.span(call))})
				default:
					g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "parameter-not-consumed", Message: "passed as an argument, but the callee's own body never joins or further transfers it", Span: ptrSpan(b.span(call))})
				}
			} else if pending && b.inParamPrepass {
				// No answer yet on this worklist visit; see the cancel case above.
			} else {
				g.group.Escapes = true
			}
		}
	}
}

func (b *builder) returnedValuesCarryObject(results []ast.Expr, obj types.Object) bool {
	if obj == nil {
		return false
	}
	visiting := map[types.Object]bool{}
	var carries func(ast.Expr) bool
	carries = func(expr ast.Expr) bool {
		if expr == nil {
			return false
		}
		// Preserve the ordinary direct-return/argument behavior while skipping
		// literal bodies: an immediately invoked literal may mention cleanup,
		// but its scalar result does not carry that cleanup to the caller.
		if hasObject(objectsUsed(expr, b.in.Info, true), obj) {
			return true
		}
		expr = ast.Unparen(expr)
		switch x := expr.(type) {
		case *ast.FuncLit:
			// The returned function value owns everything captured anywhere in
			// its literal tree, including a nested callback it may later expose.
			return hasObject(objectsUsed(x, b.in.Info, false), obj)
		case *ast.Ident:
			assignedObj := b.in.Info.ObjectOf(x)
			if assignedObj == nil || visiting[assignedObj] {
				return false
			}
			target := ast.Unparen(b.singleAssignTargets[assignedObj])
			switch target.(type) {
			case *ast.FuncLit, *ast.CompositeLit, *ast.Ident, *ast.UnaryExpr:
				visiting[assignedObj] = true
				found := carries(target)
				delete(visiting, assignedObj)
				return found
			}
		case *ast.CompositeLit:
			for _, elt := range x.Elts {
				value := elt
				if kv, ok := value.(*ast.KeyValueExpr); ok {
					value = kv.Value
				}
				if carries(value) {
					return true
				}
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				return carries(x.X)
			}
		case *ast.CallExpr:
			// A conversion returns its argument value; an ordinary call returns a
			// new result and is handled by the call's own transfer logic.
			if tv, ok := b.in.Info.Types[x.Fun]; ok && tv.IsType() && len(x.Args) == 1 {
				return carries(x.Args[0])
			}
		}
		return false
	}
	for _, result := range results {
		if carries(result) {
			return true
		}
	}
	return false
}

func (b *builder) observeReturn(ret *ast.ReturnStmt, cancels []*cancelState, groups []*groupState, claimed map[types.Object]bool) {
	for _, c := range cancels {
		if c.cancelObj != nil && b.returnedValuesCarryObject(ret.Results, c.cancelObj) && !claimed[c.cancelObj] {
			c.binding.Escapes = true
			c.returned = true
		}
	}
	for _, g := range groups {
		if g.obj != nil && b.returnedValuesCarryObject(ret.Results, g.obj) && !claimed[g.obj] {
			g.group.Escapes = true
			g.returned = true
		}
	}
}

func (b *builder) observeEscapeAssignment(as *ast.AssignStmt, cancels []*cancelState, groups []*groupState) {
	for i, rhs := range as.Rhs {
		obj := identObject(rhs, b.in.Info)
		if obj == nil || pairedLHSIsBlank(as, i) {
			continue
		}
		lhsObj := aliasTargetObject(as, i, b.in.Info)
		for _, c := range cancels {
			if obj != c.cancelObj {
				continue
			}
			if alias := cancelBindingFor(cancels, lhsObj); alias != nil {
				if alias != c {
					c.pendingAliasEscapes = append(c.pendingAliasEscapes, alias)
				}
				continue
			}
			c.binding.Escapes = true
		}
		for _, g := range groups {
			if obj != g.obj {
				continue
			}
			if alias := groupBindingFor(groups, lhsObj); alias != nil {
				if alias != g {
					g.pendingAliasEscapes = append(g.pendingAliasEscapes, alias)
				}
				continue
			}
			g.group.Escapes = true
		}
	}
}

// aliasTargetObject returns the types.Object that the i-th name on as's
// left-hand side defines (`:=`) or assigns to (`=`), if that name is a
// plain identifier other than the blank identifier -- nil for any lvalue
// this function doesn't resolve to a specific object (a selector like
// `h.wg`, an index expression, or an out-of-range index, none of which
// pairedLHSIsBlank's blank-identifier check already screens out).
func aliasTargetObject(as *ast.AssignStmt, i int, info *types.Info) types.Object {
	if i >= len(as.Lhs) {
		return nil
	}
	id, ok := as.Lhs[i].(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	if as.Tok == token.DEFINE {
		if obj := info.Defs[id]; obj != nil {
			return obj
		}
	}
	return info.ObjectOf(id)
}

func cancelBindingFor(cancels []*cancelState, obj types.Object) *cancelState {
	if obj == nil {
		return nil
	}
	for _, c := range cancels {
		if c.cancelObj == obj {
			return c
		}
	}
	return nil
}

func groupBindingFor(groups []*groupState, obj types.Object) *groupState {
	if obj == nil {
		return nil
	}
	for _, g := range groups {
		if g.obj == obj {
			return g
		}
	}
	return nil
}

// resolveAliasEscapes finalizes every pending alias-escape relationship
// observeEscapeAssignment recorded while walking a function body: taking
// a tracked cancel/group's value (its address, for a group; the function
// value itself, for a cancel) and assigning it into ANOTHER local
// variable that is itself a separately tracked cancel/group binding is
// not, by itself, evidence that the original value was transferred
// anywhere -- only evidence that a local alias for it now exists. Whether
// that alias was ever put to any use is exactly what the alias's own
// binding, independently, has already recorded by the time the whole
// body has been walked (observeFunctionBody runs the identical generic
// call/escape observation against the alias's own object, the same as it
// does for any other locally-declared binding): if the alias itself
// shows no activity at all -- never called or started via it, never
// itself joined, never itself further escaped -- then aliasing the
// original into it is exactly as inert as never mentioning the original
// value's address/function value at all, and should not discharge the
// original's own "was this ever called/joined" obligation. Confirmed
// concretely: `var a, b sync.WaitGroup; p := &a; p = &b; b.Add(1)` with
// no Wait() anywhere and p never otherwise used previously suppressed
// LL1003 for "b" entirely (b.group.Escapes was set the moment `p = &b`
// assigned its address into ANY tracked local, regardless of whether
// that local was ever subsequently used for anything) -- exactly the
// same as the far simpler, single-assignment `wg.Add(1); go
// worker(&wg)-shaped goroutine; p := &wg` with no reassignment and no
// further use of p at all.
//
// If the alias DOES show activity, this still cannot verify that the
// activity reflects what happened to *this specific* original value: a
// later reassignment (`p := &a; p = &b`) can make an alias's own
// eventual activity belong to a different original value than the one
// under consideration, and this function does not attempt to disentangle
// that (a materially larger undertaking -- see docs/limitations.md's
// "aliasing is shallow" boundary). So, conservatively, matching this
// project's "unverified defaults to safe" policy throughout, the original
// is marked Escapes in that case, exactly as it always was before this
// resolution step existed.
//
// This runs to a fixed point rather than a single pass so that a chain
// of aliases (an alias whose own only activity is itself being an inert
// or active alias of something further) resolves correctly regardless of
// the order bindings happen to appear in cancels/groups; each pass can
// only ever set Escapes (never clear it), so it is guaranteed to
// terminate within at most len(cancels)+len(groups) passes.
//
// A second, unconditional rule runs alongside the one above, but for
// *groups only*, never cancels -- an asymmetry that reflects a real
// difference in what a tracked binding means for each. collectBindings
// tracks every *sync.WaitGroup/*errgroup.Group-typed local exactly like
// a directly-declared value -- necessarily so, since that is also the
// shape of an ordinary function *parameter* receiving a group by
// pointer, the common case this recognition exists for -- but a local
// variable of that pointer type that is also, at some point, assigned
// the address of an *already independently tracked* group in the same
// function is something else: a plain alias for the exact same
// underlying value, not a second, independent group. A cancel binding
// has no equivalent phantom-identity risk: collectBindings only ever
// creates one by recognizing the specific `x, cancel := factory(...)`
// constructor-call shape, so every cancelState in cancels represents a
// genuinely separate construction event, never a bare alias for a
// pointer type the way a group can be. Consequently, `cancel1 = cancel2`
// does not "alias cancel1 into cancel2's already-tracked identity" the
// way `p = &wg` aliases p into wg's -- it overwrites cancel1's own
// variable, permanently losing whatever cancel function it held before
// (there is no address-of/pointer involved, so nothing else can reach
// that original value once this assignment runs), which is exactly the
// scenario LL1001 exists to catch: cancel1's own "was the function it
// once held ever called" question stays fully legitimate and answerable
// as "no, and it now never can be" regardless of what cancel1's name
// goes on to hold afterward. Applying this second rule to cancels too
// would have wrongly suppressed exactly that finding -- confirmed by a
// regression while developing this fix: marking cancel1 Escapes merely
// because cancel2's value was assigned into it silently dropped
// cancel1's own genuine lost-cancel finding for a value that no longer
// has any surviving reference at all. See
// TestCancelIdentity_ReassignedAliasDoesNotSuppressEitherCancel.
//
// Confirmed concretely for the group case this rule does apply to:
// `var wg sync.WaitGroup; var p *sync.WaitGroup; p = &wg; p.Add(1); go
// func(){ wg.Done() }(); wg.Wait()` is entirely correct, safe code (wg's
// counter genuinely goes 0->1->0 and Wait() genuinely unblocks), but
// before this rule existed it produced a confirmed false positive:
// LL1003 fired on "p" specifically, because p.Add(1) is attributed to
// p's own independent binding (Starts=1) while wg.Done() and wg.Wait()
// are attributed to wg's own, entirely separate binding (which stays
// silent regardless, since wg.Starts==0 excludes it) -- leaving p
// accounting for a start with no join ever observed through its own
// name specifically. Since this project treats a false positive as
// categorically worse than a false negative throughout, this rule is
// unconditional rather than activity-gated the way the first rule above
// is: even a real, active use of the alias is not safe to diagnose on
// its own once it is known that some *other*, already-tracked group was
// assigned into it at some point, since the alias's own accounting may
// reflect calls meant for a different underlying value than whichever
// one is actually live at any given point (this analysis does not track
// that, by design -- see docs/limitations.md's "aliasing is shallow"
// boundary). This intentionally costs coverage on the alias's own name
// specifically -- it can no longer independently surface a real bug that
// shows up *only* through calls made via the alias and never through the
// original's own name -- in exchange for never again reporting one that
// only exists because of this identity split. A real diagnostic on the
// *original* binding's own name remains fully available and unaffected
// by this rule, exactly as it always has been.
func resolveAliasEscapes(cancels []*cancelState, groups []*groupState) {
	for changed := true; changed; {
		changed = false
		for _, c := range cancels {
			if c.binding.Escapes {
				continue
			}
			for _, alias := range c.pendingAliasEscapes {
				if alias.binding.Called || alias.binding.Escapes {
					c.binding.Escapes = true
					changed = true
					break
				}
			}
		}
		for _, g := range groups {
			if g.group.Escapes {
				continue
			}
			for _, alias := range g.pendingAliasEscapes {
				if alias.group.Starts > 0 || alias.group.Joined || alias.group.Escapes {
					g.group.Escapes = true
					changed = true
					break
				}
			}
		}
	}
	for _, g := range groups {
		for _, alias := range g.pendingAliasEscapes {
			alias.group.Escapes = true
		}
	}
}

func pairedLHSIsBlank(as *ast.AssignStmt, rhsIndex int) bool {
	if len(as.Rhs) != len(as.Lhs) || rhsIndex >= len(as.Lhs) {
		return false
	}
	id, ok := as.Lhs[rhsIndex].(*ast.Ident)
	return ok && id.Name == "_"
}

func (b *builder) observeContainerEscape(n ast.Node, cancels []*cancelState, groups []*groupState, claimed map[types.Object]bool) {
	// A ValueSpec contains both newly defined identifiers and initializers. Only
	// initializer expressions can store an already-existing lifecycle value.
	nodes := []ast.Node{n}
	if spec, ok := n.(*ast.ValueSpec); ok {
		nodes = nodes[:0]
		for _, value := range spec.Values {
			nodes = append(nodes, value)
		}
	}
	for _, node := range nodes {
		used := objectsUsed(node, b.in.Info, true)
		for _, c := range cancels {
			// claimed holds every binding already accounted for by the
			// narrower, identity-tracked field-capture mechanism
			// (collectFieldCaptures/resolveFieldCaptures) -- skipping it
			// here defers to that mechanism's own, more precise verdict
			// instead of this generic fallback's unconditional "stored
			// anywhere => transferred".
			if c.cancelObj != nil && hasObject(used, c.cancelObj) && !claimed[c.cancelObj] {
				c.binding.Escapes = true
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "ownership-transfer", Message: "cancellation function is stored in another value", Span: ptrSpan(b.span(node))})
			}
		}
		for _, g := range groups {
			if g.obj != nil && hasObject(used, g.obj) && !claimed[g.obj] {
				g.group.Escapes = true
			}
		}
	}
}

// collectFieldCaptures scans body for the shapes field/constructor
// ownership tracking recognizes (docs/roadmap.md item 3): a cancel/group
// binding already recognized in cancels/groups used as the value of a
// named field in a struct composite literal, either (a) that literal
// assigned whole to a single local variable via `:=`/`=`/a `var`
// declaration with an initializer, or (b) that literal constructed
// directly inline as one of a return statement's own result expressions;
// and (c) such a binding assigned directly into an already-tracked
// field via a plain `h.field = value` (captureFieldReassignment), which
// also closes off whichever earlier generation of that same field this
// scan has already captured. Only a keyed struct literal is recognized
// for (a)/(b) -- a positional literal, or a literal for a slice/array/map
// type, is left to the existing generic escape fallback untouched, the
// same as multi-name or blank-discarded assignments and any other shape
// not matching one of these exact narrow patterns. claimed is populated
// with every binding object captured this way, so the caller's generic
// composite-literal/return escape handling knows to defer to
// resolveFieldCaptures's own verdict instead of unconditionally marking
// it transferred on sight -- though a plain `h.field = value` (case (c))
// is deliberately not claimed against the *pre-existing*, unconditional
// escape-assignment fallback (observeEscapeAssignment) the way (a)/(b)
// are: that fallback still marks such a value's own binding Escapes on
// sight, same as before this shape was recognized here at all. What
// changes is only which generation of the *field* a later read
// attributes to -- see fieldCapture.startPos/supersededAt and
// classifyFieldCaptureUse. Nested function literals have independent
// locals and are not descended into, matching the rest of this file's
// scoping.
func (b *builder) collectFieldCaptures(body *ast.BlockStmt, cancels []*cancelState, groups []*groupState) (captures []*fieldCapture, claimed map[types.Object]bool) {
	claimed = map[types.Object]bool{}
	if body == nil || (len(cancels) == 0 && len(groups) == 0) {
		return nil, claimed
	}
	funcDepth := 0
	var nodeIsFuncLit []bool
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			last := len(nodeIsFuncLit) - 1
			if last >= 0 {
				if nodeIsFuncLit[last] {
					funcDepth--
				}
				nodeIsFuncLit = nodeIsFuncLit[:last]
			}
			return true
		}
		_, isFuncLit := n.(*ast.FuncLit)
		nodeIsFuncLit = append(nodeIsFuncLit, isFuncLit)
		if isFuncLit {
			funcDepth++
		}
		if funcDepth > 0 {
			return true
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok != token.DEFINE && x.Tok != token.ASSIGN {
				return true
			}
			if len(x.Lhs) != 1 || len(x.Rhs) != 1 {
				return true
			}
			switch lhs := x.Lhs[0].(type) {
			case *ast.Ident:
				if lhs.Name == "_" {
					return true
				}
				varObj := b.in.Info.ObjectOf(lhs)
				if varObj == nil {
					return true
				}
				if lit := compositeLitOf(x.Rhs[0]); lit != nil {
					captures = append(captures, b.captureFieldsFromLiteral(lit, varObj, -1, cancels, groups, claimed)...)
				}
			case *ast.SelectorExpr:
				if x.Tok != token.ASSIGN {
					return true
				}
				captures = b.captureFieldReassignment(x, lhs, captures, cancels, groups, claimed)
			}
		case *ast.ValueSpec:
			if len(x.Names) != 1 || len(x.Values) != 1 || x.Names[0].Name == "_" {
				return true
			}
			varObj := b.in.Info.ObjectOf(x.Names[0])
			if varObj == nil {
				return true
			}
			if lit := compositeLitOf(x.Values[0]); lit != nil {
				captures = append(captures, b.captureFieldsFromLiteral(lit, varObj, -1, cancels, groups, claimed)...)
			}
		case *ast.ReturnStmt:
			for i, res := range x.Results {
				if lit := compositeLitOf(res); lit != nil {
					captures = append(captures, b.captureFieldsFromLiteral(lit, nil, i, cancels, groups, claimed)...)
				}
			}
		}
		return true
	})
	return captures, claimed
}

// captureFieldsFromLiteral inspects one struct composite literal's own
// keyed elements for a value that is exactly one of cancels'/groups'
// tracked binding objects (not a nested sub-expression using it, matching
// identObject's own narrow unwrapping of `&x`/parens only), returning one
// fieldCapture per match found. Not a struct literal at all (a slice,
// array, or map composite literal, or a struct literal using positional
// rather than keyed elements) yields no captures, leaving those bindings
// for the existing generic escape fallback to handle exactly as before.
func (b *builder) captureFieldsFromLiteral(lit *ast.CompositeLit, varObj types.Object, returnIndex int, cancels []*cancelState, groups []*groupState, claimed map[types.Object]bool) []*fieldCapture {
	if !isStructCompositeLit(lit, b.in.Info) {
		return nil
	}
	var out []*fieldCapture
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		valueObj := identObject(kv.Value, b.in.Info)
		if valueObj == nil {
			continue
		}
		for _, c := range cancels {
			if c.cancelObj != nil && valueObj == c.cancelObj {
				claimed[valueObj] = true
				out = append(out, &fieldCapture{varObj: varObj, fieldName: key.Name, cancel: c, returnIndex: returnIndex})
			}
		}
		for _, g := range groups {
			if g.obj != nil && valueObj == g.obj {
				claimed[valueObj] = true
				out = append(out, &fieldCapture{varObj: varObj, fieldName: key.Name, group: g, returnIndex: returnIndex})
			}
		}
	}
	return out
}

// captureFieldReassignment handles `h.field = value`, a plain (non-
// composite-literal) assignment into a struct field -- the shape
// collectFieldCaptures' own AssignStmt case cannot see, since it only
// recognizes a literal on the right of a whole-variable definition or
// assignment. Two things follow from it, independently of one another:
//
//   - whichever earlier generation of (varObj, fieldName) is still live
//     in captures (supersededAt not yet set -- there is at most one,
//     since each reassignment closes off the previous one the same way)
//     is superseded as of this assignment: the old value is no longer
//     reachable through the field from here on, so a later read through
//     the field must not be credited back to it, and if it was never
//     consumed before this point it is a genuine, positive-evidence
//     leak (resolveFieldCaptures' ordinary "stored, never called" case)
//     rather than the conservative assume-transferred fallback a bare
//     reassignment used to trigger by falling through
//     classifyFieldCaptureUse's own generic otherUse case.
//   - if value is itself one of cancels'/groups' own tracked bindings,
//     not yet claimed some other way, a new generation is opened for it
//     starting immediately after this assignment (fieldCapture.startPos),
//     so a later `h.field()` verifies against the value actually held
//     there rather than against whatever it replaced.
//
// This intentionally only recognizes the same shape captureFieldsFromLiteral
// does one level up: a direct `ident.field = expr`, not a chained or
// double-indirected selector.
func (b *builder) captureFieldReassignment(assign *ast.AssignStmt, lhs *ast.SelectorExpr, captures []*fieldCapture, cancels []*cancelState, groups []*groupState, claimed map[types.Object]bool) []*fieldCapture {
	base, ok := lhs.X.(*ast.Ident)
	if !ok {
		return captures
	}
	varObj := b.in.Info.Uses[base]
	if varObj == nil {
		return captures
	}
	fieldName := lhs.Sel.Name
	for _, fc := range captures {
		if fc.varObj == varObj && fc.fieldName == fieldName && fc.supersededAt == token.NoPos {
			fc.supersededAt = assign.Pos()
		}
	}
	valueObj := identObject(assign.Rhs[0], b.in.Info)
	if valueObj == nil || claimed[valueObj] {
		return captures
	}
	for _, c := range cancels {
		if c.cancelObj != nil && valueObj == c.cancelObj {
			claimed[valueObj] = true
			return append(captures, &fieldCapture{varObj: varObj, fieldName: fieldName, cancel: c, returnIndex: -1, startPos: assign.End()})
		}
	}
	for _, g := range groups {
		if g.obj != nil && valueObj == g.obj {
			claimed[valueObj] = true
			return append(captures, &fieldCapture{varObj: varObj, fieldName: fieldName, group: g, returnIndex: -1, startPos: assign.End()})
		}
	}
	return captures
}

// compositeLitOf unwraps expr down to the struct/slice/map composite
// literal it constructs, if any: `&T{...}` (the overwhelmingly common
// shape for a constructor returning a pointer, or for a locally-held
// handle) and a parenthesized literal are both recognized; anything else
// (an existing variable, a function call, a type conversion of something
// other than a literal) returns nil, since those are not a fresh literal
// this function's own body can attribute a field of to a specific value.
func compositeLitOf(expr ast.Expr) *ast.CompositeLit {
	switch x := expr.(type) {
	case *ast.CompositeLit:
		return x
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return compositeLitOf(x.X)
		}
	case *ast.ParenExpr:
		return compositeLitOf(x.X)
	}
	return nil
}

// isStructCompositeLit reports whether lit's own static type (as recorded
// by the type checker, which is always the pointed-to struct type itself
// even when the literal is immediately addressed with `&`, never the
// pointer type) is a struct. A slice, array, or map composite literal --
// the other kinds sharing the same *ast.CompositeLit node type -- reports
// false, which is what keeps this field-capture mechanism from ever
// attempting to track a binding placed in a container it has no field
// identity for.
func isStructCompositeLit(lit *ast.CompositeLit, info *types.Info) bool {
	t := info.TypeOf(lit)
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Struct)
	return ok
}

// ancestor returns the node n levels up the stack from its top (n=1 is
// the immediate parent, n=2 the grandparent, and so on), or nil if the
// stack is not that deep. See walkFieldCaptureUses for how stack is built
// and maintained during traversal.
func ancestor(stack []ast.Node, n int) ast.Node {
	if len(stack) < n {
		return nil
	}
	return stack[len(stack)-n]
}

// resolveFieldCaptures is field/constructor ownership tracking's own
// verdict step, run once per function body after collectFieldCaptures has
// found every candidate in it (see observeFunctionBody and
// computeFieldOwnership, its two callers). A capture built directly
// inline in a return statement (returnIndex >= 0) has no further local
// evidence to look for -- a fresh literal born inside the return
// statement can't be referenced again -- so it goes straight to
// recordReturnedField. A capture held by a named local variable is
// resolved against the rest of the body via walkFieldCaptureUses: verified
// consumption needs nothing further (Called/Joined is already set);
// verified as returned (and not otherwise used in a way this narrow check
// can't follow) is handed to recordReturnedField the same way; any other,
// less certain use of the variable falls back to the conservative
// assume-transferred default the rest of this file uses whenever a
// value's fate can't be verified; and a variable neither consumed,
// returned, nor used any other way at all is left exactly as constructed
// (Called/Joined/Escapes all false) so the ordinary LL1001/LL1003 checks
// fire on this positive evidence of an unconsumed capability -- the
// "stored struct" leak this mechanism exists to catch. A variable's own
// field can hold more than one capture over the body's lifetime, one per
// generation captureFieldReassignment recognized (the original literal,
// plus one per later `h.field = value`) -- these are resolved exactly
// the same way, independently of each other, with walkFieldCaptureUses
// crediting a given read only to whichever generation was live at that
// read's position.
// collectFieldAliases scans body for a whole-variable copy (`x := w` or
// `x = w`) or pointer alias (`p := &w` or `p = &w`) of a variable already
// known to hold a field capture -- tracked, keyed by canonical variable
// object, true for every var this build already has captures for --
// registering the new variable (x or p) as an alias resolving to the same
// canonical object w itself resolves to (aliasOf[x] = w). This is the
// mechanism behind audit item #5 ("alias/copy consume is fallback, not
// verification"): without it, `x := w; x.cancel()` had no way to credit
// x's own call back to w's capture, since x is a wholly different
// types.Object with no fieldCapture of its own -- the assignment itself
// fell to classifyFieldCaptureUse's generic otherUse fallback for w, which
// happened to also suppress LL1001/LL1003 regardless of whether x (or
// anything else) ever actually consumed the field.
//
// A chained alias (`y := x` where x already aliases w) resolves through
// to w directly, never to x: aliasOf already holds aliasOf[x] = w by the
// time this same top-to-bottom ast.Inspect walk reaches `y := x`, Go's own
// declare-before-use rule guaranteeing x's own aliasing assignment was
// seen first.
//
// Only a bare `ident := ident` or `ident := &ident` is recognized -- a
// struct literal, a function call's result, a field access, an index
// expression, or any other shape is deliberately left alone; those are
// either handled elsewhere (a literal, by collectFieldCaptures itself; a
// constructor call, by the separate verifyConstructorCallerField path
// that calls this same helper) or fall to the ordinary, conservative
// assume-transferred default, as before this capability existed.
func collectFieldAliases(body ast.Node, info *types.Info, tracked map[types.Object]bool, aliasOf map[types.Object]types.Object) {
	ast.Inspect(body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || (as.Tok != token.DEFINE && as.Tok != token.ASSIGN) || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		lhs, ok := as.Lhs[0].(*ast.Ident)
		if !ok || lhs.Name == "_" {
			return true
		}
		lhsObj := info.ObjectOf(lhs)
		if lhsObj == nil {
			return true
		}
		rhs := as.Rhs[0]
		if u, ok := rhs.(*ast.UnaryExpr); ok && u.Op == token.AND {
			rhs = u.X
		}
		rid, ok := rhs.(*ast.Ident)
		if !ok {
			return true
		}
		rhsObj := info.Uses[rid]
		if rhsObj == nil {
			return true
		}
		canonical := rhsObj
		if c, isAlias := aliasOf[rhsObj]; isAlias {
			canonical = c
		}
		if tracked[canonical] {
			aliasOf[lhsObj] = canonical
		}
		return true
	})
}

// isAliasCreatingAssignment reports whether id (an occurrence of a
// canonical, tracked variable or one of its own aliases) is exactly the
// right-hand side -- or, wrapped in `&id`, the operand -- of the single
// assignment statement that collectFieldAliases already recognized as
// creating a new alias for it. walkFieldCaptureUses uses this to treat
// that occurrence as inert (creating the alias, not a read/use of it) the
// same way classifyFieldCaptureUse already treats a tracked field's own
// `h.field = value` write as a documented no-op rather than a generic,
// disqualifying use -- without this, `x := w` would itself mark w
// otherUse on sight, permanently masking any genuine leak neither w nor
// x ever actually consumes.
func isAliasCreatingAssignment(stack []ast.Node, id *ast.Ident, aliasOf map[types.Object]types.Object, info *types.Info) bool {
	rhsExpr := ast.Expr(id)
	parent := ancestor(stack, 1)
	if u, ok := parent.(*ast.UnaryExpr); ok && u.Op == token.AND {
		rhsExpr = ast.Expr(u)
		parent = ancestor(stack, 2)
	}
	as, ok := parent.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || as.Rhs[0] != rhsExpr {
		return false
	}
	lhs, ok := as.Lhs[0].(*ast.Ident)
	if !ok {
		return false
	}
	_, isKnownAlias := aliasOf[info.ObjectOf(lhs)]
	return isKnownAlias
}

func (b *builder) resolveFieldCaptures(fnObj *types.Func, body *ast.BlockStmt, captures []*fieldCapture) {
	if len(captures) == 0 {
		return
	}
	byVar := map[types.Object][]*fieldCapture{}
	for _, c := range captures {
		if c.returnIndex >= 0 {
			b.recordReturnedField(fnObj, c, c.returnIndex)
			continue
		}
		if c.varObj != nil {
			byVar[c.varObj] = append(byVar[c.varObj], c)
		}
	}
	if len(byVar) == 0 {
		return
	}
	tracked := make(map[types.Object]bool, len(byVar))
	for varObj := range byVar {
		tracked[varObj] = true
	}
	aliasOf := map[types.Object]types.Object{}
	collectFieldAliases(body, b.in.Info, tracked, aliasOf)
	consumed := map[*fieldCapture]bool{}
	returnedAt := map[types.Object]int{}
	otherUse := map[types.Object]bool{}
	b.walkFieldCaptureUses(body, byVar, aliasOf, consumed, returnedAt, otherUse)

	for varObj, fcs := range byVar {
		idx, wasReturned := returnedAt[varObj]
		hasOther := otherUse[varObj]
		for _, fc := range fcs {
			if consumed[fc] {
				continue
			}
			switch {
			case hasOther:
				markFieldCaptureFallback(fc)
			case wasReturned:
				b.recordReturnedField(fnObj, fc, idx)
			default:
				markFieldCaptureUnconsumed(fc)
			}
		}
	}
}

// walkFieldCaptureUses is the single whole-body scan every field capture
// in byVar (keyed by the local variable holding it) is resolved against,
// run once per body rather than interleaved with collectFieldCaptures'
// own traversal so that a consuming call or return statement is found
// regardless of its lexical position relative to the capture's own
// definition. It maintains an explicit ancestor stack (the same push-
// before-descend/pop-on-nil-visit idiom observeFunctionBody's own
// funcDepth tracking already uses) so classifyFieldCaptureUse can look at
// an identifier's immediate call/selector context without go/ast's own
// Inspect providing parent links directly.
func (b *builder) walkFieldCaptureUses(body ast.Node, byVar map[types.Object][]*fieldCapture, aliasOf map[types.Object]types.Object, consumed map[*fieldCapture]bool, returnedAt map[types.Object]int, otherUse map[types.Object]bool) {
	if body == nil || len(byVar) == 0 {
		return
	}
	var stack []ast.Node
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := n.(*ast.Ident); ok && id.Name != "_" {
			if obj := b.in.Info.Uses[id]; obj != nil {
				canonical := obj
				if c, isAlias := aliasOf[obj]; isAlias {
					canonical = c
				}
				if fcs, tracked := byVar[canonical]; tracked && !isAliasCreatingAssignment(stack, id, aliasOf, b.in.Info) {
					b.classifyFieldCaptureUse(stack, id, canonical, fcs, consumed, returnedAt, otherUse)
				}
			}
		}
		stack = append(stack, n)
		return true
	})
}

// classifyFieldCaptureUse decides what one identifier occurrence of a
// captured variable (id, resolving to obj, tracked by fcs) means for
// resolveFieldCaptures' final verdict:
//
//   - h.otherField, where otherField doesn't match any of fcs' own field
//     names: an incidental, harmless use of the same variable for
//     something unrelated (e.g. reading a sibling field for a log
//     message) -- neither consumption nor disqualifying, so it is
//     silently ignored.
//   - h.method(...), where method is a method (not a field): followed
//     into the method's own body by followHandleMethod, which credits
//     whichever of fcs' fields that body consumes (through the receiver,
//     to any depth of same-package method calls) back to this call site,
//     and falls back to otherUse if the body can't be seen or does
//     something with the receiver this check does not follow.
//   - h.field(...), where field matches a tracked cancel binding's field
//     name and the selector is itself being called: verified consumption
//     -- marks Called and records evidence, the same shape a direct
//     `cancel()` call already gets. If field has been reassigned earlier
//     in the body (see captureFieldReassignment), this credits whichever
//     generation of the binding is actually live at this position, not
//     necessarily the one fcs was originally built from.
//   - h.field.Add(...)/.Go(...)/.Wait(...), where field matches a tracked
//     group binding's field name: verified worker-accounting/consumption
//     through the field, mirroring observeCall's direct-receiver handling
//     for the same three methods.
//   - h.field = value, a direct write to a tracked field: neither a read
//     nor a disqualifying use. captureFieldReassignment already recorded
//     its consequences when the body was first scanned -- the old
//     generation's supersededAt, and a new generation if value is itself
//     one of this build's own tracked bindings -- so the write itself is
//     a no-op here, rather than the otherUse fallback a plain
//     reassignment used to trigger.
//   - h appearing directly as one of a return statement's own result
//     expressions: recorded by position for resolveFieldCaptures to hand
//     to recordReturnedField (the "constructor" shape).
//   - h passed as a direct argument to a same-package call (`register(h)`,
//     not h itself being called as a function value): followed into the
//     callee's own body, at the corresponding parameter, by
//     followHandleArgument -- the argument-passing analog of
//     followHandleMethod above, crediting whatever the callee consumes on
//     h's behalf back to this call site, and falling back to otherUse on
//     the same terms (an unresolvable callee, a spread/variadic argument,
//     or anything the callee's own body does with its parameter this
//     check does not follow).
//   - anything else -- the field is referenced but not called, an
//     unrelated method is called on it, or used any other way this
//     narrow check does not attempt to follow: marked otherUse,
//     resolveFieldCaptures' signal to fall back to the conservative
//     assume-transferred default rather than guess.
func (b *builder) classifyFieldCaptureUse(stack []ast.Node, id *ast.Ident, obj types.Object, fcs []*fieldCapture, consumed map[*fieldCapture]bool, returnedAt map[types.Object]int, otherUse map[types.Object]bool) {
	parent := ancestor(stack, 1)
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.X == ast.Expr(id) {
		fieldName := sel.Sel.Name
		named := false
		var active *fieldCapture
		for _, fc := range fcs {
			if fc.fieldName != fieldName {
				continue
			}
			named = true
			if fc.startPos != token.NoPos && id.Pos() < fc.startPos {
				continue // this generation didn't exist yet at this point
			}
			if fc.supersededAt != token.NoPos && id.Pos() >= fc.supersededAt {
				continue // a later assignment had already replaced it by here
			}
			active = fc
			break
		}
		if !named {
			// Either an unrelated field (harmless) or a method call
			// through the handle, whose body may well consume one of the
			// tracked fields on the handle's behalf (`w.Stop()` calling
			// `w.cancel()`) -- see followHandleMethod.
			b.followHandleMethod(stack, sel, obj, fcs, consumed, otherUse)
			return
		}
		if assign, ok := ancestor(stack, 2).(*ast.AssignStmt); ok && assign.Tok == token.ASSIGN && len(assign.Lhs) == 1 && assign.Lhs[0] == ast.Expr(sel) {
			// `h.field = value`: the overwrite itself. captureFieldReassignment
			// already recorded its consequences (the old generation's
			// supersededAt, and a new generation if value is itself
			// trackable) when the body was first scanned; the write
			// occurrence here is neither a read of the old value nor a
			// use this check needs to fall back on.
			return
		}
		if active == nil {
			// fieldName names a field this build tracks somewhere in the
			// function, but no generation covers this exact position --
			// the field holds a value at this point (e.g. overwritten
			// with something not itself tracked) that nothing here can
			// verify one way or the other. Neither consumption nor a
			// disqualifying use of the capture that does exist.
			return
		}
		grand := ancestor(stack, 2)
		if call, ok := grand.(*ast.CallExpr); ok && call.Fun == ast.Expr(sel) {
			if active.cancel != nil {
				b.markCancelFieldConsumed(active, consumed, call, "")
				return
			}
		}
		if outer, ok := grand.(*ast.SelectorExpr); ok && outer.X == ast.Expr(sel) {
			method := outer.Sel.Name
			if method == "Add" || method == "Go" || method == "Wait" {
				if call, ok := ancestor(stack, 3).(*ast.CallExpr); ok && call.Fun == ast.Expr(outer) {
					if active.group != nil {
						b.markGroupFieldConsumed(active, method, consumed, call, "")
						return
					}
				}
			}
		}
		otherUse[obj] = true
		return
	}
	if ret, ok := parent.(*ast.ReturnStmt); ok {
		for i, r := range ret.Results {
			if r == ast.Expr(id) {
				returnedAt[obj] = i
				return
			}
		}
	}
	if as, ok := parent.(*ast.AssignStmt); ok {
		for i, rhs := range as.Rhs {
			if rhs == ast.Expr(id) && pairedLHSIsBlank(as, i) {
				// `_ = h`: the common idiom for explicitly discarding a
				// value (often just to satisfy Go's "declared and not
				// used" rule) -- harmless and not a real use, the same
				// way accessing an unrelated field is.
				return
			}
		}
	}
	if call, ok := parent.(*ast.CallExpr); ok && call.Fun != ast.Expr(id) {
		// h passed as a direct argument to some call (`register(h)`):
		// may well be dropped harmlessly, or consumed on h's behalf
		// through the callee's own parameter -- see followHandleArgument.
		// (call.Fun != id excludes h itself being called as a function
		// value, which isn't this shape and falls through to otherUse
		// below like any other unresolvable use.)
		b.followHandleArgument(call, ast.Expr(id), obj, fcs, consumed, otherUse)
		return
	}
	otherUse[obj] = true
}

// noReceiverCycle is receiverSummaryOf's "no cycle detected" marker: larger
// than any real receiverStack index, so taking a minimum over several
// results leaves it untouched unless one of them actually saw a cycle.
const noReceiverCycle = int(^uint(0) >> 1)

// maxReceiverDepth bounds how deep handleSummaryOf follows a chain of
// same-package calls reachable from one handle -- method calls, calls
// passing the handle on as an argument, or any mix of the two. Real
// chains are a handful of hops long; the bound exists only so a
// pathological or generated call graph cannot make one handle's verdict
// arbitrarily expensive. Hitting it is treated as "cannot resolve"
// (assume transferred), never as "not consumed".
const maxReceiverDepth = 16

// receiverSummary is what one same-package function body does with one of
// its own local variables -- a method's receiver, or a plain function's
// parameter -- recorded independently of which fields any particular
// caller happens to be tracking, which is what makes it safe to memoize
// per variable (builder.receiverSummaries) and reuse for every call site
// that reaches that same variable, whether through a method call or a
// same-package function argument. It is the handle-passing analog of
// paramConsumption for a bare cancel parameter: the same "is it called,
// or does it go somewhere this check can't follow" question, asked of a
// struct's fields reachable through one of the callee's own local
// variables instead of the cancel/group value itself.
type receiverSummary struct {
	// called holds the name of every direct field of the receiver that
	// the body (or a further same-package method it calls on the same
	// receiver) calls: `r.f()`.
	called map[string]bool
	// waited holds every direct field the body joins: `r.f.Wait()`.
	// Add/Go through a field are deliberately not recorded: they don't
	// consume anything, and crediting worker starts made inside a method
	// to the caller's own Add/Done accounting is a separate, larger
	// question than this summary answers.
	waited map[string]bool
	// fieldEscaped holds every direct field the body references in any
	// way other than the calls above (nil-checked, assigned, passed on,
	// method called through it other than Wait/Add/Go, ...) -- the
	// receiver-side twin of classifyFieldCaptureUse's "anything else"
	// fallback for a tracked field.
	fieldEscaped map[string]bool
	// escapes is true if self is used in a way this check does not
	// follow: returned, assigned anywhere, a method or function value
	// taken without being called, passed as an argument to a call this
	// check could not resolve to a same-package parameter (see
	// resolveCallArgumentParam), or the body of a further method call or
	// argument-passed call on it could not itself be resolved. Passed as
	// an argument that *does* resolve is not automatically an escape --
	// see the CallExpr case in classifyReceiverUse -- self's own summary
	// merges the callee's instead, the same as a method call already
	// does.
	escapes bool
}

func newReceiverSummary() *receiverSummary {
	return &receiverSummary{called: map[string]bool{}, waited: map[string]bool{}, fieldEscaped: map[string]bool{}}
}

// merge folds o (a further method's summary, reached through a call on
// the same receiver) into s.
func (s *receiverSummary) mergeInvocation(o *receiverSummary, async bool) {
	if !async {
		s.merge(o)
		return
	}
	for f := range o.called {
		s.fieldEscaped[f] = true
	}
	for f := range o.fieldEscaped {
		s.fieldEscaped[f] = true
	}
	s.escapes = s.escapes || o.escapes
}

func (s *receiverSummary) merge(o *receiverSummary) {
	for f := range o.called {
		s.called[f] = true
	}
	for f := range o.waited {
		s.waited[f] = true
	}
	for f := range o.fieldEscaped {
		s.fieldEscaped[f] = true
	}
	s.escapes = s.escapes || o.escapes
}

// argumentPositionOf returns the index of expr within call's own direct
// argument list (matched by AST identity, not by variadic spread -- see
// argumentIndexOf for that separate, narrower case Phase 5's direct-
// cancel-argument check also handles), or -1 if expr is not one of them
// (in particular, if expr is call.Fun itself: self called as a value,
// not passed as an argument).
func argumentPositionOf(call *ast.CallExpr, expr ast.Expr) int {
	for i, arg := range call.Args {
		if arg == expr {
			return i
		}
	}
	return -1
}

// resolveCallArgumentParam resolves, for argExpr appearing as one of
// call's own direct arguments, the same-package callee function and the
// specific parameter object argExpr is passed into -- the "same-package
// handle argument" shape followHandleArgument and classifyReceiverUse's
// own CallExpr case both resolve through, reusing resolveCalleeFunc (the
// same callee resolution Phase 5's direct-cancel-argument check uses) and
// paramObjectAtIndex. fn is nil if the callee itself can't be resolved;
// paramObj is nil if the callee resolves but argExpr isn't one of its
// direct arguments, or its own AST declaration isn't available to name a
// parameter from (a cross-package or otherwise unavailable callee) --
// callers must treat either as "unresolved", not as "does not consume".
func (b *builder) resolveCallArgumentParam(call *ast.CallExpr, argExpr ast.Expr) (fn *types.Func, paramObj types.Object) {
	fn = b.resolveCalleeFunc(call.Fun)
	if fn == nil {
		return nil, nil
	}
	index := argumentPositionOf(call, argExpr)
	if index == -1 {
		return fn, nil
	}
	decl := b.funcs[fn]
	if decl == nil {
		return fn, nil
	}
	return fn, paramObjectAtIndex(b.in.Info, decl, index)
}

// followHandleArgument is classifyFieldCaptureUse's handling of h
// appearing as a direct argument to a same-package function call
// (`register(h)`), the "handle passed as an argument" analog of
// followHandleMethod: passing a struct handle to a function is not the
// same as passing the cancel func stored inside it, which already gets
// Phase 5's own verified-consumption treatment via observeCall/
// argumentConsumed -- without this, a call receiving the *handle*
// (rather than the cancel func directly) fell straight to the
// conservative assume-transferred fallback regardless of what the
// callee's own body actually did with it, even a same-package callee
// that plainly drops it on the floor.
//
// The verdict comes from paramSummaryOf(calleeFn, argIndex), the same
// per-local-variable summary followHandleMethod uses for a method's own
// receiver, applied here to the callee's corresponding parameter instead:
//
//   - a tracked cancel field the callee's body calls (through its own
//     parameter, to any depth of further same-package calls or method
//     calls reachable from it), or a tracked group field it Waits, is
//     credited as consumed at *this* call site (the caller's own
//     `register(h)`), the same bookkeeping a direct `h.cancel()` or
//     `h.Stop()` gets;
//   - a callee that can't be resolved to a same-package body (another
//     package, a variable of function type Phase 5's own
//     resolveCalleeFunc single-assignment case aside, beyond
//     max_functions), that isn't called with h at a fixed, single
//     argument position (h is spread from a slice, or passed via `...`;
//     unlike Phase 5's own argumentIndexOf, that narrower case is not
//     attempted here), or does anything with its parameter this check
//     does not follow (see receiverSummary.escapes), marks the handle
//     otherUse -- the same conservative fallback the rest of this
//     mechanism uses;
//   - a tracked field the callee's body touches in some other way (see
//     receiverSummary.fieldEscaped) and does not consume also marks
//     otherUse;
//   - anything else -- the parameter is fully visible and simply
//     doesn't consume this field -- leaves that field unconsumed, so a
//     callee that only consumes *some* of the handle's fields still
//     leaves the rest reported.
func (b *builder) followHandleArgument(call *ast.CallExpr, argExpr ast.Expr, obj types.Object, fcs []*fieldCapture, consumed map[*fieldCapture]bool, otherUse map[types.Object]bool) {
	fn, paramObj := b.resolveCallArgumentParam(call, argExpr)
	if fn == nil {
		otherUse[obj] = true
		return
	}
	sum, _, ok := b.handleSummaryOf(fn, paramObj)
	if !ok {
		otherUse[obj] = true
		return
	}
	for _, fc := range fcs {
		switch {
		case fc.cancel != nil && sum.called[fc.fieldName]:
			b.markCancelFieldConsumed(fc, consumed, call, fn.Name())
		case fc.group != nil && sum.waited[fc.fieldName]:
			b.markGroupFieldConsumed(fc, "Wait", consumed, call, fn.Name())
		}
	}
	if sum.escapes {
		otherUse[obj] = true
		return
	}
	for _, fc := range fcs {
		if sum.fieldEscaped[fc.fieldName] && !consumed[fc] {
			otherUse[obj] = true
			return
		}
	}
}

// receiverObject returns the receiver variable declared by decl, or nil
// if there is none a body could refer to (a plain function, an unnamed
// receiver, or `_`).
func (b *builder) receiverObject(decl *ast.FuncDecl) types.Object {
	if decl.Recv == nil || len(decl.Recv.List) != 1 {
		return nil
	}
	names := decl.Recv.List[0].Names
	if len(names) != 1 || names[0].Name == "_" {
		return nil
	}
	return b.in.Info.Defs[names[0]]
}

// followHandleMethod is classifyFieldCaptureUse's handling of `h.M`
// where M is not one of the fields being tracked. If M is a field, it is
// simply an unrelated sibling and harmless. If M is a method, its body
// may consume a tracked field on the handle's behalf -- the ordinary
// shape of a handle type (`func (w *Worker) Stop() { w.cancel() }`),
// which classifyFieldCaptureUse used to ignore entirely, leaving the
// capture "never consumed" and firing LL1001/LL1003 on code that in fact
// stops its worker.
//
// The verdict comes from receiverSummaryOf(M):
//
//   - a tracked cancel field the method calls, or a tracked group field
//     it Waits, is credited as consumed at *this* call (the caller's
//     `h.M()`), the same bookkeeping a direct `h.cancel()` gets;
//   - a method that cannot be resolved to a same-package body (another
//     package, an interface, beyond max_functions), that is not called
//     directly (a method value), or that does anything with the receiver
//     itself this check does not follow (see receiverSummary.escapes),
//     marks the handle otherUse -- the same conservative
//     assume-transferred fallback the rest of this mechanism uses;
//   - a tracked field the method touches in some other way (see
//     receiverSummary.fieldEscaped) and does not consume also marks
//     otherUse;
//   - anything else -- the method exists, is fully visible, and simply
//     doesn't consume this field -- leaves that field unconsumed, so a
//     handle whose method only consumes *some* of its fields still gets
//     its remaining fields reported.
//
// A method promoted from an embedded struct (a selection through more
// than one field) is ignored: its receiver is the embedded value, which
// cannot reach the enclosing struct's own tracked fields.
func (b *builder) followHandleMethod(stack []ast.Node, sel *ast.SelectorExpr, obj types.Object, fcs []*fieldCapture, consumed map[*fieldCapture]bool, otherUse map[types.Object]bool) {
	selection := b.in.Info.Selections[sel]
	if selection == nil || selection.Kind() != types.MethodVal {
		return // an unrelated field access through the same variable; harmless
	}
	if len(selection.Index()) != 1 {
		return // promoted from an embedded field: cannot see this handle's own fields
	}
	call, isCall := ancestor(stack, 2).(*ast.CallExpr)
	if !isCall || call.Fun != ast.Expr(sel) {
		// `f := h.Stop` / `defer h.Stop` / passed as a value: the call
		// happens somewhere this check does not follow.
		otherUse[obj] = true
		return
	}
	fn, _ := selection.Obj().(*types.Func)
	if fn == nil {
		otherUse[obj] = true
		return
	}
	sum, _, ok := b.receiverSummaryOf(fn)
	if !ok {
		otherUse[obj] = true
		return
	}
	for _, fc := range fcs {
		switch {
		case fc.cancel != nil && sum.called[fc.fieldName]:
			b.markCancelFieldConsumed(fc, consumed, call, fn.Name())
		case fc.group != nil && sum.waited[fc.fieldName]:
			b.markGroupFieldConsumed(fc, "Wait", consumed, call, fn.Name())
		}
	}
	if sum.escapes {
		otherUse[obj] = true
		return
	}
	for _, fc := range fcs {
		if sum.fieldEscaped[fc.fieldName] && !consumed[fc] {
			otherUse[obj] = true
			return
		}
	}
}

// handleSummaryOf is the shared implementation behind receiverSummaryOf
// and paramSummaryOf: it summarizes what fn's own body does with one of
// its own local variables, self -- fn's receiver or one of its
// parameters, whichever the caller already resolved -- following further
// same-package calls reachable from self (a method call on it, or self
// passed on as a plain function argument) into their own bodies in turn.
// See receiverSummary for what the result records.
//
// ok is false when fn has no same-package body this build can inspect
// (a different package, an interface method, a function beyond the
// max_functions bound, or a chain deeper than maxReceiverDepth), or self
// itself could not be resolved (an unnamed or blank receiver/parameter):
// the caller must treat that as "unresolved", never as "does not
// consume".
//
// Results are memoized per local-variable object, except that a summary
// computed while a cycle back into an in-progress variable was hit is
// incomplete for everything above that cycle's entry point (the cycle's
// contribution was cut off to guarantee termination) and must not be
// cached: the second return value is the lowest receiverStack index of
// any such cycle target (noReceiverCycle if none), which each frame
// compares against its own index to decide whether its result is
// complete. A frame that is itself the cycle target is complete -- its
// own walk already covers everything the cycle would have re-added -- so
// the marker stops there. Keying the cache and the cycle guard by the
// variable object itself, rather than by (function, which-parameter),
// means a mutually recursive chain that mixes methods and plain
// functions -- `Stop` calling `helper(w)` which calls `w.shutdown()` --
// is guarded correctly however it loops back, since each hop's "self" is
// a distinct object regardless of which shape reached it.
func (b *builder) handleSummaryOf(fn *types.Func, self types.Object) (sum *receiverSummary, lowestCycle int, ok bool) {
	fn = fn.Origin()
	decl := b.funcs[fn]
	if decl == nil || decl.Body == nil || !b.analyzed[fn] || self == nil {
		return nil, noReceiverCycle, false
	}
	if done, cached := b.receiverSummaries[self]; cached {
		return done, noReceiverCycle, true
	}
	for i, active := range b.receiverStack {
		if active == self {
			return newReceiverSummary(), i, true
		}
	}
	if len(b.receiverStack) >= maxReceiverDepth {
		// -1 (lower than any real index) keeps every frame above from
		// caching a result that depended on where the chain happened to
		// start.
		return nil, -1, false
	}
	index := len(b.receiverStack)
	b.receiverStack = append(b.receiverStack, self)
	sum = newReceiverSummary()
	lowestCycle = b.walkReceiverUses(decl.Body, self, sum)
	b.receiverStack = b.receiverStack[:index]
	if lowestCycle >= index {
		b.receiverSummaries[self] = sum
		lowestCycle = noReceiverCycle
	}
	return sum, lowestCycle, true
}

// receiverSummaryOf is handleSummaryOf specialized to fn's own receiver,
// for a method call (`h.M()`, followHandleMethod) or a method called on
// some other local variable partway through a chain
// (classifyReceiverUse's own MethodVal case).
func (b *builder) receiverSummaryOf(fn *types.Func) (sum *receiverSummary, lowestCycle int, ok bool) {
	fn = fn.Origin()
	decl := b.funcs[fn]
	if decl == nil {
		return nil, noReceiverCycle, false
	}
	return b.handleSummaryOf(fn, b.receiverObject(decl))
}

// paramSummaryOf is handleSummaryOf specialized to one of fn's own
// parameters, identified by its zero-based index (flattening grouped
// names, matching paramObjectAtIndex/argumentIndexOf's own indexing) --
// for a same-package function called with a tracked handle as a direct
// argument (`register(h)`, followHandleArgument), or such a call made
// partway through a chain (classifyReceiverUse's own CallExpr case).
func (b *builder) paramSummaryOf(fn *types.Func, index int) (sum *receiverSummary, lowestCycle int, ok bool) {
	fn = fn.Origin()
	decl := b.funcs[fn]
	if decl == nil {
		return nil, noReceiverCycle, false
	}
	return b.handleSummaryOf(fn, paramObjectAtIndex(b.in.Info, decl, index))
}

// walkReceiverUses classifies every occurrence of recv in body into sum,
// using the same explicit-ancestor-stack idiom walkFieldCaptureUses does,
// and returns the lowest cycle marker any of them reported (see
// receiverSummaryOf).
func (b *builder) walkReceiverUses(body *ast.BlockStmt, recv types.Object, sum *receiverSummary) int {
	lowest := noReceiverCycle
	var stack []ast.Node
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := n.(*ast.Ident); ok && b.in.Info.Uses[id] == recv {
			if low := b.classifyReceiverUse(stack, id, sum); low < lowest {
				lowest = low
			}
		}
		stack = append(stack, n)
		return true
	})
	return lowest
}

// classifyReceiverUse is classifyFieldCaptureUse's counterpart for one
// occurrence of a same-package function's own receiver or parameter
// variable (self, whichever handleSummaryOf resolved), recording into
// sum rather than into any particular capture's verdict. A further
// same-package call reachable from self -- a method call on it, or self
// passed on as a direct argument to another function -- recurses via
// handleSummaryOf and merges the result, the same as followHandleMethod
// and followHandleArgument do at the top level; anything else this
// narrow check does not follow marks sum.escapes. It returns a cycle
// marker exactly as handleSummaryOf defines it.
func (b *builder) classifyReceiverUse(stack []ast.Node, id *ast.Ident, sum *receiverSummary) int {
	switch parent := ancestor(stack, 1).(type) {
	case *ast.SelectorExpr:
		if parent.X != ast.Expr(id) {
			sum.escapes = true
			return noReceiverCycle
		}
		selection := b.in.Info.Selections[parent]
		if selection == nil {
			sum.escapes = true
			return noReceiverCycle
		}
		switch selection.Kind() {
		case types.FieldVal:
			if len(selection.Index()) == 1 {
				b.classifyReceiverFieldUse(stack, parent, sum)
			}
			// A promoted field (through an embedded struct) can't be one
			// of the keyed-literal fields anything tracks.
		case types.MethodVal:
			if len(selection.Index()) != 1 {
				return noReceiverCycle // promoted: cannot reach this receiver's own fields
			}
			call, isCall := ancestor(stack, 2).(*ast.CallExpr)
			callee, _ := selection.Obj().(*types.Func)
			if !isCall || call.Fun != ast.Expr(parent) || callee == nil {
				sum.escapes = true
				return noReceiverCycle
			}
			calleeSum, low, ok := b.receiverSummaryOf(callee)
			if !ok {
				sum.escapes = true
				return low
			}
			sum.mergeInvocation(calleeSum, b.asyncCalls[call])
			return low
		default:
			sum.escapes = true
		}
	case *ast.AssignStmt:
		for i, rhs := range parent.Rhs {
			if rhs == ast.Expr(id) && pairedLHSIsBlank(parent, i) {
				return noReceiverCycle // `_ = r`: not a real use
			}
		}
		sum.escapes = true
	case *ast.CallExpr:
		if parent.Fun == ast.Expr(id) {
			sum.escapes = true // called as a function value: not attempted
			return noReceiverCycle
		}
		fn, paramObj := b.resolveCallArgumentParam(parent, id)
		if fn == nil {
			sum.escapes = true
			return noReceiverCycle
		}
		calleeSum, low, ok := b.handleSummaryOf(fn, paramObj)
		if !ok {
			sum.escapes = true
			return low
		}
		sum.mergeInvocation(calleeSum, b.asyncCalls[parent])
		return low
	default:
		// Returned, passed as an argument, stored, address taken, ranged
		// over, ...: not something this check follows.
		sum.escapes = true
	}
	return noReceiverCycle
}

// classifyReceiverFieldUse records what one `r.f` (a direct field of the
// receiver) is used for, mirroring the tracked-field half of
// classifyFieldCaptureUse: called, Waited, Add/Go'd (neutral), or
// anything else (fieldEscaped).
func (b *builder) classifyReceiverFieldUse(stack []ast.Node, sel *ast.SelectorExpr, sum *receiverSummary) {
	field := sel.Sel.Name
	grand := ancestor(stack, 2)
	if call, ok := grand.(*ast.CallExpr); ok && call.Fun == ast.Expr(sel) {
		if b.asyncCalls[call] {
			sum.fieldEscaped[field] = true
		} else {
			sum.called[field] = true
		}
		return
	}
	if outer, ok := grand.(*ast.SelectorExpr); ok && outer.X == ast.Expr(sel) {
		if call, ok := ancestor(stack, 3).(*ast.CallExpr); ok && call.Fun == ast.Expr(outer) {
			switch outer.Sel.Name {
			case "Wait":
				if !b.asyncCalls[call] {
					sum.waited[field] = true
				}
				return
			case "Add", "Go":
				return
			}
		}
	}
	sum.fieldEscaped[field] = true
}

// markCancelFieldConsumed records verified consumption of a cancel
// binding through a struct field: the same Called flag and call-site
// bookkeeping a direct `cancel()` call gets from observeCall, so every
// downstream consumer (LL1001's own check, computeOrdering's stop-
// signal detection) treats the two identically.
//
// via is empty for a call made directly through the field (`h.cancel()`),
// and otherwise names the same-package method (`h.Stop()`) whose own body
// makes that call on the handle's behalf -- in which case call is still
// the *caller's* call expression (`h.Stop()`), never a node inside the
// method's body: computeOrdering and the LL1005 stop-signal check
// look call sites up in the CFG of the function being analyzed, which
// only contains the caller's own nodes.
func (b *builder) markCancelFieldConsumed(fc *fieldCapture, consumed map[*fieldCapture]bool, call *ast.CallExpr, via string) {
	if b.asyncCalls[call] {
		consumed[fc] = true
		fc.cancel.binding.Escapes = true
		fc.cancel.callSites = append(fc.cancel.callSites, call)
		fc.cancel.binding.Evidence = append(fc.cancel.binding.Evidence, model.Evidence{Kind: "async-transfer", Message: "field cleanup is passed to another goroutine", Span: ptrSpan(b.span(call))})
		return
	}
	message := fmt.Sprintf("cancellation function is called through field %q", fc.fieldName)
	if via != "" {
		message = fmt.Sprintf("cancellation function is called through field %q inside method %s", fc.fieldName, via)
	}
	consumed[fc] = true
	fc.cancel.binding.Called = true
	fc.cancel.callSites = append(fc.cancel.callSites, call)
	fc.cancel.binding.Evidence = append(fc.cancel.binding.Evidence, model.Evidence{
		Kind: "field-consumed", Message: message, Span: ptrSpan(b.span(call)),
	})
}

// markGroupFieldConsumed records verified worker-accounting or join
// consumption of a group binding through a struct field, mirroring
// observeCall's direct-receiver handling for the same three methods:
// Add/Go increment Starts, Wait sets Joined and records a call site
// (for computeOrdering's own CFG-based ordering checks) the same
// way a direct `wg.Wait()` does. Only Wait marks the capture itself
// resolved (consumed): an Add/Go-only capture still needs a
// consumption/return/other-use verdict for its own sake, since seeing a
// worker started through the field says nothing about whether it is
// ever joined through the field too.
//
// via has the same meaning as in markCancelFieldConsumed; only Wait is
// ever credited through a method (see followHandleMethod).
func (b *builder) markGroupFieldConsumed(fc *fieldCapture, method string, consumed map[*fieldCapture]bool, call *ast.CallExpr, via string) {
	switch method {
	case "Add", "Go":
		fc.group.group.Starts++
		fc.group.startCalls = append(fc.group.startCalls, call)
		fc.group.group.Evidence = append(fc.group.group.Evidence, model.Evidence{Kind: "worker-start", Message: fmt.Sprintf("worker accounting starts here (through field %q)", fc.fieldName), Span: ptrSpan(b.span(call))})
	case "Wait":
		if b.asyncCalls[call] {
			fc.group.group.Evidence = append(fc.group.group.Evidence, model.Evidence{Kind: "async-join", Message: "asynchronous field Wait does not join before the owner returns", Span: ptrSpan(b.span(call))})
			return
		}
		fc.group.group.Joined = true
		fc.group.waitCallSites = append(fc.group.waitCallSites, call)
		message := fmt.Sprintf("group is joined here, through field %q", fc.fieldName)
		if via != "" {
			message = fmt.Sprintf("group is joined here, through field %q inside method %s", fc.fieldName, via)
		}
		fc.group.group.Evidence = append(fc.group.group.Evidence, model.Evidence{Kind: "join", Message: message, Span: ptrSpan(b.span(call))})
		consumed[fc] = true
	}
}

// markFieldCaptureFallback applies this file's ordinary conservative
// assume-transferred default (the same one observeContainerEscape's own
// generic fallback uses) to a capture whose fate resolveFieldCaptures
// could not verify with confidence.
func markFieldCaptureFallback(fc *fieldCapture) {
	if fc.cancel != nil {
		fc.cancel.binding.Escapes = true
		fc.cancel.binding.Evidence = append(fc.cancel.binding.Evidence, model.Evidence{Kind: "ownership-transfer", Message: fmt.Sprintf("cancellation function is stored in field %q; further use is not verified", fc.fieldName)})
	}
	if fc.group != nil {
		fc.group.group.Escapes = true
	}
}

// markFieldCaptureUnconsumed records evidence for a capture confidently
// verified as local and never consumed (resolveFieldCaptures' positive
// "stored struct" leak case), without itself setting Escapes -- leaving
// it false is what lets LL1001/LL1003's own ordinary checks fire.
func markFieldCaptureUnconsumed(fc *fieldCapture) {
	if fc.cancel != nil {
		fc.cancel.binding.Evidence = append(fc.cancel.binding.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("stored in field %q, but that field is never called", fc.fieldName)})
	}
	if fc.group != nil {
		fc.group.group.Evidence = append(fc.group.group.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("stored in field %q, but that field is never joined", fc.fieldName)})
	}
}

// recordReturnedField is the shared landing point for both a capture
// known outright to be returned (an inline literal in a return
// statement) and one resolveFieldCaptures determined is returned via a
// local variable. It registers the constructor shape into
// b.returnFieldInfo (for computeConstructorCallerConsumption to find, on
// the pre-pass call from computeFieldOwnership) and settles the
// constructor's own binding.
//
// A returned handle is an ownership transfer: the constructor no longer
// holds the obligation, each direct caller does, one distinct obligation
// per call site. So once any caller has been verified, the constructor's
// own binding is settled as transferred (Escapes) and never reports on
// the callers' behalf; each caller whose own handle is not consumed (or
// only on some paths) is reported at its own call site instead, via
// pendingObligations/callerFindings. With no verified caller (the
// constructor is never called in this package, or every caller does
// something this check cannot follow) the ordinary conservative
// assume-transferred fallback applies, exactly as before.
//
// Merging the callers' verdicts into one flag on the constructor, as this
// used to, let a single good caller silence every bad one (audit
// finding F2).
func (b *builder) recordReturnedField(fnObj *types.Func, fc *fieldCapture, resultIndex int) {
	var bindingObj types.Object
	switch {
	case fc.cancel != nil:
		bindingObj = fc.cancel.cancelObj
	case fc.group != nil:
		bindingObj = fc.group.obj
	}
	if bindingObj == nil {
		return
	}
	if fnObj != nil {
		var kind string
		switch {
		case fc.cancel != nil:
			kind = "cancel"
		case fc.group != nil:
			kind = groupKind(bindingObj.Type())
		}
		b.appendReturnFieldSite(bindingObj, returnFieldSite{fieldName: fc.fieldName, resultIndex: resultIndex, fn: fnObj, kind: kind})
	}
	sites := b.callerSitesFor(bindingObj)
	if len(sites) == 0 {
		markFieldCaptureFallback(fc)
		return
	}
	msg := fmt.Sprintf("returned via field %q; ownership passes to each direct caller, which is checked at its own call site", fc.fieldName)
	preEscapes := false
	if fc.cancel != nil {
		preEscapes = fc.cancel.binding.Escapes
		fc.cancel.binding.Escapes = true
		fc.cancel.binding.Evidence = append(fc.cancel.binding.Evidence, model.Evidence{Kind: "ownership-transfer", Message: msg})
	}
	if fc.group != nil {
		preEscapes = fc.group.group.Escapes
		fc.group.group.Escapes = true
		fc.group.group.Evidence = append(fc.group.group.Evidence, model.Evidence{Kind: "ownership-transfer", Message: msg})
	}
	if b.collectObligations && !preEscapes {
		b.pendingObligations = append(b.pendingObligations, pendingObligation{cancel: fc.cancel, group: fc.group, fieldName: fc.fieldName, sites: sites})
	}
}

// callerSiteKey identifies one verified constructor call site's
// contribution: the call expression itself (each call creates a distinct
// runtime handle) plus which result/field of it was checked.
type callerSiteKey struct {
	call        *ast.CallExpr
	resultIndex int
	fieldName   string
}

// callerVerdict is one call site's own verified verdict; see
// builder.callerVerdicts.
type callerVerdict struct {
	callerName  string
	constructor *types.Func
	kind        string
	unverified  bool
	consumed    bool
	onAllPaths  bool
}

// callerSite is the per-call-site view callerSitesFor folds
// callerVerdicts into: one entry per constructor call, regardless of how
// many result/field sites of the same binding it was checked against.
type callerSite struct {
	call        *ast.CallExpr
	callerName  string
	constructor *types.Func
	kind        string
	consumed    bool
	onAllPaths  bool
}

// callerSitesFor folds b.callerVerdicts[bindingObj] into one verdict per
// constructor call, in source order. A binding stored in more than one
// field or result is still one runtime obligation, so consuming any of
// them discharges it (consumed is an OR, and so is onAllPaths); a call
// with any unverifiable site is left out entirely, never guessed at.
func (b *builder) callerSitesFor(bindingObj types.Object) []callerSite {
	verdicts := b.callerVerdicts[bindingObj]
	if len(verdicts) == 0 {
		return nil
	}
	by := map[*ast.CallExpr]*callerSite{}
	bad := map[*ast.CallExpr]bool{}
	var order []*ast.CallExpr
	for key, v := range verdicts {
		if v.unverified {
			bad[key.call] = true
			continue
		}
		cs := by[key.call]
		if cs == nil {
			cs = &callerSite{call: key.call, callerName: v.callerName, constructor: v.constructor, kind: v.kind}
			by[key.call] = cs
			order = append(order, key.call)
		}
		if v.consumed {
			cs.consumed = true
			if v.onAllPaths {
				cs.onAllPaths = true
			}
		}
	}
	var out []callerSite
	for _, call := range order {
		if bad[call] {
			continue
		}
		out = append(out, *by[call])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].call.Pos() < out[j].call.Pos() })
	return out
}

// pendingObligation is a constructor's returned-handle binding waiting
// for buildFunction to finish computing the constructor's own
// Called/Joined facts before deciding whether the handle is really owed
// to its callers.
type pendingObligation struct {
	cancel    *cancelState
	group     *groupState
	fieldName string
	sites     []callerSite
}

// callerFinding is a caller-attributed binding to append to the named
// function: the leak of one specific constructor call's handle, reported
// at that call.
type callerFinding struct {
	key        string
	callerName string
	cancel     *model.CancelBinding
	group      *model.JoinGroup
}

// resolveObligations turns the constructor's pending obligations into
// callerFindings. Nothing is owed if the constructor itself already
// discharges the binding (cancel called on every path, group joined on
// every path, or a group that never started any work): the returned
// handle is then redundant with what the constructor did, and a caller
// that ignores it leaks nothing.
func (b *builder) resolveObligations() {
	for _, p := range b.pendingObligations {
		switch {
		case p.cancel != nil:
			bd := p.cancel.binding
			if bd.Called && (bd.CalledOnAllPaths == nil || *bd.CalledOnAllPaths) {
				continue
			}
			for _, cs := range p.sites {
				if cs.consumed && cs.onAllPaths {
					continue
				}
				span := b.span(cs.call)
				cb := model.CancelBinding{Factory: constructorName(cs.constructor), CancelName: p.fieldName, Span: span, Called: cs.consumed}
				if cs.consumed {
					no := false
					cb.CalledOnAllPaths = &no
					cb.Evidence = append(cb.Evidence, model.Evidence{Kind: "field-consumed", Message: fmt.Sprintf("%s returns a cancellation function in field %q; this caller calls it, but not on every one of its own paths", constructorName(cs.constructor), p.fieldName), Span: ptrSpan(span)})
				} else {
					cb.Evidence = append(cb.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("%s returns a cancellation function in field %q; this caller never calls it", constructorName(cs.constructor), p.fieldName), Span: ptrSpan(span)})
				}
				b.callerFindings = append(b.callerFindings, callerFinding{key: fmt.Sprintf("cancel|%s|%d|%s", cs.callerName, span.StartOffset, p.fieldName), callerName: cs.callerName, cancel: &cb})
			}
		case p.group != nil:
			g := p.group.group
			if g.Starts == 0 || (g.Joined && (g.JoinedOnAllPaths == nil || *g.JoinedOnAllPaths)) {
				continue
			}
			for _, cs := range p.sites {
				if cs.consumed && cs.onAllPaths {
					continue
				}
				span := b.span(cs.call)
				jg := model.JoinGroup{Kind: g.Kind, Name: p.fieldName, Span: span, Starts: g.Starts, Joined: cs.consumed}
				// The worker starts, and any Add/Done imbalance, live in the
				// constructor: keep pointing at them, since the message's
				// start count and mismatch note are about that code. The
				// constructor's own binding is settled as transferred, so
				// without this the mismatch would no longer be reported
				// anywhere when a caller drops the handle.
				jg.CountMismatch = g.CountMismatch
				for _, ev := range g.Evidence {
					if ev.Kind == "worker-start" || ev.Kind == "count-mismatch" {
						jg.Evidence = append(jg.Evidence, ev)
					}
				}
				if cs.consumed {
					no := false
					jg.JoinedOnAllPaths = &no
					jg.Evidence = append(jg.Evidence, model.Evidence{Kind: "field-consumed", Message: fmt.Sprintf("%s returns a %s in field %q; this caller joins it, but not on every one of its own paths", constructorName(cs.constructor), g.Kind, p.fieldName), Span: ptrSpan(span)})
				} else {
					jg.Evidence = append(jg.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("%s returns a %s in field %q; this caller never joins it", constructorName(cs.constructor), g.Kind, p.fieldName), Span: ptrSpan(span)})
				}
				b.callerFindings = append(b.callerFindings, callerFinding{key: fmt.Sprintf("group|%s|%d|%s", cs.callerName, span.StartOffset, p.fieldName), callerName: cs.callerName, group: &jg})
			}
		}
	}
	b.pendingObligations = nil
}

func constructorName(fn *types.Func) string {
	if fn == nil {
		return "constructor"
	}
	return fn.FullName()
}

// attachCallerFindings appends every callerFinding to the function it
// belongs to, once all functions have been built (a caller may be built
// before or after its constructor, so this cannot happen earlier).
// Duplicate findings, from a constructor with several return statements
// registering the same obligation, are dropped by key.
func (b *builder) attachCallerFindings(program *model.Program) {
	if len(b.callerFindings) == 0 {
		return
	}
	index := map[string]int{}
	for i, fn := range program.Functions {
		index[fn.Name] = i
	}
	seen := map[string]bool{}
	touched := map[int]bool{}
	for _, f := range b.callerFindings {
		if seen[f.key] {
			continue
		}
		seen[f.key] = true
		i, ok := index[f.callerName]
		if !ok {
			continue
		}
		fn := &program.Functions[i]
		if f.cancel != nil {
			fn.Cancels = append(fn.Cancels, *f.cancel)
		}
		if f.group != nil {
			fn.Groups = append(fn.Groups, *f.group)
		}
		touched[i] = true
	}
	for i := range touched {
		fn := &program.Functions[i]
		sort.SliceStable(fn.Cancels, func(a, c int) bool { return fn.Cancels[a].Span.StartOffset < fn.Cancels[c].Span.StartOffset })
		sort.SliceStable(fn.Groups, func(a, c int) bool { return fn.Groups[a].Span.StartOffset < fn.Groups[c].Span.StartOffset })
	}
	b.callerFindings = nil
}

// appendReturnFieldSite adds newSite to b.returnFieldInfo[bindingObj] if
// no existing entry for the same (fn, result index, field) is already
// there, and reports whether it actually added one -- what drives
// computeConstructorCallerConsumption's own fixed-point worklist (see its
// own doc comment): re-discovering the same site on a later sweep is not
// new information, and must not be reported as such, or the sweep would
// never converge. The identity includes the result index and field name
// because one function can return the same binding through more than one
// result or field, and each is a separate place a caller may consume it
// (audit finding F2's review of this function).
func (b *builder) appendReturnFieldSite(bindingObj types.Object, newSite returnFieldSite) bool {
	for _, existing := range b.returnFieldInfo[bindingObj] {
		if existing.fn == newSite.fn && existing.resultIndex == newSite.resultIndex && existing.fieldName == newSite.fieldName {
			return false
		}
	}
	b.returnFieldInfo[bindingObj] = append(b.returnFieldInfo[bindingObj], newSite)
	if newSite.fn != nil {
		b.returnFieldsByFunc[newSite.fn] = append(b.returnFieldsByFunc[newSite.fn], returnFieldBindingSite{bindingObj: bindingObj, site: newSite})
	}
	return true
}

// computeFieldOwnership is the first of two dedicated pre-passes (see
// also computeConstructorCallerConsumption) behind the "constructor-
// returned objects" half of field/constructor ownership tracking
// (docs/roadmap.md item 3): before any function's real diagnostics are
// built, every function is scanned once for the narrow shape this
// capability recognizes -- a cancel/group binding declared in this
// function, stored into a named field of a struct composite literal, and
// returned (either inline in the same return statement, or via a local
// variable that is itself later returned unconsumed) -- populating
// b.returnFieldInfo so computeConstructorCallerConsumption knows which
// functions are "constructors" to check callers of, and buildFunction's
// own later call to the same body-walking machinery
// (observeFunctionBody -> resolveFieldCaptures) can look the answer up
// instead of guessing. This mirrors computeParameterConsumption's own
// reasons for running as an isolated pre-pass rather than being folded
// into buildFunction's main loop: a caller earlier in file order than its
// callee must still see the callee's own returned-field shape. The
// resulting scratch cancels/groups states are discarded, same as
// computeParameterConsumption's own scratch model.Function: this call
// exists only for its side effect on b.returnFieldInfo.

// recordReturnObligations captures the final state of locally-created
// obligations after computeOrdering has established path-sensitive cleanup/join
// facts. Export happens only after every named function has been built, so a
// pass-through wrapper can use the same final state regardless of declaration
// order.
func (b *builder) recordReturnObligations(cancels []*cancelState, groups []*groupState) {
	for _, c := range cancels {
		if c == nil || c.cancelObj == nil {
			continue
		}
		allPaths := c.binding.CalledOnAllPaths == nil || *c.binding.CalledOnAllPaths
		b.returnObligations[c.cancelObj] = returnObligation{
			requiresCallerDischarge: !(c.binding.Called && allPaths),
		}
	}
	for _, g := range groups {
		if g == nil || g.obj == nil {
			continue
		}
		allPaths := g.group.JoinedOnAllPaths == nil || *g.group.JoinedOnAllPaths
		b.returnObligations[g.obj] = returnObligation{
			requiresCallerDischarge: g.group.Starts > 0 && !(g.group.Joined && allPaths),
			groupStarts:             g.group.Starts,
			groupCountMismatch:      g.group.CountMismatch,
		}
	}
}

// exportedReturnFieldSites returns this function's recognized constructor
// fields in the object-free form carried by standalone summaries and
// go/analysis facts. Each distinct underlying binding gets an ObligationID;
// aliases of that binding share the ID. The final caller-discharge state is
// taken either from a locally-created binding's completed analysis or, for a
// local pass-through wrapper, from the imported site it forwards.
func (b *builder) exportedReturnFieldSites(fnObj *types.Func) []model.ReturnFieldSite {
	if fnObj == nil {
		return nil
	}
	indexed := b.returnFieldsByFunc[fnObj]
	if len(indexed) == 0 {
		return nil
	}
	ids := map[types.Object]int{}
	nextID := 1
	out := make([]model.ReturnFieldSite, 0, len(indexed))
	for _, entry := range indexed {
		site := entry.site
		if site.kind == "" {
			continue
		}
		ob, ok := b.returnObligations[entry.bindingObj]
		if !ok && site.obligationKnown {
			ob = returnObligation{
				requiresCallerDischarge: site.requiresCallerDischarge,
				groupStarts:             site.groupStarts,
				groupCountMismatch:      site.groupCountMismatch,
			}
			ok = true
		}
		if !ok {
			// A fact without final obligation state would recreate the old
			// cross-package ambiguity. Keep the local analysis, but do not
			// export a caller-discharge claim we cannot justify.
			continue
		}
		id := ids[entry.bindingObj]
		if id == 0 {
			id = nextID
			nextID++
			ids[entry.bindingObj] = id
		}
		out = append(out, model.ReturnFieldSite{
			ResultIndex:             site.resultIndex,
			FieldName:               site.fieldName,
			Kind:                    site.kind,
			ObligationID:            id,
			RequiresCallerDischarge: ob.requiresCallerDischarge,
			GroupStarts:             ob.groupStarts,
			GroupCountMismatch:      ob.groupCountMismatch,
		})
	}
	return out
}

// importedReturnFieldSite converts one object-free imported site into the
// frontend's internal representation and returns a stable synthetic binding
// object for its obligation. ObligationID is the primary identity; the
// result/field tuple is a defensive fallback for malformed/legacy in-memory
// summaries (versioned go/analysis facts never mix schemas).
func (b *builder) importedReturnFieldSite(callee *types.Func, fs model.ReturnFieldSite, siteFn *types.Func) (types.Object, returnFieldSite) {
	key := importedReturnKey{fn: callee, obligationID: fs.ObligationID}
	if fs.ObligationID == 0 {
		key.resultIndex = fs.ResultIndex
		key.fieldName = fs.FieldName
		key.kind = fs.Kind
	}
	obj := b.importedReturnBindings[key]
	if obj == nil {
		name := fmt.Sprintf("$lifeline_return_%d_%d", fs.ObligationID, fs.ResultIndex)
		var pkg *types.Package
		if callee != nil {
			pkg = callee.Pkg()
		}
		obj = types.NewVar(token.NoPos, pkg, name, types.Typ[types.Invalid])
		b.importedReturnBindings[key] = obj
	}
	site := returnFieldSite{
		fieldName:               fs.FieldName,
		resultIndex:             fs.ResultIndex,
		fn:                      siteFn,
		kind:                    fs.Kind,
		obligationKnown:         true,
		requiresCallerDischarge: fs.RequiresCallerDischarge,
		groupStarts:             fs.GroupStarts,
		groupCountMismatch:      fs.GroupCountMismatch,
	}
	if _, exists := b.importedObligations[obj]; !exists {
		b.importedObligations[obj] = site
	}
	return obj, site
}

func (b *builder) computeFieldOwnership(source funcSource) {
	fd := source.decl
	if fd.Body == nil {
		return
	}
	contexts := map[types.Object]string{}
	cancels, groups := b.collectBindings(fd, contexts)
	if len(cancels) == 0 && len(groups) == 0 {
		return
	}
	captures, _ := b.collectFieldCaptures(fd.Body, cancels, groups)
	b.resolveFieldCaptures(source.obj, fd.Body, captures)
}

// computeConstructorConsumptionFixedPoint solves constructor pass-through
// propagation without rescanning every selected function after each newly
// discovered wrapper. Every function is checked once initially. When checking
// source i discovers that source.obj itself forwards a constructor-owned
// field, only selected callers of source.obj can learn anything new, so only
// those callers are re-enqueued. This is the constructor analogue of
// computeParameterEffectFixedPoint and removes the whole-package sweep called
// out in audit finding F11.
func (b *builder) computeConstructorConsumptionFixedPoint(sources []funcSource) error {
	if len(sources) == 0 || (len(b.returnFieldInfo) == 0 && b.in.LookupReturnFieldSites == nil) {
		return nil
	}

	indexByFunc := make(map[*types.Func]int, len(sources))
	for i, source := range sources {
		if source.obj != nil {
			indexByFunc[source.obj] = i
		}
	}

	// reverse[callee] lists selected callers containing a direct call to that
	// callee. computeConstructorCallerConsumption resolves exactly these
	// calledObject forms, so this dependency index matches its semantics.
	reverse := make([][]int, len(sources))
	for callerIndex, source := range sources {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		if source.decl == nil || source.decl.Body == nil {
			continue
		}
		seen := map[int]struct{}{}
		funcDepth := 0
		var nodeIsFuncLit []bool
		b.inspect(source.decl.Body, func(n ast.Node) bool {
			if n == nil {
				last := len(nodeIsFuncLit) - 1
				if last >= 0 {
					if nodeIsFuncLit[last] {
						funcDepth--
					}
					nodeIsFuncLit = nodeIsFuncLit[:last]
				}
				return true
			}
			_, isFuncLit := n.(*ast.FuncLit)
			nodeIsFuncLit = append(nodeIsFuncLit, isFuncLit)
			if isFuncLit {
				funcDepth++
			}
			if funcDepth > 0 {
				return true
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, ok := calledObject(call.Fun, b.in.Info).(*types.Func)
			if !ok {
				return true
			}
			calleeIndex, ok := indexByFunc[callee]
			if !ok {
				return true
			}
			if _, duplicate := seen[calleeIndex]; duplicate {
				return true
			}
			seen[calleeIndex] = struct{}{}
			reverse[calleeIndex] = append(reverse[calleeIndex], callerIndex)
			return true
		})
		if b.err != nil {
			return b.err
		}
	}

	queue := make([]int, len(sources))
	queued := make([]bool, len(sources))
	for i := range sources {
		queue[i] = i
		queued[i] = true
	}
	for head := 0; head < len(queue); head++ {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		i := queue[head]
		queued[i] = false
		if b.stats != nil {
			b.stats.ConstructorEvaluations++
		}
		if !b.computeConstructorCallerConsumption(sources[i]) {
			if b.err != nil {
				return b.err
			}
			continue
		}
		if b.err != nil {
			return b.err
		}
		for _, caller := range reverse[i] {
			if queued[caller] {
				continue
			}
			queued[caller] = true
			queue = append(queue, caller)
		}
	}
	return nil
}

// computeConstructorCallerConsumption is the second of the two
// constructor-return pre-passes: for every function (as a potential
// direct caller), find call sites to a function already known (from
// computeFieldOwnership's b.returnFieldInfo) to return a cancel/group
// binding via a struct field, whose result at the matching position is
// captured by a single named local variable in the caller -- then reuse
// the exact same field-capture consumption search resolveFieldCaptures
// already runs for the "stored struct" pattern (walkFieldCaptureUses),
// this time against the caller's own body, to determine whether that
// specific field is read back and consumed there.
//
// Two call shapes are recognized: `h, ctx := New(parent)` (an
// assignment, checked by walkFieldCaptureUses against the rest of the
// caller's body the same way any "stored struct" binding is), and a
// bare `return New(parent)` (a direct pass-through with no intermediate
// variable at all, so there is nothing for this function's own body to
// consume -- fd itself is unconditionally just as valid a further
// "constructor" for the same binding as New was, at the same result
// position, since a bare pass-through forwards every position
// unchanged).
//
// Unlike its own original one-hop version, this is now part of a fixed
// point solved by computeConstructorConsumptionFixedPoint's reverse-call
// worklist: when a caller itself just returns the value onward again
// (either shape above) -- previously a dead end, out of scope -- it is
// registered as an additional, equally valid site for the same binding
// (appendReturnFieldSite), and only callers of that newly recognized
// wrapper are re-enqueued. A chain therefore resolves to any number of
// hops regardless of declaration order without repeated package-wide
// sweeps. reportChanged is true iff this call registered at least one
// new site, which is what triggers those dependent callers. A call this check cannot resolve at all (an interface
// method, or a different package with no fact available) records
// nothing; a call whose handle is used somewhere this check does not
// follow is recorded as unverified in b.callerVerdicts. Neither yields a
// finding, and neither affects any other call site's own verdict; a
// constructor with no verified caller at all gets the conservative
// assume-transferred default from recordReturnedField, never a leak.
func (b *builder) computeConstructorCallerConsumption(source funcSource) (reportChanged bool) {
	if len(b.returnFieldInfo) == 0 && b.in.LookupReturnFieldSites == nil {
		return false
	}
	fd := source.decl
	if fd.Body == nil {
		return false
	}
	// The "on all paths" question for a consuming call site is about this
	// caller's own control flow, never the constructor's. Reuse the one
	// purely structural CFG cached for this body: parameter effects, final
	// ordering, and constructor verification all ask compatible reachability
	// questions over the same graph (audit finding F11).
	name := fd.Name.Name
	if source.obj != nil {
		name = source.obj.FullName()
	}
	callerCFG, callerCallSites, err := b.structuralCFG(name, fd.Body)
	if err != nil {
		b.err = err
		return false
	}
	funcDepth := 0
	var nodeIsFuncLit []bool
	b.inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			last := len(nodeIsFuncLit) - 1
			if last >= 0 {
				if nodeIsFuncLit[last] {
					funcDepth--
				}
				nodeIsFuncLit = nodeIsFuncLit[:last]
			}
			return true
		}
		_, isFuncLit := n.(*ast.FuncLit)
		nodeIsFuncLit = append(nodeIsFuncLit, isFuncLit)
		if isFuncLit {
			funcDepth++
		}
		if funcDepth > 0 {
			return true
		}
		// Bare pass-through: `return New(parent)`, forwarding a known
		// constructor's entire result with no intermediate variable at
		// all -- source.obj is unconditionally just as valid a further
		// site for each of New's own bindings, at the same result
		// position, no walkFieldCaptureUses call needed since there is
		// nothing here for source.obj's own body to have consumed.
		if rs, ok := n.(*ast.ReturnStmt); ok && len(rs.Results) == 1 && source.obj != nil {
			if call, ok := rs.Results[0].(*ast.CallExpr); ok {
				if calleeObj, ok := calledObject(call.Fun, b.in.Info).(*types.Func); ok {
					for _, entry := range b.returnFieldsByFunc[calleeObj] {
						site := entry.site
						nextSite := site
						nextSite.fn = source.obj
						if b.appendReturnFieldSite(entry.bindingObj, nextSite) {
							reportChanged = true
						}
					}
					if b.funcs[calleeObj] == nil && b.in.LookupReturnFieldSites != nil {
						if factSites, ok := b.in.LookupReturnFieldSites(calleeObj); ok {
							for _, fs := range factSites {
								bindingObj, importedSite := b.importedReturnFieldSite(calleeObj, fs, source.obj)
								if b.appendReturnFieldSite(bindingObj, importedSite) {
									reportChanged = true
								}
							}
						}
					}
				}
			}
			return true
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 {
			return true
		}
		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		calleeObj, ok := calledObject(call.Fun, b.in.Info).(*types.Func)
		if !ok {
			return true
		}
		indexedSites := b.returnFieldsByFunc[calleeObj]
		matchedLocally := len(indexedSites) != 0
		for _, entry := range indexedSites {
			bindingObj, site := entry.bindingObj, entry.site
			if site.resultIndex >= len(as.Lhs) {
				continue
			}
			lhs, ok := as.Lhs[site.resultIndex].(*ast.Ident)
			if !ok || lhs.Name == "_" {
				continue
			}
			varObj := b.in.Info.ObjectOf(lhs)
			if varObj == nil {
				continue
			}
			kind := site.kind
			if kind == "" {
				// A site predating this field's introduction, or one
				// whose kind was never resolvable, is not something to
				// re-derive from bindingObj.Type() here: bindingObj is
				// only a real cancel/group-typed variable for a site
				// computeFieldOwnership registered directly, never for
				// one this fixed point chained through a cross-package
				// substitute (see returnFieldSite.kind's own doc
				// comment) -- skip rather than guess.
				continue
			}
			if b.verifyConstructorCallerField(fd.Body, bindingObj, kind, varObj, site, source.obj, callerCFG, callerCallSites, call, name) {
				reportChanged = true
			}
		}
		// calleeObj has no same-package returnFieldInfo entry -- either
		// because it isn't a recognized constructor at all, or because
		// its own body lives outside this package. Only the latter is
		// worth a fact lookup; see LookupReturnFieldSites' own doc
		// comment for what this can and can't achieve for that case.
		if !matchedLocally && b.funcs[calleeObj] == nil && b.in.LookupReturnFieldSites != nil {
			if sites, ok := b.in.LookupReturnFieldSites(calleeObj); ok {
				for _, fs := range sites {
					if fs.ResultIndex >= len(as.Lhs) {
						continue
					}
					lhs, ok := as.Lhs[fs.ResultIndex].(*ast.Ident)
					if !ok || lhs.Name == "_" {
						continue
					}
					varObj := b.in.Info.ObjectOf(lhs)
					if varObj == nil {
						continue
					}
					bindingObj, importedSite := b.importedReturnFieldSite(calleeObj, fs, calleeObj)
					if b.verifyConstructorCallerField(fd.Body, bindingObj, fs.Kind, varObj, importedSite, source.obj, callerCFG, callerCallSites, call, name) {
						reportChanged = true
					}
				}
			}
		}
		return true
	})
	return reportChanged
}

// verifyConstructorCallerField checks one specific call site's captured
// result variable (varObj, expected to hold site.fieldName's binding)
// against the calling function's own body, via the same
// walkFieldCaptureUses machinery a locally-declared "stored struct"
// capture is resolved with. kind ("cancel", "waitgroup", or "errgroup")
// tells cancel and group bindings apart -- for a same-package
// constructor this is derived from bindingObj's own static type (see
// this function's caller in computeConstructorCallerConsumption), and
// for a cross-package one it comes directly from the imported fact
// (Input.LookupReturnFieldSites), which is exactly why this takes a
// plain kind string rather than deriving it here: a cross-package
// binding has no real types.Object in this build to derive it from.
// bindingObj itself remains an opaque identity used only as this
// function's own map key (see setCallerVerdict) and as the
// synthetic cancelState/groupState's own field -- neither
// classifyFieldCaptureUse nor walkFieldCaptureUses ever reads its
// identity for anything beyond that, only fc.cancel/fc.group's presence
// and fc.fieldName.
//
// callerFn is the function whose body callerBody is -- needed only for
// the passedOnward case below, to register callerFn itself as a further
// site for bindingObj when this caller turns out to be a pass-through
// wrapper (via an intermediate variable) rather than a consumer. call is
// the constructor call expression being verified and callerName the
// function containing it: together they key this call site's own
// verdict (setCallerVerdict), which is never merged with another call
// site's.
// reportChanged is true iff that registration actually added something
// new, which is what drives computeConstructorCallerConsumption's own
// fixed-point worklist.
func (b *builder) verifyConstructorCallerField(callerBody *ast.BlockStmt, bindingObj types.Object, kind string, varObj types.Object, site returnFieldSite, callerFn *types.Func, callerCFG *model.CFG, callerCallSites map[*ast.CallExpr]flowgraph.CallSite, call *ast.CallExpr, callerName string) (reportChanged bool) {
	key := callerSiteKey{call: call, resultIndex: site.resultIndex, fieldName: site.fieldName}
	fc := &fieldCapture{varObj: varObj, fieldName: site.fieldName, returnIndex: -1}
	switch kind {
	case "cancel":
		fc.cancel = &cancelState{cancelObj: bindingObj}
	case "waitgroup", "errgroup":
		fc.group = &groupState{obj: bindingObj}
	default:
		return false
	}
	consumed := map[*fieldCapture]bool{}
	returnedAt := map[types.Object]int{}
	otherUse := map[types.Object]bool{}
	byVar := map[types.Object][]*fieldCapture{varObj: {fc}}
	aliasOf := map[types.Object]types.Object{}
	collectFieldAliases(callerBody, b.in.Info, map[types.Object]bool{varObj: true}, aliasOf)
	b.walkFieldCaptureUses(callerBody, byVar, aliasOf, consumed, returnedAt, otherUse)
	idx, passedOnward := returnedAt[varObj]
	switch {
	case consumed[fc]:
		// onAllPaths asks whether every path through *this caller's* own
		// body (callerCFG, freshly built for exactly this question --
		// never the constructor's own body, which has no view of what its
		// caller does) passes through at least one of the call sites that
		// credited this consumption -- the same ReachableAvoiding
		// primitive computeOrdering uses for a same-function "stored
		// struct" capture, applied here across a function boundary. A
		// call site with no CFG-block entry (callerCFG == nil, or the
		// crediting node isn't one callerCallSites recognizes) is treated
		// as the safe default, matching CalledOnAllPaths'/
		// JoinedOnAllPaths' own nil-means-"not established" convention:
		// never a new false positive from an inability to check.
		onAllPaths := true
		if callerCFG != nil {
			var callNodes []*ast.CallExpr
			switch {
			case fc.cancel != nil:
				callNodes = fc.cancel.callSites
			case fc.group != nil:
				callNodes = fc.group.waitCallSites
			}
			// From the constructor call, not the caller's entry: a path
			// that never made the call never received a handle to
			// consume (audit finding F3).
			plain, deferred := splitDeferred(callNodes, deferredCallSet(callerBody), callerCallSites)
			if len(plain)+len(deferred) > 0 {
				// An error-returning constructor (`h, err := New(...)`) is
				// checked with the error branch ruled out: on it the
				// constructor is assumed to have handed back nothing to
				// consume.
				skip := b.errorBranchSkipper(callerBody, b.errorLHSObject(assignLHSOfCall(callerBody, call)), call)
				if bypassed, known := liveExitReachable(callerCFG, callSitesOf([]*ast.CallExpr{call}, callerCallSites), plain, deferred, skip); known {
					onAllPaths = !bypassed
				}
			}
		}
		b.setCallerVerdict(bindingObj, key, callerVerdict{callerName: callerName, constructor: site.fn, kind: kind, consumed: true, onAllPaths: onAllPaths})
	case otherUse[varObj]:
		// Can't verify at this call site either way (e.g. the caller
		// passes the handle on somewhere this check does not follow) --
		// this call site yields no finding, and says nothing about any
		// other call site.
		b.setCallerVerdict(bindingObj, key, callerVerdict{callerName: callerName, constructor: site.fn, kind: kind, unverified: true})
	case passedOnward:
		b.setCallerVerdict(bindingObj, key, callerVerdict{callerName: callerName, constructor: site.fn, kind: kind, unverified: true})
		// The caller itself just returns the handle onward: not a
		// verdict on bindingObj at all (whoever eventually calls *this*
		// function decides that), but callerFn is now just as valid a
		// "constructor" for bindingObj as the original site was, at
		// callerFn's own result position idx -- see this function's own
		// doc comment and computeConstructorCallerConsumption's.
		if callerFn != nil {
			nextSite := site
			nextSite.resultIndex = idx
			nextSite.fn = callerFn
			reportChanged = b.appendReturnFieldSite(bindingObj, nextSite)
		}
	default:
		b.setCallerVerdict(bindingObj, key, callerVerdict{callerName: callerName, constructor: site.fn, kind: kind})
	}
	return reportChanged
}

// resolveImportedObligations turns imported returned-handle summaries into
// caller-attributed findings after the constructor fixed point has finished.
// Waiting matters when one obligation is exposed through several alias fields:
// callerSitesFor folds all field verdicts for the same ObligationID first.
func (b *builder) resolveImportedObligations() {
	for bindingObj, site := range b.importedObligations {
		if !site.obligationKnown || !site.requiresCallerDischarge {
			continue
		}
		for _, cs := range b.callerSitesFor(bindingObj) {
			if cs.consumed && cs.onAllPaths {
				continue
			}
			span := b.span(cs.call)
			dedup := fmt.Sprintf("imported|%s|%d|%d|%s|%s", cs.callerName, span.StartOffset, site.resultIndex, site.fieldName, site.kind)
			switch site.kind {
			case "cancel":
				cb := model.CancelBinding{Factory: constructorName(cs.constructor), CancelName: site.fieldName, Span: span, Called: cs.consumed}
				if cs.consumed {
					no := false
					cb.CalledOnAllPaths = &no
					cb.Evidence = append(cb.Evidence, model.Evidence{Kind: "field-consumed", Message: fmt.Sprintf("%s returns a cancellation function in field %q; this caller calls it, but not on every one of its own paths", constructorName(cs.constructor), site.fieldName), Span: ptrSpan(span)})
				} else {
					cb.Evidence = append(cb.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("%s returns a cancellation function in field %q; this caller never calls it", constructorName(cs.constructor), site.fieldName), Span: ptrSpan(span)})
				}
				b.callerFindings = append(b.callerFindings, callerFinding{key: dedup, callerName: cs.callerName, cancel: &cb})
			case "waitgroup", "errgroup":
				if site.groupStarts == 0 {
					continue
				}
				jg := model.JoinGroup{Kind: site.kind, Name: site.fieldName, Span: span, Starts: site.groupStarts, Joined: cs.consumed, CountMismatch: site.groupCountMismatch}
				if cs.consumed {
					no := false
					jg.JoinedOnAllPaths = &no
					jg.Evidence = append(jg.Evidence, model.Evidence{Kind: "field-consumed", Message: fmt.Sprintf("%s returns a %s in field %q; this caller joins it, but not on every one of its own paths", constructorName(cs.constructor), site.kind, site.fieldName), Span: ptrSpan(span)})
				} else {
					jg.Evidence = append(jg.Evidence, model.Evidence{Kind: "field-not-consumed", Message: fmt.Sprintf("%s returns a %s in field %q; this caller never joins it", constructorName(cs.constructor), site.kind, site.fieldName), Span: ptrSpan(span)})
				}
				b.callerFindings = append(b.callerFindings, callerFinding{key: dedup, callerName: cs.callerName, group: &jg})
			}
		}
	}
}

// setCallerVerdict records one call site's own verdict for bindingObj,
// replacing any earlier verdict for the same call site (the fixed-point
// sweep re-verifies every site each time round, always reaching the same
// answer for the same caller body). Verdicts for different call sites
// are independent by construction: this is a map keyed by call
// expression, with no merge across sites, so a caller that consumes its
// handle can never clear another caller's leak (audit finding F2). How
// the per-site verdicts become findings is recordReturnedField's and
// resolveObligations' business.
func (b *builder) setCallerVerdict(obj types.Object, key callerSiteKey, v callerVerdict) {
	if b.callerVerdicts[obj] == nil {
		b.callerVerdicts[obj] = map[callerSiteKey]callerVerdict{}
	}
	b.callerVerdicts[obj][key] = v
}

func (b *builder) markChildUses(call *ast.CallExpr, target *ast.FuncLit, cancels []*cancelState) {
	if len(cancels) == 0 {
		return
	}
	used := objectsUsed(call, b.in.Info, false)
	if target != nil && target != ast.Unparen(call.Fun) {
		for obj := range objectsUsed(target, b.in.Info, false) {
			used[obj] = struct{}{}
		}
	}
	for _, c := range cancels {
		if c.ctxObj != nil && hasObject(used, c.ctxObj) {
			c.binding.UsedByChild = true
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "child-use", Message: "derived context is used by a child goroutine", Span: ptrSpan(b.span(call))})
		}
	}
}

// groupBalance is the literal, provable Add/Done tally
// walkGroupBalance/walkGroupBalanceStmts produces for one sync.WaitGroup,
// for exactly the statements it was computed over -- either a whole
// function body, or (see foldConditionalArms) one isolated, mutually
// exclusive arm of a conditional. See computeGroupBalances.
type groupBalance struct {
	addTotal, doneTotal int
	// spawned counts specifically how many `go` statements were
	// recognized as a legitimate worker-start for this group
	// (noteSpawnedDoneInto), independent of doneTotal: a spawned worker
	// that itself calls Done() still contributes to both, but only
	// spawned distinguishes "asynchronous work was started here" from a
	// synchronous, inline Add()/Done() pair that never needed a Wait()
	// at all -- see computeGroupRoundBalances, the one consumer that
	// cares about this distinction specifically for a function's
	// trailing segment (the one after its last Wait(), which by
	// definition has no Wait() of its own to close it out).
	spawned    int
	fullyKnown bool
}

// loopScope accumulates same-idiom Add(1)/spawned-Done counts found
// directly within one loop's own body (a nested loop gets its own separate
// scope, closed and reconciled independently before its results, if any,
// propagate up as ordinary otherActivity), so they can be compared once
// that loop's body has been fully walked. See closeLoopScopeInto.
type loopScope struct {
	addOnes      int
	spawnedDones int
	// otherActivity is set by anything found inside this loop that doesn't
	// fit the narrow "some number of Add(1) calls matched by the same
	// number of go-statements whose spawned body calls Done()" idiom: a
	// non-literal or non-1 Add amount, a bare Done() call with no
	// associated spawn, a conditional arm inside the loop that doesn't
	// itself net to zero (see foldConditionalArms), or (via
	// closeLoopScopeInto) a raw addOnes/spawnedDones count that doesn't
	// match.
	otherActivity bool
}

// groupBalanceIndex is a per-function index of the WaitGroup objects that
// occur beneath each statement, plus the locations of bare top-level Wait
// calls. Building it once lets the per-group accounting passes skip
// unrelated subtrees instead of rescanning the whole function once for
// every tracked group (audit finding F11).
type groupBalanceIndex struct {
	relevant      map[ast.Stmt]map[types.Object]struct{}
	topLevel      []ast.Stmt
	waitPositions map[types.Object][]int
}

func buildGroupBalanceIndex(body *ast.BlockStmt, groups []*groupState, info *types.Info) *groupBalanceIndex {
	idx := &groupBalanceIndex{
		relevant:      map[ast.Stmt]map[types.Object]struct{}{},
		waitPositions: map[types.Object][]int{},
	}
	if body == nil || info == nil {
		return idx
	}
	targets := map[types.Object]struct{}{}
	for _, g := range groups {
		if g != nil && g.group.Kind == "waitgroup" && g.obj != nil {
			targets[g.obj] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return idx
	}

	// One AST traversal records which tracked group objects occur below
	// each enclosing statement. This is only a skip index: extra marks are
	// harmless, while a missing mark could skip a real event. Therefore we
	// deliberately include identifiers inside nested literals as well; the
	// semantic walker below still decides which such uses actually count.
	var stack []ast.Node
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return true
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := info.Uses[id]
		if obj == nil {
			obj = info.Defs[id]
		}
		if _, ok := targets[obj]; !ok {
			return true
		}
		for _, ancestor := range stack {
			stmt, ok := ancestor.(ast.Stmt)
			if !ok {
				continue
			}
			set := idx.relevant[stmt]
			if set == nil {
				set = map[types.Object]struct{}{}
				idx.relevant[stmt] = set
			}
			set[obj] = struct{}{}
		}
		return true
	})

	idx.topLevel = flattenTopLevelStmts(body.List)
	for pos, stmt := range idx.topLevel {
		exprStmt, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := exprStmt.X.(*ast.CallExpr)
		if !ok || selectorMethod(call.Fun) != "Wait" {
			continue
		}
		obj := selectorReceiverObject(call.Fun, info)
		if _, ok := targets[obj]; ok {
			idx.waitPositions[obj] = append(idx.waitPositions[obj], pos)
		}
	}
	return idx
}

func (i *groupBalanceIndex) has(stmt ast.Stmt, obj types.Object) bool {
	if i == nil || stmt == nil || obj == nil {
		return false
	}
	_, ok := i.relevant[stmt][obj]
	return ok
}

// computeGroupBalances fills in CountMismatch for every local WaitGroup in
// groups (Phase 6, "count intervals" and "common Add/Done relationships",
// docs/cfg-migration-plan.md): a second, narrower pass over the same
// function body specifically for WaitGroup accounting, kept separate from
// observeCall's single-node-at-a-time traversal because it needs
// same-block/same-loop/same-branch sibling context that traversal doesn't
// carry. errgroup.Group is skipped entirely: its Add/Done-equivalent
// accounting is internal to the library, so there is nothing here for a
// caller to get wrong the same way.
//
// See walkGroupBalance, foldLoopBody, and foldConditionalArms for exactly
// what is and isn't recognized; CountMismatch is set only from a positive
// literal proof of imbalance, never from an inability to fully account for
// every call site.
func (b *builder) computeGroupBalances(groups []*groupState, body *ast.BlockStmt, info *types.Info, index *groupBalanceIndex) {
	for _, g := range groups {
		if g.group.Kind != "waitgroup" || g.obj == nil {
			continue
		}
		bal := b.walkGroupBalance(body, g.obj, info, index)
		if bal.fullyKnown && bal.addTotal > bal.doneTotal {
			g.group.CountMismatch = true
			g.group.Evidence = append(g.group.Evidence, model.Evidence{
				Kind:    "count-mismatch",
				Message: fmt.Sprintf("literal accounting shows %d more Add than Done; Wait may never return", bal.addTotal-bal.doneTotal),
			})
		}
	}
}

// computeGroupRoundBalances catches a specific bug computeGroupBalances'
// own single, whole-function tally cannot: reusing one WaitGroup for a
// second round of work with no matching second Wait(). That whole-
// function tally treats `wg.Add(1); go worker(&wg); wg.Wait(); wg.Add(1);
// go worker(&wg); return` (a genuine bug -- the second round is never
// waited on) as perfectly balanced, since it only ever sums Add and Done
// across the entire function; and Joined itself is satisfied by the
// first Wait() call found anywhere, so neither existing check reports
// anything.
//
// The fix: split the function's own top-level statement sequence into
// segments at each bare, top-level `wg.Wait()` call. buildGroupBalanceIndex
// records those boundaries once per function, and this pass evaluates each
// segment against the *specific* thing that could go
// wrong for it:
//
//   - The segment after this group's last Wait() call (the "trailing"
//     segment) has, by construction, no Wait() of its own following it.
//     If it contains a recognized worker-start (bal.spawned > 0) at all,
//     that round is never joined -- regardless of whether its own
//     Add/Done happen to balance (a spawned worker that does call Done()
//     is still a real bug here: the counter reaching zero eventually
//     doesn't help if nothing ever calls Wait() to observe it). This is
//     UnjoinedRound, a different failure from CountMismatch: the missing
//     synchronization point itself, not an imbalance in what's being
//     synchronized.
//   - Every other segment *is* followed by a Wait() call, and that
//     Wait() blocks based on the counter's cumulative value at the point
//     it's reached -- not that one segment's own isolated contribution --
//     so segments are accumulated in execution order and checked after
//     each one: if the running total is fullyKnown and its addTotal
//     exceeds its doneTotal at the point a Wait() is reached, that
//     specific Wait() call may block forever. This is CountMismatch,
//     the same field and meaning computeGroupBalances' own whole-function
//     check already uses, just caught at the earliest Wait() call it
//     actually affects rather than only at the end of the function.
//
// Deliberately bounded to the function's own top-level, straight-line
// sequence (flattenTopLevelStmts unwraps a bare nested block or labeled
// statement, since those are just syntactic scope and always run in
// order regardless; a loop or conditional's own body is left untouched,
// opaque, exactly like computeGroupBalances treats it) -- a Wait()
// reached only through a branch or only on some loop iterations does not
// unconditionally close a round the way a bare, top-level one does, and
// reasoning about that soundly would mean the interval/temporal analysis
// this stays narrow enough to avoid. A `defer wg.Wait()` is deliberately
// not treated as a boundary either (the index records only bare expression
// statements, not DeferStmt calls): it runs at function exit, not
// inline at that point, so it cannot close out an earlier round the way
// a plain, sequential call does.
func (b *builder) computeGroupRoundBalances(groups []*groupState, body *ast.BlockStmt, info *types.Info, index *groupBalanceIndex) {
	if body == nil || index == nil {
		return
	}
	for _, g := range groups {
		if g.group.Kind != "waitgroup" || g.obj == nil {
			continue
		}
		waits := index.waitPositions[g.obj]
		if len(waits) == 0 {
			continue // no top-level Wait() found for this group at all
		}
		running := groupBalance{fullyKnown: true}
		start := 0
		for i, waitPos := range waits {
			bal := b.walkGroupBalanceStmts(index.topLevel[start:waitPos], g.obj, info, index)
			running.addTotal += bal.addTotal
			running.doneTotal += bal.doneTotal
			if !bal.fullyKnown {
				running.fullyKnown = false
			}
			if running.fullyKnown && running.addTotal > running.doneTotal && !g.group.CountMismatch {
				g.group.CountMismatch = true
				g.group.Evidence = append(g.group.Evidence, model.Evidence{
					Kind:    "count-mismatch",
					Message: fmt.Sprintf("literal accounting shows %d more Add than Done by this group's Wait call %d; that call may never return", running.addTotal-running.doneTotal, i+1),
				})
			}
			start = waitPos + 1
		}

		// The statements after the last Wait form the trailing round. No
		// further Wait can join a worker started here.
		trailing := b.walkGroupBalanceStmts(index.topLevel[start:], g.obj, info, index)
		if trailing.spawned > 0 {
			g.group.UnjoinedRound = true
			g.group.Evidence = append(g.group.Evidence, model.Evidence{
				Kind:    "unjoined-round",
				Message: "a further round of work is started after this group's last Wait call, with no further Wait to join it",
			})
		}
	}
}

// flattenTopLevelStmts expands every bare, unconditionally-executed
// nested block (`{ ... }`, not an if/for/switch/etc.'s own body) and
// labeled statement into its own constituent statements, in the same
// order, so a Wait() call reached only through such wrapping is still
// recognized as the same kind of unconditional, top-level boundary a
// bare one at the function's own top level would be. A loop or
// conditional's own body is deliberately left untouched, opaque to this
// flattening: nothing inside either is guaranteed to run at all, let
// alone exactly once, the way a bare block's contents are.
func flattenTopLevelStmts(list []ast.Stmt) []ast.Stmt {
	var out []ast.Stmt
	for _, s := range list {
		switch x := s.(type) {
		case *ast.BlockStmt:
			out = append(out, flattenTopLevelStmts(x.List)...)
		case *ast.LabeledStmt:
			out = append(out, flattenTopLevelStmts([]ast.Stmt{x.Stmt})...)
		default:
			out = append(out, s)
		}
	}
	return out
}

// walkGroupBalance computes obj's own Add()/Done() accounting for the
// whole of body. See walkGroupBalanceStmt for exactly what is and isn't
// recognized in each statement.
func (b *builder) walkGroupBalance(body *ast.BlockStmt, obj types.Object, info *types.Info, index *groupBalanceIndex) groupBalance {
	if body == nil {
		return groupBalance{fullyKnown: true}
	}
	return b.walkGroupBalanceStmts(body.List, obj, info, index)
}

// walkGroupBalanceStmts computes a fresh, self-contained groupBalance for
// exactly the statements in list, executed unconditionally in the
// sequence given -- used both for a whole function body and, recursively,
// for one isolated arm of a conditional (see foldConditionalArms), which
// is what makes it safe to call on an arm without that arm's own
// accounting bleeding into a sibling arm's.
func (b *builder) walkGroupBalanceStmts(list []ast.Stmt, obj types.Object, info *types.Info, index *groupBalanceIndex) groupBalance {
	bal := groupBalance{fullyKnown: true}
	for _, s := range list {
		if index != nil && !index.has(s, obj) {
			continue
		}
		b.walkGroupBalanceStmt(s, obj, info, &bal, nil, index)
	}
	return bal
}

// walkGroupBalanceStmt processes one statement's contribution to obj's
// running Add/Done tally: either bal directly (the enclosing function
// body or conditional arm's own total), or, when scope is non-nil,
// that loop's own loopScope (see loopScope's own doc comment for why a
// loop-scoped site is tracked separately rather than added to bal
// directly -- its true per-run contribution depends on an iteration count
// this analysis does not track, unless it matches the recognized
// Add(1)-paired-with-a-spawned-Done idiom, which balances regardless of
// how many times the loop actually runs).
//
// A `go` statement counts as a spawned Done site the same way in either
// position: an inline closure that calls Done() on obj directly
// (bodyCallsMethodOn), or a call to a resolvable same-package function
// that receives obj as a direct argument and calls Done() on the
// corresponding parameter itself (calleeDoneParamMatches -- the
// named-function counterpart, for the equally common `wg.Add(1); go
// worker(&wg)` idiom).
//
// A conditional (if/switch/type-switch/select) is walked differently from
// either: each of its arms is a mutually exclusive alternative -- exactly
// one of them runs, never more than one -- so each gets its own fresh,
// isolated groupBalance (walkGroupBalanceStmts on just that arm's own
// statement list), and the combined result only folds into bal/scope when
// that's safe regardless of which arm actually runs (foldConditionalArms).
// This is what stops an Add() in one arm and an unrelated Done() in a
// sibling arm from ever being treated as balancing each other, the way a
// single shared running total would.
func (b *builder) walkGroupBalanceStmt(s ast.Stmt, obj types.Object, info *types.Info, bal *groupBalance, scope *loopScope, index *groupBalanceIndex) {
	if b.stats != nil {
		b.stats.GroupBalanceStatementVisits++
	}
	if call, ok := groupMethodCall(s, obj, info); ok {
		switch selectorMethod(call.Fun) {
		case "Add":
			amount, literal := literalNonNegativeInt(soleArg(call), info)
			noteAddInto(bal, scope, amount, literal)
		case "Done":
			noteDoneInto(bal, scope)
		}
		return
	}
	if goStmt, ok := s.(*ast.GoStmt); ok {
		if lit, ok := goStmt.Call.Fun.(*ast.FuncLit); ok {
			if bodyCallsMethodOn(lit.Body, obj, "Done", info) {
				noteSpawnedDoneInto(bal, scope)
			}
			return
		}
		// A worker that may call Done() is counted as one Done. The tally
		// this feeds is an upper bound on the Dones that can happen, which
		// is exactly what the only claim made from it needs: an
		// undercount ("Add(3) but at most two Dones") holds even if every
		// conditional Done fires, so it cannot be a false positive, while
		// an exact balance is never asserted (a worker that calls Done on
		// some paths only is not presented as a matched Done, audit
		// finding F6: see calleeDoneEffect's Must/May distinction).
		if b.calleeDoneEffect(goStmt.Call, obj).Has(model.EffectMay) {
			noteSpawnedDoneInto(bal, scope)
		}
		return
	}
	switch x := s.(type) {
	case *ast.BlockStmt:
		for _, sub := range x.List {
			b.walkGroupBalanceStmt(sub, obj, info, bal, scope, index)
		}
	case *ast.IfStmt:
		if value, known := flowgraph.ConstantBool(x.Cond, info); known {
			if value {
				b.walkGroupBalanceStmt(x.Body, obj, info, bal, scope, index)
			} else if x.Else != nil {
				b.walkGroupBalanceStmt(x.Else, obj, info, bal, scope, index)
			}
			return
		}
		arms := []groupBalance{b.walkGroupBalanceStmts(x.Body.List, obj, info, index)}
		if x.Else != nil {
			// x.Else is either another *ast.BlockStmt or (for an else-if
			// chain) a nested *ast.IfStmt; wrapping it as a one-statement
			// list and recursing through walkGroupBalanceStmt handles
			// both uniformly, including arbitrarily long else-if chains.
			arms = append(arms, b.walkGroupBalanceStmts([]ast.Stmt{x.Else}, obj, info, index))
		} else {
			arms = append(arms, groupBalance{fullyKnown: true}) // implicit empty else: "if" not taken
		}
		foldConditionalArms(bal, scope, arms)
	case *ast.ForStmt:
		if value, known := flowgraph.ConstantBool(x.Cond, info); known && !value {
			return
		}
		b.foldLoopBody(x.Body, obj, info, bal, index)
	case *ast.RangeStmt:
		b.foldLoopBody(x.Body, obj, info, bal, index)
	case *ast.SwitchStmt:
		foldConditionalArms(bal, scope, b.walkCaseClauses(x.Body.List, obj, info, index))
	case *ast.TypeSwitchStmt:
		foldConditionalArms(bal, scope, b.walkCaseClauses(x.Body.List, obj, info, index))
	case *ast.SelectStmt:
		foldConditionalArms(bal, scope, b.walkCommClauses(x.Body.List, obj, info, index))
	case *ast.LabeledStmt:
		b.walkGroupBalanceStmt(x.Stmt, obj, info, bal, scope, index)
	}
}

// walkCaseClauses computes one isolated groupBalance per case of a
// switch/type-switch, for foldConditionalArms. If none of the clauses is
// `default:`, "no case matches" is itself a possible outcome (falling
// through to whatever comes after the switch untouched), so an implicit
// empty arm is added for it -- the switch/type-switch counterpart to an
// `if` with no `else`.
func (b *builder) walkCaseClauses(list []ast.Stmt, obj types.Object, info *types.Info, index *groupBalanceIndex) []groupBalance {
	var arms []groupBalance
	hasDefault := false
	for _, c := range list {
		cc, ok := c.(*ast.CaseClause)
		if !ok {
			continue
		}
		arms = append(arms, b.walkGroupBalanceStmts(cc.Body, obj, info, index))
		if cc.List == nil { // nil List is how a `default:` clause is represented
			hasDefault = true
		}
	}
	if !hasDefault {
		arms = append(arms, groupBalance{fullyKnown: true})
	}
	return arms
}

// walkCommClauses computes one isolated groupBalance per case of a
// select, for foldConditionalArms. Unlike a switch, a select (with or
// without a `default:`) always executes exactly one of its own clauses --
// blocking until one is ready if it has no default -- so there is no
// "none of them ran" case to add an implicit arm for.
func (b *builder) walkCommClauses(list []ast.Stmt, obj types.Object, info *types.Info, index *groupBalanceIndex) []groupBalance {
	var arms []groupBalance
	for _, c := range list {
		cc, ok := c.(*ast.CommClause)
		if !ok {
			continue
		}
		arms = append(arms, b.walkGroupBalanceStmts(cc.Body, obj, info, index))
	}
	if len(arms) == 0 {
		arms = append(arms, groupBalance{fullyKnown: true})
	}
	return arms
}

// noteAddInto, noteDoneInto, and noteSpawnedDoneInto route one Add/Done/
// spawned-Done site into either bal (scope == nil) or scope (scope !=
// nil), matching walkGroupBalanceStmt's own destination for whichever
// statement it just processed.
func noteAddInto(bal *groupBalance, scope *loopScope, amount int, literal bool) {
	switch {
	case scope == nil && literal:
		bal.addTotal += amount
	case scope != nil && literal && amount == 1:
		scope.addOnes++
	case scope != nil:
		scope.otherActivity = true
	default:
		bal.fullyKnown = false
	}
}

func noteDoneInto(bal *groupBalance, scope *loopScope) {
	if scope == nil {
		bal.doneTotal++
		return
	}
	scope.otherActivity = true // a bare Done() inside a loop, on its own, isn't the recognized idiom
}

func noteSpawnedDoneInto(bal *groupBalance, scope *loopScope) {
	if scope == nil {
		bal.doneTotal++
		bal.spawned++
		return
	}
	scope.spawnedDones++
}

// foldLoopBody walks one loop's own body into a fresh loopScope and folds
// the result into bal once the whole body has been processed -- always
// directly into bal, regardless of whether this loop is itself nested
// inside another loop or a conditional arm: an unresolved nested loop
// bails all the way out rather than being absorbed into an enclosing
// loop's own idiom-matching, which would conflate two different loops'
// iteration counts.
func (b *builder) foldLoopBody(body *ast.BlockStmt, obj types.Object, info *types.Info, bal *groupBalance, index *groupBalanceIndex) {
	if body == nil {
		return
	}
	inner := &loopScope{}
	for _, s := range body.List {
		b.walkGroupBalanceStmt(s, obj, info, bal, inner, index)
	}
	closeLoopScopeInto(bal, inner)
}

// closeLoopScopeInto reconciles one loop's own accumulated loopScope once
// its body has been fully walked, folding the result into bal.
func closeLoopScopeInto(bal *groupBalance, scope *loopScope) {
	if scope.otherActivity {
		bal.fullyKnown = false
		return
	}
	if scope.addOnes != scope.spawnedDones {
		// Both zero means no activity for this group in this loop at all
		// -- fine, nothing to reconcile. A nonzero mismatch (e.g. two
		// Add(1) sites but only one spawned Done per iteration) is a real
		// shape this narrow idiom check can't resolve into a specific
		// number without knowing the iteration count, so it falls back to
		// "not fully known" rather than guessing.
		if scope.addOnes != 0 || scope.spawnedDones != 0 {
			bal.fullyKnown = false
		}
		return
	}
	// addOnes == spawnedDones (including both zero): this loop balances
	// itself every iteration regardless of how many iterations actually
	// run. Nothing propagates to addTotal/doneTotal, and fullyKnown is
	// unaffected.
}

// foldConditionalArms folds the results of walking each of a
// conditional's mutually exclusive arms into bal, or scope if non-nil.
// Safe only when every arm's own net delta (addTotal-doneTotal) is
// exactly zero and every arm is itself fully known: whichever arm
// actually runs at runtime, the net change to the group's counter is zero
// either way, so nothing needs to be added to the running total. This is
// what lets the common conditionally-started worker idiom (`if needed {
// wg.Add(1); go worker() }`, no else) stay silent rather than falsely
// balanced or falsely flagged: that arm's own delta is zero (one Add
// matched by one spawned Done within the same arm), and the implicit
// empty else is trivially zero too.
//
// An arm with a nonzero delta, or one that isn't itself fully known,
// makes the combined result "not fully known" for whatever it's folded
// into: which arm will actually run isn't something this analysis tracks,
// so two sibling arms' nonzero deltas can never be safely combined the
// way sequential statements can. This is also what stops an Add() in one
// arm and an unrelated Done() in a sibling arm from ever being treated as
// balancing each other -- previously, both were walked into the very same
// running total regardless of which branch they were in, so a bare
// Done() in an "else" that has nothing to do with an Add() over in the
// "if" could look balanced on paper while being a guaranteed negative-
// counter panic on whichever runs at runtime.
func foldConditionalArms(bal *groupBalance, scope *loopScope, arms []groupBalance) {
	safe := true
	for _, arm := range arms {
		if !arm.fullyKnown || arm.addTotal != arm.doneTotal {
			safe = false
			break
		}
	}
	if safe {
		return // every arm nets to zero; nothing to add anywhere
	}
	if scope != nil {
		scope.otherActivity = true
		return
	}
	bal.fullyKnown = false
}

// groupMethodCall reports whether s is (or directly defers) a call to
// obj's Add or Done method, covering both `wg.Done()` and `defer
// wg.Done()` the same way -- a bare Done() call site directly in the
// owner's own body, with no associated spawn, is unusual but not
// impossible, and undercounting it would risk a false CountMismatch, not
// just a missed one.
func groupMethodCall(s ast.Stmt, obj types.Object, info *types.Info) (*ast.CallExpr, bool) {
	var call *ast.CallExpr
	switch x := s.(type) {
	case *ast.ExprStmt:
		call, _ = x.X.(*ast.CallExpr)
	case *ast.DeferStmt:
		call = x.Call
	}
	if call == nil || selectorReceiverObject(call.Fun, info) != obj {
		return nil, false
	}
	switch selectorMethod(call.Fun) {
	case "Add", "Done":
		return call, true
	}
	return nil, false
}

// soleArg returns call's only argument, or nil if it doesn't have exactly
// one (sync.WaitGroup.Add always does in valid, type-checked code; nil
// here just means literalNonNegativeInt will report "not a literal").
func soleArg(call *ast.CallExpr) ast.Expr {
	if len(call.Args) != 1 {
		return nil
	}
	return call.Args[0]
}

// literalNonNegativeInt reports the constant-folded, non-negative integer
// value of e, using the type-checker's own constant evaluation
// (info.Types[e].Value) rather than hand-rolling *ast.BasicLit matching --
// this is what lets a named constant (`const workers = 4; wg.Add(workers)`)
// count exactly the same way a bare literal does.
func literalNonNegativeInt(e ast.Expr, info *types.Info) (int, bool) {
	if e == nil {
		return 0, false
	}
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil {
		return 0, false
	}
	n, ok := constant.Int64Val(tv.Value)
	if !ok || n < 0 || n > math.MaxInt32 {
		return 0, false
	}
	return int(n), true
}

// calleeDoneEffect reports what call's target does with obj on the
// sync.WaitGroup parameter obj is passed as: model.EffectMust if it calls
// Done() on every path, model.EffectMay if only on some, zero if neither or
// unknown. The target must be a resolvable function: same-package via
// b.paramDoneEffects (computeParamDoneEffects' fixed point), cross-package
// via Input.LookupParamDoneEffects. This is deliberately narrower than
// argumentEffects's "does the callee consume or transfer it": a worker's
// job is specifically to decrement the counter its caller already
// incremented, and an observed Done somewhere is neither an all-path nor
// an exactly-once guarantee (audit finding F6).
func (b *builder) calleeDoneEffect(call *ast.CallExpr, obj types.Object) model.ParamEffect {
	funcObj, ok := calledObject(call.Fun, b.in.Info).(*types.Func)
	if !ok {
		return 0
	}
	index := -1
	for i, arg := range call.Args {
		if identObject(arg, b.in.Info) == obj {
			index = i
			break
		}
	}
	if index == -1 {
		return 0
	}
	if decl := b.funcs[funcObj]; decl != nil {
		paramObj := paramObjectAtIndex(b.in.Info, decl, index)
		if paramObj == nil {
			return 0
		}
		return b.paramDoneEffects[paramObj]
	}
	if b.in.LookupParamDoneEffects != nil {
		if effect, ok := b.in.LookupParamDoneEffects(funcObj, index); ok {
			return effect
		}
	}
	return 0
}

// computeParamDoneEffects (re)computes, for every sync.WaitGroup-typed
// parameter of fd, what fd's body does about Done() on it: model.EffectMay
// if some reachable path calls it, model.EffectMust if every path does. A
// path calls it directly (obj.Done(), including via defer), or by passing
// the group on, as a direct argument to an ordinary call or a go
// statement's call, to a resolvable same-package function whose own
// corresponding parameter -- per this same fixed point, one step further
// along -- must call it (a discharge at that call) or may (a possible one).
// Build calls this from the same dependency-driven worklist as
// computeParameterEffects, for the identical structural reason: a chain
// of several named helpers (`worker(wg){ helper(wg) }`,
// `helper(wg){ wg.Done() }`) needs helper's own answer known before
// worker's can be, regardless of declaration order. Unlike
// computeParameterEffects, this needs no "pending" signal:
// recordParamDoneEffects' union means a not-yet-grown entry on an early
// worklist visit is just the current safe answer; later visits can only add
// bits.
//
// The decision is the same one computeParameterEffects makes (see
// paramEffectOf): only a call in code some normal path can reach counts, and
// must means no path from entry avoids every one (a deferred Done covers
// every path that registered it). A Done inside a function literal is not
// counted, as before. The exactly-once question is not asked: Must means
// "at least once on every path", and a caller treating it as one matched
// Done is a documented approximation (docs/limitations.md).
func (b *builder) computeParamDoneEffects(fd *ast.FuncDecl) (reportChanged bool) {
	if fd.Type.Params == nil || fd.Body == nil {
		return false
	}
	var groupParams []types.Object
	for _, field := range fd.Type.Params.List {
		for _, name := range field.Names {
			obj := b.in.Info.ObjectOf(name)
			if obj != nil && name.Name != "_" && groupKind(obj.Type()) == "waitgroup" {
				groupParams = append(groupParams, obj)
			}
		}
	}
	if len(groupParams) == 0 {
		return false
	}
	self, _ := b.in.Info.Defs[fd.Name].(*types.Func)
	name := fd.Name.Name
	if self != nil {
		name = self.FullName()
	}
	cfgraph, sites, err := b.structuralCFG(name, fd.Body)
	if err != nil {
		b.err = err
		return reportChanged
	}
	deferred := deferredCallSet(fd.Body)
	b.deadLiterals = b.deadFuncLits(fd.Body)
	defer func() { b.deadLiterals = nil }()
	for _, obj := range groupParams {
		direct, must, may, rec := b.doneCalls(fd.Body, obj, self)
		next := b.paramEffectOf(fd.Body, cfgraph, sites, deferred, obj, append(direct, must...), may, rec, false, false)
		// Only the Done question is asked here: a use inside a literal, or a
		// hand-off, says nothing about whether Done is called.
		next &= model.EffectMay | model.EffectMust
		if b.recordParamDoneEffects(obj, next) {
			reportChanged = true
		}
	}
	return reportChanged
}

// recordParamDoneEffects merges next into b.paramDoneEffects[obj] by union
// and reports whether the recorded value changed, which is what tells
// computeParameterEffectFixedPoint's worklist whether dependent callers need
// reevaluation.
func (b *builder) recordParamDoneEffects(obj types.Object, next model.ParamEffect) bool {
	prev := b.paramDoneEffects[obj]
	merged := prev | next
	b.paramDoneEffects[obj] = merged
	return merged != prev
}

// doneCalls classifies the calls in body (not inside a function literal)
// that can make Done() happen on obj: direct are obj.Done() calls; must and
// may are calls that pass obj on to a resolvable same-package function whose
// own Done effect is, respectively, must or may-only; rec are calls that pass
// it to a function in the same recursion cycle as self, which count as
// discharges only in a function with a real one (see paramEffectOf).
func (b *builder) doneCalls(body ast.Node, obj types.Object, self *types.Func) (direct, must, may, rec []*ast.CallExpr) {
	b.inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		var call *ast.CallExpr
		switch x := n.(type) {
		case *ast.CallExpr:
			call = x
		case *ast.GoStmt:
			call = x.Call
		default:
			return true
		}
		if selectorReceiverObject(call.Fun, b.in.Info) == obj && selectorMethod(call.Fun) == "Done" {
			direct = append(direct, call)
			return true
		}
		funcObj, ok := calledObject(call.Fun, b.in.Info).(*types.Func)
		if !ok {
			return true
		}
		decl := b.funcs[funcObj]
		if decl == nil {
			return true
		}
		index := -1
		for i, arg := range call.Args {
			if identObject(arg, b.in.Info) == obj {
				index = i
				break
			}
		}
		if index == -1 {
			return true
		}
		paramObj := paramObjectAtIndex(b.in.Info, decl, index)
		if paramObj == nil {
			return true
		}
		if self != nil && b.sameRecursionCycle(funcObj, self) {
			rec = append(rec, call)
		}
		switch effect := b.paramDoneEffects[paramObj]; {
		case effect.Has(model.EffectMust):
			must = append(must, call)
		case effect.Has(model.EffectMay):
			may = append(may, call)
		}
		return true
	})
	return direct, must, may, rec
}

// bodyCallsMethodOn reports whether body contains a call obj.method(...)
// anywhere, including one reached via defer, except inside a further-
// nested function literal (consistent with the rest of this file's
// scoping): an existence check, not a reachability one -- it does not
// establish the call happens on every path through body, only that it
// appears somewhere in it. See walkGroupBalance's own doc comment for why
// that narrower guarantee is what this idiom check needs.
func bodyCallsMethodOn(body ast.Node, obj types.Object, method string, info *types.Info) bool {
	if body == nil || obj == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && selectorReceiverObject(call.Fun, info) == obj && selectorMethod(call.Fun) == method {
			found = true
			return false
		}
		return true
	})
	return found
}

// deferredCallSet returns the set of call expressions in body (not
// descending into a nested FuncLit, consistent with
// collectStopWrapperCalls) that are the direct target of a defer
// statement. computeOrdering uses this to recognize a cancel
// binding whose stop signal is only ever sent via defer: internal/cfg
// records a defer at the defer statement's own lexical position, not at
// the function's actual return time (see cfg.go's handling of
// *ast.DeferStmt), which is misleading for an ordering question like
// stop-before-wait -- a deferred call always actually runs when the
// enclosing function is about to return, which is unconditionally after
// any statement, including a Wait() call, that already ran earlier in
// the same invocation. See allCallsDeferred and computeOrdering's
// own doc comment for how this is used.
func deferredCallSet(body *ast.BlockStmt) map[*ast.CallExpr]bool {
	set := map[*ast.CallExpr]bool{}
	if body == nil {
		return set
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if d, ok := n.(*ast.DeferStmt); ok {
			set[d.Call] = true
		}
		return true
	})
	return set
}

// collectStopWrapperCalls finds every call in body (not descending into a
// nested FuncLit) that resolves to a configured stop_wrapper -- the same
// recognition internal/cfg's trusted-stop edges use (b.trustedTerminator),
// exposed here as plain call sites for computeOrdering's ordering
// check (Phase 3 completion, "stop-before-wait",
// docs/cfg-migration-plan.md). A cancel-function call is a separate kind
// of stop signal and is collected on cancelState.callSites directly by
// observeCall instead, since a cancel binding already tracks its own calls
// for LL1001's own purposes.
func (b *builder) collectStopWrapperCalls(body *ast.BlockStmt) []*ast.CallExpr {
	var calls []*ast.CallExpr
	if body == nil {
		return calls
	}
	b.inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && b.hasWrapper(b.stopWrappers, b.callName(call)) {
			calls = append(calls, call)
		}
		return true
	})
	return calls
}

// callSitesOf resolves each call in calls to the CallSite (from
// internal/cfg.Build) it landed in, skipping any call Build never saw in a
// direct effect position (see Build's own doc comment for exactly which
// positions those are).
func callSitesOf(calls []*ast.CallExpr, callSites map[*ast.CallExpr]flowgraph.CallSite) []flowgraph.CallSite {
	var sites []flowgraph.CallSite
	for _, call := range calls {
		if site, ok := callSites[call]; ok && !site.Async {
			sites = append(sites, site)
		}
	}
	return sites
}

// liveExitReachable answers the obligation question behind "is this
// cleanup on every path": starting from each origin event (where the
// obligation is created), is there a path to the function's exit that
// never reaches a discharge? Only paths that actually began the
// obligation count, so a branch that never acquired the resource owes
// nothing (audit finding F3), while a path that acquired it and then
// returned early still does.
//
// Discharges come in two kinds, which is why there are two parameters.
// after discharges must come after the origin on the path: a cancel call
// that ran before the function-scoped cancel function existed does not
// release it. anywhere discharges count wherever they sit on the path,
// before or after the origin. That is exactly right for a deferred call,
// which runs at function exit on every path that registered it
// (`defer wg.Wait()` written above the `wg.Add(1)` is the ordinary idiom),
// and it is the deliberate choice for a group's Wait() calls: a path that
// already waited before starting more work is the second-round-reuse
// case, which UnjoinedRound reports with its own, correct message;
// counting it here too would give the misleading "add a defer" advice.
//
// skipEdge, when non-nil, rules out edges the obligation cannot travel: the
// error branch of a check on an error-returning factory's own error result
// (see errorBranchSkipper), where the factory failed and so created nothing
// to clean up.
//
// known is false when no origin could be placed in g (for example a start
// event inside a closure, whose body is not part of g): the caller must
// then leave its verdict unestablished rather than fall back to asking the
// question from function entry, which is exactly the false-positive this
// exists to remove.
//
// Within the origin's own block (straight-line code), an after discharge at
// a later instruction index, or any anywhere discharge, settles that origin
// outright. Otherwise the search starts from the origin block's successors,
// and every block holding any discharge blocks it, including the origin's
// own block when an after discharge sits before the origin in it:
// re-entering that block (a loop) runs that discharge on the previous
// acquisition's handle before re-acquiring.
func liveExitReachable(g *model.CFG, origins, after, anywhere []flowgraph.CallSite, skipEdge func(model.Edge) bool) (reachable, known bool) {
	anywhereBlocks := blockSetOf(anywhere)
	avoid := blockSetOf(after)
	for id := range anywhereBlocks {
		avoid[id] = true
	}
	for _, o := range origins {
		known = true
		discharged := anywhereBlocks[o.Block]
		for _, d := range after {
			if d.Block == o.Block && d.Index > o.Index {
				discharged = true
				break
			}
		}
		if discharged {
			continue
		}
		// An anywhere discharge only helps if it was reached before the
		// function exits. If some path gets from entry to the origin
		// without passing one, this origin can still be left undischarged;
		// if every path passes one first, it is covered.
		if len(anywhere) > 0 && !g.ReachableAvoiding(g.Entry, anywhereBlocks)[o.Block] {
			continue
		}
		for _, e := range g.Blocks[o.Block].Successors {
			if skipEdge != nil && skipEdge(e) {
				continue
			}
			if g.ReachableAvoidingEdges(e.To, avoid, skipEdge)[g.Exit] {
				return true, true
			}
		}
	}
	return false, known
}

// errorLHSObject returns the error variable among an assignment's
// left-hand side, or nil when there is none, it is the blank identifier, or
// there is more than one (ambiguous).
func (b *builder) errorLHSObject(lhs []ast.Expr) types.Object {
	errType := types.Universe.Lookup("error").Type()
	var found types.Object
	for _, e := range lhs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		v, ok := b.in.Info.ObjectOf(id).(*types.Var)
		if !ok || !types.Identical(v.Type(), errType) {
			continue
		}
		if found != nil {
			return nil
		}
		found = v
	}
	return found
}

// valueSpecLHS exposes declaration identifiers in the same form as assignment targets.
func valueSpecLHS(spec *ast.ValueSpec) []ast.Expr {
	lhs := make([]ast.Expr, len(spec.Names))
	for i, name := range spec.Names {
		lhs[i] = name
	}
	return lhs
}

// assignLHSOfCall finds assignment or var-declaration targets for a direct call.
func assignLHSOfCall(body *ast.BlockStmt, call *ast.CallExpr) []ast.Expr {
	var lhs []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && as.Rhs[0] == call {
			lhs = as.Lhs
			return false
		}
		if spec, ok := n.(*ast.ValueSpec); ok && len(spec.Values) == 1 && spec.Values[0] == call {
			lhs = valueSpecLHS(spec)
			return false
		}
		return lhs == nil
	})
	return lhs
}

// errorBranchSkipper returns a predicate that recognizes the CFG edges
// leading into the error branch of a check on errObj, the error result
// assigned by the same statement as the resource (the statement whose
// right-hand side is originCall). It is nil when there is nothing safe to
// skip.
//
// This is the "guarded summary" for error-returning factories: on the
// branch where the factory reported an error it created nothing, so a
// path that returns there owes no cleanup. `ctx, cancel, err := f();
// if err != nil { return err }; defer cancel()` is then clean, while an
// unrelated early return after the check still warns. The factory's
// contract (a failed call leaves no cancel function or handle to consume)
// is assumed, not verified; computeOrdering records an evidence line when
// the guard is what changes a verdict.
//
// An if statement only counts when its condition is one of the simple
// forms for which a branch implies a non-nil error: `err != nil` (the
// then branch), `err == nil` (the else branch), negation, and && / ||
// combinations where the implication still holds for the whole condition.
// It is deliberately conservative about whether errObj still holds the
// factory's result at the check:
//   - no other assignment to errObj may sit between the factory call and
//     the check in source order;
//   - a check inside a loop that does not contain the factory call is
//     dropped if the loop assigns errObj anywhere (a later iteration may
//     test a different value);
//   - if a closure assigns errObj, or its address is taken, nothing is
//     skipped at all.
//
// Not modeled (so such a check is treated as an ordinary branch, the
// status quo): `switch` on the error, a check through a helper such as
// `if !ok(err)`, `errors.Is`, goto back-edges, and a check on an alias of
// the error.
func (b *builder) errorBranchSkipper(body *ast.BlockStmt, errObj types.Object, originCall *ast.CallExpr) func(model.Edge) bool {
	if body == nil || errObj == nil || originCall == nil {
		return nil
	}
	info := b.in.Info
	isErr := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && info.ObjectOf(id) == errObj
	}
	isNil := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}
		_, nilObj := info.ObjectOf(id).(*types.Nil)
		return nilObj
	}
	assignsErr := func(n ast.Node) (token.Pos, bool) {
		as, ok := n.(*ast.AssignStmt)
		if !ok || (len(as.Rhs) == 1 && as.Rhs[0] == originCall) {
			return 0, false
		}
		for _, l := range as.Lhs {
			if id, ok := l.(*ast.Ident); ok && info.ObjectOf(id) == errObj {
				return as.Pos(), true
			}
		}
		return 0, false
	}

	// Pass 1: every other assignment to errObj, and anything that makes
	// the value untrackable.
	var reassigns []token.Pos
	unsafe := false
	b.inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok {
			b.inspect(lit.Body, func(m ast.Node) bool {
				if _, ok := assignsErr(m); ok {
					unsafe = true
				}
				if u, ok := m.(*ast.UnaryExpr); ok && u.Op == token.AND && isErr(u.X) {
					unsafe = true
				}
				return true
			})
			return false
		}
		if pos, ok := assignsErr(n); ok {
			reassigns = append(reassigns, pos)
		}
		if u, ok := n.(*ast.UnaryExpr); ok && u.Op == token.AND && isErr(u.X) {
			unsafe = true
		}
		return true
	})
	if unsafe {
		return nil
	}
	assignedIn := func(from, to token.Pos) bool {
		for _, r := range reassigns {
			if r >= from && r < to {
				return true
			}
		}
		return false
	}

	// implies reports whether entering the then branch, and whether
	// entering the else branch, of `if cond` implies errObj != nil.
	var implies func(cond ast.Expr) (thenErr, elseErr bool)
	implies = func(cond ast.Expr) (bool, bool) {
		switch x := ast.Unparen(cond).(type) {
		case *ast.BinaryExpr:
			switch x.Op {
			case token.NEQ, token.EQL:
				if (isErr(x.X) && isNil(x.Y)) || (isNil(x.X) && isErr(x.Y)) {
					return x.Op == token.NEQ, x.Op == token.EQL
				}
			case token.LAND:
				at, ae := implies(x.X)
				bt, be := implies(x.Y)
				return at || bt, ae && be
			case token.LOR:
				at, ae := implies(x.X)
				bt, be := implies(x.Y)
				return at && bt, ae || be
			}
		case *ast.UnaryExpr:
			if x.Op == token.NOT {
				t, e := implies(x.X)
				return e, t
			}
		}
		return false, false
	}

	type edgeKey struct {
		kind       model.EdgeKind
		start, end int
	}
	keys := map[edgeKey]bool{}
	var stack []ast.Node
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		stack = append(stack, n)
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Cond.Pos() < originCall.End() {
			return true
		}
		if assignedIn(originCall.End(), ifs.Cond.Pos()) {
			return true // errObj was overwritten before this check
		}
		for _, anc := range stack {
			var loopPos, loopEnd token.Pos
			switch anc.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				loopPos, loopEnd = anc.Pos(), anc.End()
			default:
				continue
			}
			if loopPos <= originCall.Pos() && originCall.End() <= loopEnd {
				continue // the factory call re-runs with the loop
			}
			if assignedIn(loopPos, loopEnd) {
				return true
			}
		}
		thenErr, elseErr := implies(ifs.Cond)
		start := b.in.Fset.Position(ifs.Cond.Pos()).Offset
		end := b.in.Fset.Position(ifs.Cond.End()).Offset
		if thenErr {
			keys[edgeKey{model.EdgeTrue, start, end}] = true
		}
		if elseErr {
			keys[edgeKey{model.EdgeFalse, start, end}] = true
		}
		return true
	})
	if len(keys) == 0 {
		return nil
	}
	return func(e model.Edge) bool {
		return keys[edgeKey{e.Kind, e.Span.StartOffset, e.Span.EndOffset}]
	}
}

// splitDeferred partitions call sites into plain and deferred by whether
// the call expression is the call of a defer statement.
func splitDeferred(calls []*ast.CallExpr, deferredCalls map[*ast.CallExpr]bool, sites map[*ast.CallExpr]flowgraph.CallSite) (plain, deferred []flowgraph.CallSite) {
	for _, call := range calls {
		site, ok := sites[call]
		if !ok || site.Async {
			continue
		}
		if deferredCalls[call] {
			deferred = append(deferred, site)
		} else {
			plain = append(plain, site)
		}
	}
	return plain, deferred
}

func blockSetOf(sites []flowgraph.CallSite) map[model.BlockID]bool {
	set := map[model.BlockID]bool{}
	for _, site := range sites {
		set[site.Block] = true
	}
	return set
}

// stopSignal is one call that may send a group's workers their stop signal,
// with where it sits in the owner's control flow and when it actually runs.
type stopSignal struct {
	call        *ast.CallExpr
	site        flowgraph.CallSite
	deferred    bool
	correlation string
}

// computeStopOrdering decides whether gr is joined before its workers' own
// stop signal (LL1005): StopAfterWait, with the evidence that justifies it.
//
// It replaces a function-wide pool of stop signals applied to every joined
// group (audit finding F7), which let an unrelated goroutine's deferred
// cancel make an independent, finite group look like it waited before its
// own signal, and which ignored when a deferred call really runs.
//
// What counts as this group's stop signal:
//   - a call to the cancel function of a context some worker of this group
//     uses, directly or through contexts derived from it (the workers are the
//     `go` statements, and Go calls, that start this group's accounting);
//   - close(ch), when a worker of this group demonstrably receives from ch;
//   - a configured stop_wrapper call, which names no channel/context/worker,
//     so its relation to the group is assumed, and said to be (the group's
//     StopCorrelation, and the evidence).
//
// A cancel function whose context no worker of the group uses is not this
// group's signal at all, however it is ordered relative to Wait.
//
// When a group is unsafe: every one of its stop signals is proven to run
// only after a Wait. A signal that can come before the Wait (an explicit
// cancel() ahead of Wait() alongside a `defer cancel()` safety net) makes
// the order safe on those paths, and a second signal after Wait does not
// change that. A signal this analysis cannot place in the graph withholds
// the claim.
//
// When each call runs: a plain call runs at its place in the graph; a
// deferred call runs when the function returns, after all plain code, and
// deferred calls run in the reverse of the order they were registered, so
//
//	plain stop,    plain Wait:    stop is after Wait iff the graph proves it
//	deferred stop, plain Wait:    after (the Wait ran in the body)
//	plain stop,    deferred Wait: before (the Wait runs at return)
//	deferred both:                the one registered LATER runs first, so the
//	                              stop is after the Wait iff the Wait was
//	                              registered after the stop, on every path
//
// (`defer wg.Wait(); defer cancel()` cancels first and is safe;
// `defer cancel(); defer wg.Wait()` waits first and deadlocks). Registration
// order is read off the graph, which records a defer at its statement.
func (b *builder) computeStopOrdering(gr *groupState, cancels []*cancelState, wrapperCalls []*ast.CallExpr, closeCalls map[channelSource][]*ast.CallExpr, channels *channelSourceIndex, body *ast.BlockStmt, g *model.CFG, callSites map[*ast.CallExpr]flowgraph.CallSite, deferredCalls map[*ast.CallExpr]bool) {
	stops, placeable := b.stopSignalsFor(gr, cancels, wrapperCalls, closeCalls, channels, body, callSites, deferredCalls)
	if len(stops) == 0 || !placeable {
		return
	}
	var waits []stopSignal // reused: a wait is a call with a place and a time
	joinCalls := append(append(append([]*ast.CallExpr(nil), gr.waitCallSites...), gr.helperJoinCalls...), gr.wrapperJoinCalls...)
	for _, call := range joinCalls {
		if site, ok := callSites[call]; ok && !site.Async {
			waits = append(waits, stopSignal{call: call, site: site, deferred: deferredCalls[call]})
		}
	}
	if len(waits) == 0 {
		return
	}
	var plainWaits []flowgraph.CallSite
	for _, w := range waits {
		if !w.deferred {
			plainWaits = append(plainWaits, w.site)
		}
	}
	plainBlocks := blockSetOf(plainWaits)
	reachAvoidingPlain := g.ReachableAvoiding(g.Entry, plainBlocks)

	allAfter := true
	assumed := false
	hasContext := false
	hasChannel := false
	for _, st := range stops {
		after := false
		switch {
		case !st.deferred && len(plainWaits) > 0:
			after = stopProvenAfterWait(g, plainWaits, plainBlocks, reachAvoidingPlain, st.site)
		case st.deferred && len(plainWaits) > 0:
			after = true // a plain Wait runs in the body, a deferred stop at return
		}
		if !after && st.deferred {
			for _, w := range waits {
				if w.deferred && registeredBefore(g, st.site, w.site) {
					after = true // the Wait was registered later, so it runs first
					break
				}
			}
		}
		if !after {
			allAfter = false
			break
		}
		switch st.correlation {
		case "assumed-wrapper":
			assumed = true
		case "worker-context":
			hasContext = true
		case "worker-channel":
			hasChannel = true
		}
	}
	if !allAfter {
		return
	}
	gr.group.StopAfterWait = true
	switch {
	case assumed:
		gr.group.StopCorrelation = "assumed-wrapper"
		gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "stop-after-wait", Message: "every call to the configured stop wrapper only runs after this Wait; the wrapper is assumed to be what stops this group's workers, which is not verified"})
	case hasChannel && !hasContext:
		gr.group.StopCorrelation = "worker-channel"
		gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "stop-after-wait", Message: "a worker of this group receives from a channel that is only ever closed after this Wait: " + describeStopOrder(stops, waits)})
	case hasContext && !hasChannel:
		gr.group.StopCorrelation = "worker-context"
		gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "stop-after-wait", Message: "a worker of this group uses a context whose cancel function is only ever called after this Wait: " + describeStopOrder(stops, waits)})
	default:
		gr.group.StopCorrelation = "worker-signal"
		gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "stop-after-wait", Message: "recognized stop signals used by this group's workers are only ever sent after this Wait: " + describeStopOrder(stops, waits)})
	}
}

// describeStopOrder says in words which side of the Wait each stop signal
// falls on, and whether it runs at function return.
func describeStopOrder(stops, waits []stopSignal) string {
	waitDeferred := false
	for _, w := range waits {
		if w.deferred {
			waitDeferred = true
		}
	}
	var parts []string
	for _, st := range stops {
		switch {
		case st.deferred && waitDeferred:
			parts = append(parts, "a deferred stop signal registered before a deferred Wait, so the Wait runs first at return")
		case st.deferred:
			parts = append(parts, "a deferred stop signal, which does not run until the function returns, after the Wait")
		default:
			parts = append(parts, "a stop signal reachable only after the Wait")
		}
	}
	return strings.Join(parts, "; ")
}

// registeredBefore reports whether the statement at a is proven to have run
// before the statement at b, on every path from entry that reaches b. It is
// the same proof stopProvenAfterWait makes, between two defer statements.
func registeredBefore(g *model.CFG, a, bsite flowgraph.CallSite) bool {
	if a.Block == bsite.Block {
		return a.Index < bsite.Index
	}
	return !g.ReachableAvoiding(g.Entry, map[model.BlockID]bool{a.Block: true})[bsite.Block]
}

// stopSignalsFor collects gr's candidate stop signals (see
// computeStopOrdering), placed in the owner's control flow. placeable is
// false when some candidate has no place there, in which case no claim is
// made.
func (b *builder) stopSignalsFor(gr *groupState, cancels []*cancelState, wrapperCalls []*ast.CallExpr, closeCalls map[channelSource][]*ast.CallExpr, channels *channelSourceIndex, body *ast.BlockStmt, callSites map[*ast.CallExpr]flowgraph.CallSite, deferredCalls map[*ast.CallExpr]bool) (stops []stopSignal, placeable bool) {
	placeable = true
	add := func(calls []*ast.CallExpr, correlation string) {
		for _, call := range calls {
			site, ok := callSites[call]
			if !ok || site.Async {
				placeable = false
				continue
			}
			stops = append(stops, stopSignal{call: call, site: site, deferred: deferredCalls[call], correlation: correlation})
		}
	}
	used := b.workerContexts(gr, body)
	if len(used) > 0 {
		parents := map[types.Object][]types.Object{}
		for _, c := range cancels {
			if c.ctxObj == nil || c.acquireCall == nil {
				continue
			}
			for o := range objectsUsedInExpressions(c.acquireCall.Args, b.in.Info, true) {
				parents[c.ctxObj] = append(parents[c.ctxObj], o)
			}
		}
		for _, c := range cancels {
			if !c.binding.Called || c.ctxObj == nil || !derivesFromAny(used, c.ctxObj, parents) {
				continue
			}
			add(c.callSites, "worker-context")
		}
	}
	usedChannels := b.workerStopChannels(gr, body, channels)
	if len(usedChannels) > 0 {
		for obj, calls := range closeCalls {
			if usedChannels[obj] {
				add(calls, "worker-channel")
			}
		}
	}
	add(wrapperCalls, "assumed-wrapper")
	return stops, placeable
}

// derivesFromAny reports whether any context in used is target itself or
// derived from it, through the factory calls recorded in parents (a context
// made from another one is stopped when its parent is cancelled).
func derivesFromAny(used map[types.Object]bool, target types.Object, parents map[types.Object][]types.Object) bool {
	seen := map[types.Object]bool{}
	var reaches func(types.Object) bool
	reaches = func(o types.Object) bool {
		if o == target {
			return true
		}
		if seen[o] {
			return false
		}
		seen[o] = true
		for _, p := range parents[o] {
			if reaches(p) {
				return true
			}
		}
		return false
	}
	for o := range used {
		if reaches(o) {
			return true
		}
	}
	return false
}

// contextFieldKey identifies one context-typed local field path. field is a
// dot-separated selector path rooted at base (for example "worker.ctx").
// The path is instance-sensitive: two local roots with identical Go types do
// not collapse to one stop source.
type contextFieldKey struct {
	base  types.Object
	field string
}

func joinFieldPath(prefix, field string) string {
	if prefix == "" {
		return field
	}
	if field == "" {
		return prefix
	}
	return prefix + "." + field
}

func joinIndexPath(prefix string, index int64) string {
	part := fmt.Sprintf("[%d]", index)
	if prefix == "" {
		return part
	}
	return prefix + part
}

func joinStoragePath(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	if suffix == "" {
		return prefix
	}
	if strings.HasPrefix(suffix, "[") {
		return prefix + suffix
	}
	return prefix + "." + suffix
}

// selectionFieldPath expands a field selection into the concrete embedded-field
// path reported by go/types. A direct field such as s.worker yields "worker";
// a promoted field such as s.stop where stop is declared on an embedded Inner
// yields "Inner.stop". This keeps promoted selectors instance-sensitive without
// introducing alias analysis: every step must be a concrete struct field chosen
// by the type checker.
func selectionFieldPath(sel *types.Selection) (string, bool) {
	if sel == nil || sel.Kind() != types.FieldVal || len(sel.Index()) == 0 {
		return "", false
	}
	t := sel.Recv()
	parts := make([]string, 0, len(sel.Index()))
	for _, i := range sel.Index() {
		if t == nil {
			return "", false
		}
		st, ok := deref(t).Underlying().(*types.Struct)
		if !ok || i < 0 || i >= st.NumFields() {
			return "", false
		}
		f := st.Field(i)
		parts = append(parts, f.Name())
		t = f.Type()
	}
	return strings.Join(parts, "."), true
}

// constantArrayIndex returns a non-negative, compile-time integer index for
// expr. Dynamic indices deliberately remain unsupported for stop-correlation
// identities: collapsing a[i] to one guessed element would be less sound than
// withholding LL1005.
func constantArrayIndex(expr ast.Expr, info *types.Info) (int64, bool) {
	tv, ok := info.Types[unparenExpr(expr)]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Int {
		return 0, false
	}
	v, exact := constant.Int64Val(tv.Value)
	if !exact || v < 0 {
		return 0, false
	}
	return v, true
}

// localStoragePath extends localFieldPath with constant indexing into local
// fixed-size arrays (including pointers to arrays). This is intentionally not
// a general container/alias resolver: slices and maps have shared/dynamic
// storage semantics that need separate alias reasoning. A path may therefore
// look like "worker.stops[0]".

// stableStructuredPointerAliases returns a canonical root for local pointer
// aliases whose identity is statically stable for the whole function body.
// Only pointers to structs/fixed arrays participate. A local is considered
// stable when it is assigned at most once in the body (parameters therefore
// start stable); an alias edge is recorded only for a direct pointer-variable
// assignment such as alias := holder. If either endpoint is reassigned, the
// edge is discarded. This deliberately avoids general heap points-to reasoning
// while still making mutations through simple aliases visible to the same
// context/channel storage path.
func stableStructuredPointerAliases(body *ast.BlockStmt, info *types.Info) map[types.Object]types.Object {
	roots := map[types.Object]types.Object{}
	if body == nil || info == nil {
		return roots
	}
	isStructuredPtr := func(t types.Type) bool {
		if t == nil {
			return false
		}
		p, ok := t.Underlying().(*types.Pointer)
		if !ok || p.Elem() == nil {
			return false
		}
		switch deref(p.Elem()).Underlying().(type) {
		case *types.Struct, *types.Array:
			return true
		default:
			return false
		}
	}
	writes := map[types.Object]int{}
	edges := map[types.Object]types.Object{}
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				obj := identObject(lhs, info)
				if obj == nil || !isStructuredPtr(obj.Type()) {
					continue
				}
				writes[obj]++
				if i < len(x.Rhs) {
					if src := identObject(x.Rhs[i], info); src != nil && isStructuredPtr(src.Type()) {
						edges[obj] = src
					}
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				obj := info.Defs[name]
				if obj == nil || !isStructuredPtr(obj.Type()) {
					continue
				}
				if i < len(x.Values) {
					writes[obj]++
					if src := identObject(x.Values[i], info); src != nil && isStructuredPtr(src.Type()) {
						edges[obj] = src
					}
				}
			}
		}
		return true
	})
	var resolve func(types.Object, map[types.Object]bool) types.Object
	resolve = func(obj types.Object, seen map[types.Object]bool) types.Object {
		if obj == nil || writes[obj] > 1 || seen[obj] {
			return obj
		}
		src := edges[obj]
		if src == nil || writes[src] > 1 {
			return obj
		}
		seen[obj] = true
		root := resolve(src, seen)
		delete(seen, obj)
		if root == nil || root == obj {
			return obj
		}
		return root
	}
	for obj := range edges {
		if writes[obj] != 1 {
			continue
		}
		root := resolve(obj, map[types.Object]bool{})
		if root != nil && root != obj {
			roots[obj] = root
		}
	}
	return roots
}

func canonicalStorageBase(obj types.Object, aliases map[types.Object]types.Object) types.Object {
	if obj == nil || len(aliases) == 0 {
		return obj
	}
	seen := map[types.Object]bool{}
	for aliases[obj] != nil && !seen[obj] {
		seen[obj] = true
		obj = aliases[obj]
	}
	return obj
}

func localStoragePath(expr ast.Expr, info *types.Info) (types.Object, string, bool) {
	switch x := unparenExpr(expr).(type) {
	case *ast.IndexExpr:
		t := info.TypeOf(x.X)
		if t == nil {
			return nil, "", false
		}
		if _, ok := deref(t).Underlying().(*types.Array); !ok {
			return nil, "", false
		}
		idx, ok := constantArrayIndex(x.Index, info)
		if !ok {
			return nil, "", false
		}
		base, prefix, ok := localStoragePath(x.X, info)
		if !ok || base == nil {
			return nil, "", false
		}
		return base, joinIndexPath(prefix, idx), true
	case *ast.SelectorExpr:
		sel := info.Selections[x]
		suffix, ok := selectionFieldPath(sel)
		if !ok {
			return nil, "", false
		}
		base, prefix, ok := localStoragePath(x.X, info)
		if !ok || base == nil {
			return nil, "", false
		}
		return base, joinStoragePath(prefix, suffix), true
	default:
		return localFieldPath(expr, info)
	}
}

// localFieldPath resolves an explicit local selector path such as h.stop or
// svc.worker.stop to its root object and dot-separated field path. It accepts
// pointer/address wrappers around the local root. Promoted embedded fields are
// expanded to their concrete go/types field path (for example s.stop becomes
// s.Inner.stop). Package selectors, method selections and expressions whose
// identity would require alias analysis are still rejected.
func localFieldPath(expr ast.Expr, info *types.Info) (types.Object, string, bool) {
	switch x := unparenExpr(expr).(type) {
	case *ast.Ident:
		obj := info.ObjectOf(x)
		return obj, "", obj != nil
	case *ast.UnaryExpr:
		if x.Op != token.AND {
			return nil, "", false
		}
		return localFieldPath(x.X, info)
	case *ast.StarExpr:
		return localFieldPath(x.X, info)
	case *ast.SelectorExpr:
		sel := info.Selections[x]
		suffix, ok := selectionFieldPath(sel)
		if !ok {
			return nil, "", false
		}
		base, prefix, ok := localFieldPath(x.X, info)
		if !ok || base == nil {
			return nil, "", false
		}
		return base, joinFieldPath(prefix, suffix), true
	default:
		return nil, "", false
	}
}

// contextFieldSources records which tracked context variables may have been
// stored in each explicit local context-field path. Sources are
// unioned across assignments: when a field can hold either of two contexts,
// both cancels become candidate stop signals and LL1005 is emitted only if
// every candidate is proven late. That is the conservative direction.
func (b *builder) contextFieldSources(body *ast.BlockStmt) (map[contextFieldKey]map[types.Object]bool, map[types.Object]types.Object) {
	out := map[contextFieldKey]map[types.Object]bool{}
	aliases := stableStructuredPointerAliases(body, b.in.Info)
	if body == nil {
		return out, aliases
	}
	add := func(key contextFieldKey, src types.Object) bool {
		key.base = canonicalStorageBase(key.base, aliases)
		if key.base == nil || key.field == "" || src == nil || !isContextType(src.Type(), b.contextInterface) {
			return false
		}
		if out[key] == nil {
			out[key] = map[types.Object]bool{}
		}
		if out[key][src] {
			return false
		}
		out[key][src] = true
		return true
	}
	var sources func(ast.Expr) map[types.Object]bool
	sources = func(expr ast.Expr) map[types.Object]bool {
		res := map[types.Object]bool{}
		switch x := unparenExpr(expr).(type) {
		case *ast.Ident:
			if obj := b.in.Info.ObjectOf(x); obj != nil && isContextType(obj.Type(), b.contextInterface) {
				res[obj] = true
			}
		case *ast.SelectorExpr:
			if sel := b.in.Info.Selections[x]; sel != nil && sel.Kind() == types.FieldVal && isContextType(sel.Obj().Type(), b.contextInterface) {
				if base, path, ok := localFieldPath(x, b.in.Info); ok && path != "" {
					base = canonicalStorageBase(base, aliases)
					for obj := range out[contextFieldKey{base: base, field: path}] {
						res[obj] = true
					}
				}
			}
		}
		return res
	}
	composite := func(expr ast.Expr) *ast.CompositeLit {
		e := unparenExpr(expr)
		if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
			e = unparenExpr(u.X)
		}
		lit, _ := e.(*ast.CompositeLit)
		return lit
	}
	fieldNameAt := func(lit *ast.CompositeLit, i int) string {
		if lit == nil {
			return ""
		}
		t := b.in.Info.TypeOf(lit)
		if t == nil {
			return ""
		}
		st, _ := deref(t).Underlying().(*types.Struct)
		if st == nil || i < 0 || i >= st.NumFields() {
			return ""
		}
		return st.Field(i).Name()
	}
	var seedComposite func(base types.Object, prefix string, lit *ast.CompositeLit)
	seedComposite = func(base types.Object, prefix string, lit *ast.CompositeLit) {
		if base == nil || lit == nil {
			return
		}
		for j, elt := range lit.Elts {
			field := fieldNameAt(lit, j)
			value, ok := elt.(ast.Expr)
			if kv, keyed := elt.(*ast.KeyValueExpr); keyed {
				if id, ok := kv.Key.(*ast.Ident); ok {
					field = id.Name
				}
				value = kv.Value
				ok = true
			}
			if !ok || field == "" || value == nil {
				continue
			}
			path := joinFieldPath(prefix, field)
			for src := range sources(value) {
				add(contextFieldKey{base: base, field: path}, src)
			}
			if nested := composite(value); nested != nil {
				seedComposite(base, path, nested)
			}
		}
	}
	// One source-order pass is enough for valid Go: a local value must be
	// declared/assigned before a later statement can copy or read it. Avoiding
	// a fixed point is important here because this index is a scaling aid, not a
	// reason to reintroduce the whole-body rescans removed under F11.
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if i >= len(x.Rhs) {
					continue
				}
				rhs := x.Rhs[i]
				if sel, ok := unparenExpr(lhs).(*ast.SelectorExpr); ok {
					selection := b.in.Info.Selections[sel]
					if selection != nil && selection.Kind() == types.FieldVal && isContextType(selection.Obj().Type(), b.contextInterface) {
						if base, path, ok := localFieldPath(sel, b.in.Info); ok && path != "" {
							for src := range sources(rhs) {
								add(contextFieldKey{base: base, field: path}, src)
							}
						}
					}
					continue
				}
				base := identObject(lhs, b.in.Info)
				if base == nil {
					continue
				}
				if lit := composite(rhs); lit != nil {
					seedComposite(base, "", lit)
					continue
				}
				// Whole-value copies preserve every known context field.
				if other := identObject(rhs, b.in.Info); other != nil {
					other = canonicalStorageBase(other, aliases)
					base = canonicalStorageBase(base, aliases)
					for key, vals := range out {
						if key.base != other {
							continue
						}
						for src := range vals {
							add(contextFieldKey{base: base, field: key.field}, src)
						}
					}
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i >= len(x.Values) {
					continue
				}
				base := b.in.Info.Defs[name]
				if base == nil {
					continue
				}
				rhs := x.Values[i]
				if lit := composite(rhs); lit != nil {
					seedComposite(base, "", lit)
					continue
				}
				if other := identObject(rhs, b.in.Info); other != nil {
					other = canonicalStorageBase(other, aliases)
					base = canonicalStorageBase(base, aliases)
					for key, vals := range out {
						if key.base != other {
							continue
						}
						for src := range vals {
							add(contextFieldKey{base: base, field: key.field}, src)
						}
					}
				}
			}
		}
		return true
	})
	return out, aliases
}

func unparenExpr(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

// contextFieldsUsedByParam returns explicit context-field paths read through
// parameter index by a visible same-package worker/helper body. Besides direct
// reads, it follows statically resolved same-package helper calls and composes
// the caller's argument prefix with the callee's field paths. This is the
// context analogue of channelFieldsUsedByParam: unresolved callbacks or
// interface dispatch simply contribute no verified relation.
func (b *builder) contextFieldsUsedByParam(fn *types.Func, index int) map[string]bool {
	out, _ := b.contextFieldsUsedByParamRec(fn, index, map[channelParamKey]bool{})
	return out
}

// contextFieldsUsedByParamRec also reports whether the summary was complete.
// A recursion edge returns no evidence and complete=false; every caller on that
// stack still keeps direct/other-helper evidence it can prove, but none of
// those cycle-dependent results are cached. A later top-level query can then
// recompute the cycle from the other entry point instead of reusing a stale
// partial result.
func (b *builder) contextFieldsUsedByParamRec(fn *types.Func, index int, stack map[channelParamKey]bool) (map[string]bool, bool) {
	out := map[string]bool{}
	if fn == nil || index < 0 {
		return out, true
	}
	if b.contextFieldUseMemo == nil {
		b.contextFieldUseMemo = map[channelParamKey]map[string]bool{}
	}
	key := channelParamKey{fn: fn, index: index}
	if cached, ok := b.contextFieldUseMemo[key]; ok {
		for path := range cached {
			out[path] = true
		}
		return out, true
	}
	if stack[key] {
		return out, false
	}
	stack[key] = true
	defer delete(stack, key)
	decl := b.funcs[fn]
	if decl == nil || decl.Body == nil {
		b.contextFieldUseMemo[key] = out
		return out, true
	}
	param := paramObjectAtIndex(b.in.Info, decl, index)
	if param == nil {
		b.contextFieldUseMemo[key] = out
		return out, true
	}
	aliases := stableStructuredPointerAliases(decl.Body, b.in.Info)
	paramRoot := canonicalStorageBase(param, aliases)
	complete := true
	b.inspect(decl.Body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			selection := b.in.Info.Selections[x]
			if selection != nil && selection.Kind() == types.FieldVal && isContextType(selection.Obj().Type(), b.contextInterface) {
				if base, path, ok := localFieldPath(x, b.in.Info); ok && canonicalStorageBase(base, aliases) == paramRoot && path != "" {
					out[path] = true
				}
			}
		case *ast.CallExpr:
			callee := b.resolveCalleeFunc(x.Fun)
			if callee == nil || b.funcs[callee] == nil {
				break
			}
			for i, arg := range x.Args {
				base, prefix, ok := localFieldPath(arg, b.in.Info)
				if !ok || canonicalStorageBase(base, aliases) != paramRoot {
					continue
				}
				fields, childComplete := b.contextFieldsUsedByParamRec(callee, i, stack)
				if !childComplete {
					complete = false
				}
				for field := range fields {
					out[joinFieldPath(prefix, field)] = true
				}
			}
		}
		return true
	})
	if complete {
		b.contextFieldUseMemo[key] = map[string]bool{}
		for path := range out {
			b.contextFieldUseMemo[key][path] = true
		}
	}
	return out, complete
}

// workerContexts returns the context objects used by gr's workers: the
// goroutines (`go` statements anywhere in body) and Go calls that start this
// group's accounting. Besides direct context variables, it resolves explicit
// local context-field paths so `s := service{worker: worker{ctx: ctx}}; go
// func(){ <-s.worker.ctx.Done() }()` is related to ctx's cancel function
// (audit finding F7).
func (b *builder) workerContexts(gr *groupState, body *ast.BlockStmt) map[types.Object]bool {
	used := map[types.Object]bool{}
	fields, aliases := b.contextFieldSources(body)
	addExpr := func(expr ast.Node) {
		for obj := range objectsUsed(expr, b.in.Info, true) {
			if isContextType(obj.Type(), b.contextInterface) {
				used[obj] = true
			}
		}
		b.inspect(expr, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				selection := b.in.Info.Selections[x]
				if selection == nil || selection.Kind() != types.FieldVal || !isContextType(selection.Obj().Type(), b.contextInterface) {
					return true
				}
				if base, path, ok := localFieldPath(x, b.in.Info); ok && path != "" {
					base = canonicalStorageBase(base, aliases)
					for src := range fields[contextFieldKey{base: base, field: path}] {
						used[src] = true
					}
				}
			case *ast.CallExpr:
				callee := b.resolveCalleeFunc(x.Fun)
				if callee == nil || b.funcs[callee] == nil {
					return true
				}
				for i, arg := range x.Args {
					base, prefix, ok := localFieldPath(arg, b.in.Info)
					if !ok || base == nil {
						continue
					}
					base = canonicalStorageBase(base, aliases)
					for field := range b.contextFieldsUsedByParam(callee, i) {
						path := joinFieldPath(prefix, field)
						for src := range fields[contextFieldKey{base: base, field: path}] {
							used[src] = true
						}
					}
				}
			}
			return true
		})
	}
	addLit := func(lit *ast.FuncLit) {
		addExpr(lit.Body)
	}
	b.inspect(body, func(n ast.Node) bool {
		gs, ok := n.(*ast.GoStmt)
		if !ok {
			return true
		}
		if lit, ok := gs.Call.Fun.(*ast.FuncLit); ok {
			if bodyCallsMethodOn(lit.Body, gr.obj, "Done", b.in.Info) {
				addLit(lit)
			}
			return true
		}
		if b.calleeDoneEffect(gs.Call, gr.obj).Has(model.EffectMay) {
			fn, _ := calledObject(gs.Call.Fun, b.in.Info).(*types.Func)
			for i, arg := range gs.Call.Args {
				addExpr(arg)
				if fn == nil {
					continue
				}
				base, prefix, ok := localFieldPath(arg, b.in.Info)
				if !ok || base == nil {
					continue
				}
				base = canonicalStorageBase(base, aliases)
				for field := range b.contextFieldsUsedByParam(fn, i) {
					path := joinFieldPath(prefix, field)
					for src := range fields[contextFieldKey{base: base, field: path}] {
						used[src] = true
					}
				}
			}
		}
		return true
	})
	for _, call := range gr.startCalls {
		if selectorMethod(call.Fun) != "Go" {
			continue
		}
		for _, arg := range call.Args {
			if lit, ok := arg.(*ast.FuncLit); ok {
				addLit(lit)
			}
		}
	}
	return used
}

// channelSource identifies one local channel value for stop-signal correlation.
// A direct channel variable uses obj. A structured local channel uses
// base+field, where field is an explicit storage path such as "worker.stop" or
// "worker.stops[0]". Structured identities are instance-sensitive: two local
// holders/arrays with the same Go type do not collapse to the same stop source.
type channelSource struct {
	obj   types.Object
	base  types.Object
	field string
}

type channelParamKey struct {
	fn    *types.Func
	index int
}

type channelFieldKey struct {
	base  types.Object
	field string
}

// channelSourceIndex conservatively relates simple local aliases and explicit
// local struct-field / promoted-field / constant-array-index paths to the channel
// values they may hold. Stable local pointer aliases to structured roots are
// canonicalized when neither pointer is reassigned. Assignments union sources:
// if a variable/field may refer to more than one channel, all of those channels
// remain candidates and LL1005 is emitted only when every candidate stop is
// proven late. Promoted embedded fields are expanded to concrete field paths;
// dynamic slice/map/container aliases and mutable heap aliases remain unsupported
// instead of being guessed at.
type channelSourceIndex struct {
	vars    map[types.Object]map[channelSource]bool
	fields  map[channelFieldKey]map[channelSource]bool
	aliases map[types.Object]types.Object
}

func newChannelSourceIndex(aliases map[types.Object]types.Object) *channelSourceIndex {
	return &channelSourceIndex{
		vars:    map[types.Object]map[channelSource]bool{},
		fields:  map[channelFieldKey]map[channelSource]bool{},
		aliases: aliases,
	}
}

func (idx *channelSourceIndex) canonicalBase(obj types.Object) types.Object {
	return canonicalStorageBase(obj, idx.aliases)
}

func copyChannelSources(in map[channelSource]bool) map[channelSource]bool {
	out := map[channelSource]bool{}
	for src := range in {
		out[src] = true
	}
	return out
}

func (idx *channelSourceIndex) addVar(obj types.Object, srcs map[channelSource]bool) {
	if obj == nil || obj.Type() == nil {
		return
	}
	if _, ok := obj.Type().Underlying().(*types.Chan); !ok {
		return
	}
	if idx.vars[obj] == nil {
		idx.vars[obj] = map[channelSource]bool{}
	}
	for src := range srcs {
		idx.vars[obj][src] = true
	}
}

func (idx *channelSourceIndex) addField(key channelFieldKey, srcs map[channelSource]bool) {
	key.base = idx.canonicalBase(key.base)
	if key.base == nil || key.field == "" {
		return
	}
	if idx.fields[key] == nil {
		idx.fields[key] = map[channelSource]bool{}
	}
	for src := range srcs {
		idx.fields[key][src] = true
	}
}

func (idx *channelSourceIndex) sourcesForField(base types.Object, field string) map[channelSource]bool {
	base = idx.canonicalBase(base)
	if base == nil || field == "" {
		return nil
	}
	key := channelFieldKey{base: base, field: field}
	if srcs := idx.fields[key]; len(srcs) > 0 {
		return copyChannelSources(srcs)
	}
	return map[channelSource]bool{{base: base, field: field}: true}
}

// sourcesForExpr resolves the channel value denoted by a simple identifier,
// explicit local field-selector path, or constant index into a local fixed-size
// array. Unknown/complex expressions return no source, which withholds LL1005
// rather than manufacturing a correlation.
func (idx *channelSourceIndex) sourcesForExpr(expr ast.Expr, info *types.Info) map[channelSource]bool {
	switch x := unparenExpr(expr).(type) {
	case *ast.Ident:
		obj := info.ObjectOf(x)
		if obj == nil || obj.Type() == nil {
			return nil
		}
		if _, ok := obj.Type().Underlying().(*types.Chan); !ok {
			return nil
		}
		if srcs := idx.vars[obj]; len(srcs) > 0 {
			return copyChannelSources(srcs)
		}
		return map[channelSource]bool{{obj: obj}: true}
	case *ast.SelectorExpr:
		sel := info.Selections[x]
		if sel == nil || sel.Kind() != types.FieldVal {
			return nil
		}
		if _, ok := sel.Obj().Type().Underlying().(*types.Chan); !ok {
			return nil
		}
		base, path, ok := localStoragePath(x, info)
		if !ok || base == nil || path == "" {
			return nil
		}
		return idx.sourcesForField(base, path)
	case *ast.IndexExpr:
		t := info.TypeOf(x)
		if t == nil {
			return nil
		}
		if _, ok := t.Underlying().(*types.Chan); !ok {
			return nil
		}
		base, path, ok := localStoragePath(x, info)
		if !ok || base == nil || path == "" {
			return nil
		}
		return idx.sourcesForField(base, path)
	default:
		return nil
	}
}

func channelFieldNameAt(info *types.Info, lit *ast.CompositeLit, i int) string {
	if lit == nil {
		return ""
	}
	t := info.TypeOf(lit)
	if t == nil {
		return ""
	}
	st, _ := deref(t).Underlying().(*types.Struct)
	if st == nil || i < 0 || i >= st.NumFields() {
		return ""
	}
	return st.Field(i).Name()
}

// buildChannelSourceIndex performs one source-order pass over the owner body.
// It tracks aliases such as alias := stop, explicit field/array-element stores
// such as svc.worker.stop = stop or stops[0] = stop, keyed/unkeyed nested
// literals, and whole-value local struct/fixed-array copies.
func (b *builder) buildChannelSourceIndex(body *ast.BlockStmt) *channelSourceIndex {
	idx := newChannelSourceIndex(stableStructuredPointerAliases(body, b.in.Info))
	if body == nil {
		return idx
	}
	composite := func(expr ast.Expr) *ast.CompositeLit {
		e := unparenExpr(expr)
		if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
			e = unparenExpr(u.X)
		}
		lit, _ := e.(*ast.CompositeLit)
		return lit
	}
	seedVar := func(obj types.Object, rhs ast.Expr) {
		if obj == nil || obj.Type() == nil {
			return
		}
		if _, ok := obj.Type().Underlying().(*types.Chan); !ok {
			return
		}
		srcs := idx.sourcesForExpr(rhs, b.in.Info)
		if len(srcs) == 0 {
			// make(chan T), receive expressions, or another unsupported producer:
			// the local binding itself is still a stable source identity.
			srcs = map[channelSource]bool{{obj: obj}: true}
		}
		idx.addVar(obj, srcs)
	}
	seedField := func(base types.Object, field string, rhs ast.Expr) {
		if base == nil || field == "" {
			return
		}
		srcs := idx.sourcesForExpr(rhs, b.in.Info)
		if len(srcs) == 0 {
			srcs = map[channelSource]bool{{base: base, field: field}: true}
		}
		idx.addField(channelFieldKey{base: base, field: field}, srcs)
	}
	var seedComposite func(base types.Object, prefix string, lit *ast.CompositeLit)
	seedComposite = func(base types.Object, prefix string, lit *ast.CompositeLit) {
		if base == nil || lit == nil {
			return
		}
		t := b.in.Info.TypeOf(lit)
		if t == nil {
			return
		}
		under := deref(t).Underlying()
		for i, elt := range lit.Elts {
			field := ""
			arrayIndex := int64(i)
			var value ast.Expr
			switch e := elt.(type) {
			case *ast.KeyValueExpr:
				switch under.(type) {
				case *types.Struct:
					id, _ := e.Key.(*ast.Ident)
					if id != nil {
						field = id.Name
					}
				case *types.Array:
					idx, ok := constantArrayIndex(e.Key, b.in.Info)
					if !ok {
						continue
					}
					arrayIndex = idx
				}
				value = e.Value
			case ast.Expr:
				value = e
			}
			if value == nil {
				continue
			}
			var path string
			switch under.(type) {
			case *types.Struct:
				if field == "" {
					field = channelFieldNameAt(b.in.Info, lit, i)
				}
				if field == "" {
					continue
				}
				path = joinFieldPath(prefix, field)
			case *types.Array:
				path = joinIndexPath(prefix, arrayIndex)
			default:
				// Slices/maps deliberately remain outside this bounded local
				// storage model because their aliasing semantics are dynamic.
				continue
			}
			selectionType := b.in.Info.TypeOf(value)
			if selectionType != nil {
				if _, ok := selectionType.Underlying().(*types.Chan); ok {
					seedField(base, path, value)
				}
			}
			if nested := composite(value); nested != nil {
				seedComposite(base, path, nested)
			}
		}
	}
	copyStructured := func(dst, src types.Object) {
		if dst == nil || src == nil {
			return
		}
		dst = idx.canonicalBase(dst)
		src = idx.canonicalBase(src)
		for key, vals := range idx.fields {
			if key.base != src {
				continue
			}
			idx.addField(channelFieldKey{base: dst, field: key.field}, vals)
		}
	}

	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if i >= len(x.Rhs) {
					continue
				}
				rhs := x.Rhs[i]
				if lt := b.in.Info.TypeOf(lhs); lt != nil {
					if _, ok := lt.Underlying().(*types.Chan); ok {
						if base, path, ok := localStoragePath(lhs, b.in.Info); ok && path != "" {
							seedField(base, path, rhs)
							continue
						}
					}
				}
				if _, ok := unparenExpr(lhs).(*ast.SelectorExpr); ok {
					continue
				}
				base := identObject(lhs, b.in.Info)
				if base == nil {
					continue
				}
				if _, ok := base.Type().Underlying().(*types.Chan); ok {
					seedVar(base, rhs)
					continue
				}
				if lit := composite(rhs); lit != nil {
					seedComposite(base, "", lit)
					continue
				}
				copyStructured(base, identObject(rhs, b.in.Info))
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i >= len(x.Values) {
					continue
				}
				base := b.in.Info.Defs[name]
				if base == nil {
					continue
				}
				rhs := x.Values[i]
				if _, ok := base.Type().Underlying().(*types.Chan); ok {
					seedVar(base, rhs)
					continue
				}
				if lit := composite(rhs); lit != nil {
					seedComposite(base, "", lit)
					continue
				}
				copyStructured(base, identObject(rhs, b.in.Info))
			}
		}
		return true
	})
	return idx
}

// channelFieldsUsedByParam reports explicit channel storage paths of a visible
// same-package worker parameter that participate in a close-dependent
// termination shape. Paths may contain field selectors and constant indices
// into fixed-size arrays.
func (b *builder) channelFieldsUsedByParam(fn *types.Func, index int) map[string]bool {
	out := map[string]bool{}
	decl := b.funcs[fn]
	if decl == nil || decl.Body == nil {
		return out
	}
	param := paramObjectAtIndex(b.in.Info, decl, index)
	if param == nil {
		return out
	}
	aliases := stableStructuredPointerAliases(decl.Body, b.in.Info)
	paramRoot := canonicalStorageBase(param, aliases)
	fieldOf := func(expr ast.Expr) string {
		t := b.in.Info.TypeOf(expr)
		if t == nil {
			return ""
		}
		ch, ok := t.Underlying().(*types.Chan)
		if !ok || ch.Dir() == types.SendOnly {
			return ""
		}
		base, path, ok := localStoragePath(expr, b.in.Info)
		if !ok || canonicalStorageBase(base, aliases) != paramRoot || path == "" {
			return ""
		}
		return path
	}
	b.inspect(decl.Body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.RangeStmt:
			if field := fieldOf(x.X); field != "" {
				out[field] = true
			}
		case *ast.CommClause:
			if x.Comm != nil && statementsContainReturn(x.Body) {
				if expr := receivedExpr(x.Comm); expr != nil {
					if field := fieldOf(expr); field != "" {
						out[field] = true
					}
				}
			}
		case *ast.CallExpr:
			callee := b.resolveCalleeFunc(x.Fun)
			if callee == nil || b.funcs[callee] == nil {
				break
			}
			for i, arg := range x.Args {
				if b.channelParamIsReceived(callee, i) {
					if field := fieldOf(arg); field != "" {
						out[field] = true
					}
				}
			}
		}
		return true
	})
	return out
}

// workerStopChannels returns channel objects that this group's workers
// demonstrably depend on closing to terminate. Closing such a channel is a
// recognized stop signal for LL1005. Merely passing, sending, or doing an
// ordinary data receive does not establish the relation: the worker must range
// over the channel or return from a select receive branch, directly or through
// a statically resolved visible same-package helper; named workers may establish
// the same relation through the corresponding channel parameter or explicit
// local channel-field path.
func (b *builder) workerStopChannels(gr *groupState, body *ast.BlockStmt, channels *channelSourceIndex) map[channelSource]bool {
	used := map[channelSource]bool{}
	addReceives := func(root ast.Node) {
		b.inspect(root, func(n ast.Node) bool {
			if n == nil {
				return true
			}
			if lit, ok := n.(*ast.FuncLit); ok && lit != root {
				return false
			}
			switch x := n.(type) {
			case *ast.RangeStmt:
				for src := range channels.sourcesForExpr(x.X, b.in.Info) {
					used[src] = true
				}
			case *ast.CommClause:
				if x.Comm == nil || !statementsContainReturn(x.Body) {
					return true
				}
				if expr := receivedExpr(x.Comm); expr != nil {
					for src := range channels.sourcesForExpr(expr, b.in.Info) {
						used[src] = true
					}
				}
			case *ast.CallExpr:
				callee := b.resolveCalleeFunc(x.Fun)
				if callee == nil || b.funcs[callee] == nil {
					break
				}
				for i, arg := range x.Args {
					if !b.channelParamIsReceived(callee, i) {
						continue
					}
					for src := range channels.sourcesForExpr(arg, b.in.Info) {
						used[src] = true
					}
				}
			}
			return true
		})
	}
	b.inspect(body, func(n ast.Node) bool {
		gs, ok := n.(*ast.GoStmt)
		if !ok {
			return true
		}
		if lit, ok := gs.Call.Fun.(*ast.FuncLit); ok {
			if bodyCallsMethodOn(lit.Body, gr.obj, "Done", b.in.Info) {
				addReceives(lit.Body)
			}
			return true
		}
		if b.calleeDoneEffect(gs.Call, gr.obj).Has(model.EffectMay) {
			fn, _ := calledObject(gs.Call.Fun, b.in.Info).(*types.Func)
			if fn == nil {
				return true
			}
			for i, arg := range gs.Call.Args {
				if b.channelParamIsReceived(fn, i) {
					for src := range channels.sourcesForExpr(arg, b.in.Info) {
						used[src] = true
					}
				}
				base, prefix, ok := localFieldPath(arg, b.in.Info)
				if !ok || base == nil {
					continue
				}
				for field := range b.channelFieldsUsedByParam(fn, i) {
					for src := range channels.sourcesForField(base, joinStoragePath(prefix, field)) {
						used[src] = true
					}
				}
			}
		}
		return true
	})
	for _, call := range gr.startCalls {
		if selectorMethod(call.Fun) != "Go" {
			continue
		}
		for _, arg := range call.Args {
			if lit, ok := arg.(*ast.FuncLit); ok {
				addReceives(lit.Body)
			}
		}
	}
	return used
}

func isRecvChannelObject(obj types.Object) bool {
	if obj == nil || obj.Type() == nil {
		return false
	}
	ch, ok := obj.Type().Underlying().(*types.Chan)
	return ok && ch.Dir() != types.SendOnly
}

// channelParamIsReceived reports whether a visible same-package worker body
// has a close-dependent termination shape on parameter index: a range over
// the channel, a select receive whose clause returns, or a direct call to a
// visible same-package helper whose corresponding channel parameter has such a
// shape. The summary is memoized and recursion cycles conservatively resolve
// to false rather than guessing.
func (b *builder) channelParamIsReceived(fn *types.Func, index int) bool {
	if fn == nil || index < 0 {
		return false
	}
	if b.channelParamReceiveMemo == nil {
		b.channelParamReceiveMemo = map[channelParamKey]uint8{}
	}
	key := channelParamKey{fn: fn, index: index}
	switch b.channelParamReceiveMemo[key] {
	case 1, 2:
		return false
	case 3:
		return true
	}
	b.channelParamReceiveMemo[key] = 1
	found := b.channelParamIsReceivedUncached(fn, index)
	if found {
		b.channelParamReceiveMemo[key] = 3
	} else {
		b.channelParamReceiveMemo[key] = 2
	}
	return found
}

func (b *builder) channelParamIsReceivedUncached(fn *types.Func, index int) bool {
	decl := b.funcs[fn]
	if decl == nil || decl.Body == nil {
		return false
	}
	param := paramObjectAtIndex(b.in.Info, decl, index)
	if !isRecvChannelObject(param) {
		return false
	}
	found := false
	b.inspect(decl.Body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.RangeStmt:
			if identObject(x.X, b.in.Info) == param {
				found = true
			}
		case *ast.CommClause:
			if x.Comm != nil && statementsContainReturn(x.Body) {
				if expr := receivedExpr(x.Comm); expr != nil && identObject(expr, b.in.Info) == param {
					found = true
				}
			}
		case *ast.CallExpr:
			callee := b.resolveCalleeFunc(x.Fun)
			if callee == nil || b.funcs[callee] == nil {
				break
			}
			for i, arg := range x.Args {
				if identObject(arg, b.in.Info) == param && b.channelParamIsReceived(callee, i) {
					found = true
					break
				}
			}
		}
		return !found
	})
	return found
}

// channelParamMustClose reports whether a visible same-package helper closes
// parameter index on every normal return path. Direct close(param) calls and
// calls to other must-close helpers are treated as discharge sites. This is a
// must summary (unlike the receive summary above): conditional close helpers
// are deliberately not promoted to owner-side stop signals, because doing so
// could manufacture LL1005 when the helper returns without closing the
// channel.
func (b *builder) channelParamMustClose(fn *types.Func, index int) bool {
	if fn == nil || index < 0 {
		return false
	}
	if b.channelParamCloseMemo == nil {
		b.channelParamCloseMemo = map[channelParamKey]uint8{}
	}
	key := channelParamKey{fn: fn, index: index}
	switch b.channelParamCloseMemo[key] {
	case 1, 2:
		return false
	case 3:
		return true
	}
	b.channelParamCloseMemo[key] = 1
	found := b.channelParamMustCloseUncached(fn, index)
	if found {
		b.channelParamCloseMemo[key] = 3
	} else {
		b.channelParamCloseMemo[key] = 2
	}
	return found
}

func (b *builder) channelParamMustCloseUncached(fn *types.Func, index int) bool {
	decl := b.funcs[fn]
	if decl == nil || decl.Body == nil {
		return false
	}
	param := paramObjectAtIndex(b.in.Info, decl, index)
	if param == nil || param.Type() == nil {
		return false
	}
	ch, ok := param.Type().Underlying().(*types.Chan)
	if !ok || ch.Dir() == types.RecvOnly {
		return false
	}
	var discharges []*ast.CallExpr
	b.inspect(decl.Body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if len(call.Args) == 1 {
			if id, ok := call.Fun.(*ast.Ident); ok {
				if builtin, ok := b.in.Info.ObjectOf(id).(*types.Builtin); ok && builtin.Name() == "close" && identObject(call.Args[0], b.in.Info) == param {
					discharges = append(discharges, call)
					return true
				}
			}
		}
		callee := b.resolveCalleeFunc(call.Fun)
		if callee == nil || b.funcs[callee] == nil {
			return true
		}
		for i, arg := range call.Args {
			if identObject(arg, b.in.Info) == param && b.channelParamMustClose(callee, i) {
				discharges = append(discharges, call)
				break
			}
		}
		return true
	})
	if len(discharges) == 0 || b.cancelled() {
		return false
	}
	name := fn.FullName()
	g, sites, err := b.structuralCFG(name, decl.Body)
	if err != nil {
		b.err = err
		return false
	}
	plain, deferred := splitDeferred(discharges, deferredCallSet(decl.Body), sites)
	origin := []flowgraph.CallSite{{Block: g.Entry, Index: -1}}
	bypassed, known := liveExitReachable(g, origin, plain, deferred, nil)
	return known && !bypassed
}

// closeCallsByChannel indexes owner-side stop calls for channels: direct
// builtin close(ch), plus a call to a visible same-package helper whose
// corresponding channel parameter is proven to be closed on every normal
// return path. Calls nested inside function literals are excluded because they
// do not have the owner's execution semantics/call-site placement unless
// invocation effects are modeled separately. Conditional helpers are not
// indexed: channelParamMustClose deliberately requires a must-close summary.
func (b *builder) closeCallsByChannel(body *ast.BlockStmt, channels *channelSourceIndex) map[channelSource][]*ast.CallExpr {
	out := map[channelSource][]*ast.CallExpr{}
	add := func(call *ast.CallExpr, expr ast.Expr) {
		for src := range channels.sourcesForExpr(expr, b.in.Info) {
			out[src] = append(out[src], call)
		}
	}
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if len(call.Args) == 1 {
			if id, ok := call.Fun.(*ast.Ident); ok {
				if builtin, ok := b.in.Info.ObjectOf(id).(*types.Builtin); ok && builtin.Name() == "close" {
					add(call, call.Args[0])
					return true
				}
			}
		}
		callee := b.resolveCalleeFunc(call.Fun)
		if callee == nil || b.funcs[callee] == nil {
			return true
		}
		for i, arg := range call.Args {
			if b.channelParamMustClose(callee, i) {
				add(call, arg)
			}
		}
		return true
	})
	return out
}

// stopProvenAfterWait reports whether stop is guaranteed to be reached, on
// every path from g's entry, only after at least one of waitSites has
// already run. When stop shares a block with a wait site, this is decided
// directly by comparing in-block instruction index -- see
// flowgraph.CallSite's own doc comment for why that is both necessary and
// sufficient for that case, which model.CFG.ReachableAvoiding alone can't
// resolve (a block is that function's own avoid-set target, and a block
// can't avoid containing itself). Otherwise it falls back to
// ReachableAvoiding at block granularity: stop is proven-after iff its
// block cannot be reached from entry without passing through some wait
// site's own block first.
func stopProvenAfterWait(g *model.CFG, waitSites []flowgraph.CallSite, waitBlocks map[model.BlockID]bool, reachableAvoidingWaits map[model.BlockID]bool, stop flowgraph.CallSite) bool {
	if waitBlocks[stop.Block] {
		for _, w := range waitSites {
			if w.Block == stop.Block && w.Index < stop.Index {
				return true
			}
		}
		return false
	}
	return !reachableAvoidingWaits[stop.Block]
}

// computeOrdering fills in JoinedOnAllPaths and StopAfterWait for
// every local group in groups, and CalledOnAllPaths for every local cancel
// binding in cancels, using the owner function's own CFG and the call-site
// map internal/cfg.Build produced alongside it (Phase 3 completion,
// "join-before-owner-return" and "stop-before-wait",
// docs/cfg-migration-plan.md, later extended to the analogous cancel-call
// question). g may be nil (a function with no body to build a CFG from);
// every field is then left untouched at its safe default (JoinedOnAllPaths
// and CalledOnAllPaths nil, StopAfterWait at its zero value of false).
//
// CalledOnAllPaths reuses the exact same ReachableAvoiding primitive
// JoinedOnAllPaths already established, applied to a cancel binding's own
// callSites instead of a group's waitCallSites: it is computed only for a
// binding whose Called is already true (the flat "was it called anywhere"
// check LL1001 has always made, unchanged), and only refines that verdict
// downward on positive evidence of a bypassing path, exactly like
// JoinedOnAllPaths does for Joined -- never upward, and never from an
// inability to verify. This applies uniformly regardless of how a call site
// was credited (a direct call, one credited through a tracked struct field,
// or one credited through a same-package method call or function argument
// via followHandleMethod/followHandleArgument), since all of them record
// the crediting call's own node in this function's own body.
//
// StopAfterWait is delegated to computeStopOrdering, which relates each group
// to its own worker stop dependencies and stop calls rather than using a
// function-wide pool (audit finding F7). Direct context uses, contexts derived
// through known factories, explicit nested local context-field paths, and
// direct channel close for clear close-dependent worker termination shapes are supported.
// Deferred calls are compared by execution order at function return, not by
// the lexical point at which their defer statement was registered. Unknown
// correlation or a stop that cannot be placed in this function's CFG withholds
// LL1005 rather than guessing.
func (b *builder) computeOrdering(groups []*groupState, cancels []*cancelState, body *ast.BlockStmt, g *model.CFG, callSites map[*ast.CallExpr]flowgraph.CallSite) {
	if g == nil || (len(groups) == 0 && len(cancels) == 0) {
		return
	}
	deferredCalls := deferredCallSet(body)
	stopWrapperCalls := b.collectStopWrapperCalls(body)
	channels := b.buildChannelSourceIndex(body)
	closeCalls := b.closeCallsByChannel(body, channels)
	var joinGuards joinChannelGuards
	joinGuardsIndexed := false

	for _, c := range cancels {
		if !c.binding.Called {
			continue // LL1001 already fires on this; nothing further to establish
		}
		plainCalls, deferredCallSites := splitDeferred(c.callSites, deferredCalls, callSites)
		if len(plainCalls)+len(deferredCallSites) == 0 {
			if len(callSitesOf(c.mayCalls, callSites)) > 0 {
				// The only thing that can call it is a callee that cancels
				// on some of its own paths: the condition inside the
				// callee is not erased by passing the function to it
				// (audit finding F6), so there is no path on which the
				// call is known to happen.
				no := false
				c.binding.CalledOnAllPaths = &no
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "call-not-on-all-paths", Message: "the only consumer is a callee that calls it on some of its own paths, so no path is known to call it"})
			}
			continue // Called came from a shape with no call-site node recorded here (e.g. a variadic-spread element call)
		}
		// Checked from the acquisition, not from function entry: a path
		// that never created this cancel function owes no call (audit
		// finding F3).
		origins := callSitesOf([]*ast.CallExpr{c.acquireCall}, callSites)
		skip := b.errorBranchSkipper(body, c.errObj, c.acquireCall)
		bypassed, known := liveExitReachable(g, origins, plainCalls, deferredCallSites, skip)
		if !known {
			continue // acquisition not placeable in this CFG: leave unestablished, never guess
		}
		if skip != nil && !bypassed {
			// Say so when the error guard is what made the difference: it
			// rests on the factory's contract (no cancel to call when it
			// reports an error), which is assumed, not verified.
			if unguarded, _ := liveExitReachable(g, origins, plainCalls, deferredCallSites, nil); unguarded {
				c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "error-guard", Message: "paths on which the factory's error result is non-nil are not counted: the factory is assumed to create no cancel function to call when it reports an error", Span: ptrSpan(c.binding.Span)})
			}
		}
		onAllPaths := !bypassed
		c.binding.CalledOnAllPaths = &onAllPaths
		if !onAllPaths {
			c.binding.Evidence = append(c.binding.Evidence, model.Evidence{Kind: "call-not-on-all-paths", Message: "some path from this cancel function's creation to the function's return bypasses every call to it"})
		}
	}

	for _, gr := range groups {
		if !gr.group.Joined {
			continue // LL1003/LL1004 already fire on this; nothing further to establish
		}
		waitSites := callSitesOf(gr.waitCallSites, callSites)
		// A helper that joins the group on every path is a join at its
		// call for both the all-path question and stop-before-wait
		// ordering. The callee summary establishes the must-Wait effect;
		// the caller-side call node supplies the concrete CFG anchor.
		helperJoinSites := callSitesOf(gr.helperJoinCalls, callSites)
		// A configured join_wrapper is assumption-based about what the
		// callee does, but its caller-side control-flow position is exact.
		// Recording that site lets the owner's all-path and stop-ordering
		// checks verify when the assumed join is actually reached instead
		// of treating one wrapper call anywhere as an unconditional join.
		wrapperJoinSites := callSitesOf(gr.wrapperJoinCalls, callSites)
		joinSites := append(append(append([]flowgraph.CallSite(nil), waitSites...), helperJoinSites...), wrapperJoinSites...)
		if len(joinSites) == 0 {
			if len(callSitesOf(gr.mayJoinCalls, callSites)) > 0 {
				// Only a callee that joins on some of its own paths: its
				// condition is not erased (audit finding F6).
				no := false
				gr.group.JoinedOnAllPaths = &no
				gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "join-not-on-all-paths", Message: "the only join is a callee that waits on some of its own paths, so no path is known to join this group"})
			}
			continue // Joined was established, but no placeable direct/helper/wrapper join site is available in this CFG.
		}
		// The join obligation begins when worker accounting starts
		// (Add/Go), not at function entry: a path that never started a
		// worker has nothing to join (audit finding F3). Stop-before-wait
		// below still reasons from entry, which is a separate question.
		starts := callSitesOf(gr.startCalls, callSites)
		bypassed, known := liveExitReachable(g, starts, nil, joinSites, nil)
		if bypassed {
			if !joinGuardsIndexed {
				joinGuards = b.indexJoinChannelGuards(body, g)
				joinGuardsIndexed = true
			}
			if skip := joinGuards.skipNilEdges(starts); skip != nil {
				bypassed, _ = liveExitReachable(g, starts, nil, joinSites, skip)
			}
		}
		if known {
			onAllPaths := !bypassed
			gr.group.JoinedOnAllPaths = &onAllPaths
			if !onAllPaths {
				gr.group.Evidence = append(gr.group.Evidence, model.Evidence{Kind: "join-not-on-all-paths", Message: "some path from the point a worker is started to the function's return bypasses every recognized join site for this group"})
			}
		}
		if len(waitSites)+len(helperJoinSites)+len(wrapperJoinSites) == 0 {
			continue
		}
		b.computeStopOrdering(gr, cancels, stopWrapperCalls, closeCalls, channels, body, g, callSites, deferredCalls)
	}
}

func (b *builder) buildGoroutine(site ast.Node, call *ast.CallExpr, lit *ast.FuncLit, callerContexts map[types.Object]string, kind string) model.Goroutine {
	siteSpan := b.span(site)
	if lit == nil {
		lit, _ = call.Fun.(*ast.FuncLit)
	}
	if lit != nil {
		return b.analyzeLifecycleBody(lit.Body, callerContexts, kind, siteSpan)
	}

	obj, _ := calledObject(call.Fun, b.in.Info).(*types.Func)
	if obj == nil {
		return model.Goroutine{Span: siteSpan, Kind: kind, Evidence: []model.Evidence{{Kind: "unsupported", Message: "goroutine target body is not statically identifiable"}}}
	}
	if decl := b.funcs[obj]; decl != nil {
		if !b.analyzed[obj] {
			return model.Goroutine{Span: siteSpan, Kind: kind, Evidence: []model.Evidence{{Kind: "unsupported", Message: "same-package goroutine target lies beyond max_functions bound"}}}
		}
		g := b.functionSummary(obj, decl)
		g.Span = siteSpan
		g.Kind = kind
		g.Evidence = append(g.Evidence, model.Evidence{Kind: "direct-callee", Message: "same-package goroutine target inspected: " + obj.FullName(), Span: ptrSpan(b.span(decl))})
		return g
	}
	if b.in.LookupFunctionSummary != nil {
		if imported, ok := b.in.LookupFunctionSummary(obj); ok {
			g := cloneGoroutine(imported)
			g.Span = siteSpan
			g.Kind = kind
			// callerContexts intentionally is not merged into g.AvailableContexts:
			// it lists context parameters available at the call site in the
			// caller's own function, not parameters the cross-package callee
			// actually receives. The callee's signature is not inspected here,
			// so asserting a caller-side context as an "available cancellation
			// source" for a target whose parameters are unknown would be
			// ungrounded and could suggest a context the target never receives.
			g.Evidence = append(g.Evidence, model.Evidence{Kind: "cross-package-fact", Message: "versioned lifecycle fact imported for " + obj.FullName()})
			return g
		}
	}
	return model.Goroutine{Span: siteSpan, Kind: kind, Evidence: []model.Evidence{{Kind: "unsupported", Message: "goroutine target body is not locally available and no compatible fact was found"}}}
}

func (b *builder) functionSummary(obj *types.Func, decl *ast.FuncDecl) model.Goroutine {
	if summary, ok := b.summaries[obj]; ok {
		return cloneGoroutine(summary)
	}
	contexts := map[types.Object]string{}
	b.collectContextParams(decl.Type, contexts)
	summary := b.analyzeLifecycleBody(decl.Body, contexts, "function-body", b.span(decl.Body))
	b.summaries[obj] = cloneGoroutine(summary)
	return summary
}

func (b *builder) newLifecycleSummary(body *ast.BlockStmt, contexts map[types.Object]string, kind string, span model.Span, capture bool) model.Goroutine {
	g := model.Goroutine{Span: span, Kind: kind}
	if body == nil {
		g.Evidence = append(g.Evidence, model.Evidence{Kind: "unsupported", Message: "goroutine target body is not locally available"})
		return g
	}
	var used map[types.Object]struct{}
	if capture {
		used = objectsUsed(body, b.in.Info, true)
	}
	for obj, name := range contexts {
		if capture && hasObject(used, obj) {
			g.CapturedNames = append(g.CapturedNames, name)
		}
		g.AvailableContexts = append(g.AvailableContexts, name)
	}
	sort.Strings(g.CapturedNames)
	sort.Strings(g.AvailableContexts)
	return g
}

func (b *builder) analyzeLifecycleBody(body *ast.BlockStmt, contexts map[types.Object]string, kind string, span model.Span) model.Goroutine {
	g := b.newLifecycleSummary(body, contexts, kind, span, true)
	if body == nil {
		return g
	}
	g.CFG, _ = flowgraph.Build(kind, b.in.Fset, body, b.in.Info, b.trustedTerminator(contexts))
	labels := labeledLoops(body)
	b.inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		b.observeLifecycleNode(n, contexts, labels, &g)
		return true
	})
	return g
}

// labeledLoops maps each *ast.ForStmt in body that carries a Go label
// (e.g. "Loop: for { ... }") to that label's name, so a labeled break found
// deeper in the tree can be matched back to the specific loop it targets.
// Nested function literals are excluded: a label inside a closure cannot
// target a loop outside it under Go's own scoping rules.
func labeledLoops(body ast.Node) map[*ast.ForStmt]string {
	labels := map[*ast.ForStmt]string{}
	if body == nil {
		return labels
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if ls, ok := n.(*ast.LabeledStmt); ok {
			if forStmt, ok := ls.Stmt.(*ast.ForStmt); ok {
				labels[forStmt] = ls.Label.Name
			}
		}
		return true
	})
	return labels
}

// loopExitEvidence walks a single unconditional for-loop's own body for a
// recognized way out of it, scoped strictly to that loop. This replaces
// treating any break, return, channel range, or stop call anywhere in the
// enclosing goroutine body as evidence for every loop in it, regardless of
// whether the two are related.
//
// break is scoped to Go's own static target rules: an unlabeled break
// found inside a nested loop, switch, or select targets that construct,
// not this loop, so it is excluded unless it carries a label matching this
// loop's own label. return always exits the whole function regardless of
// nesting, so it counts wherever it is lexically found within this loop's
// body. A stop-wrapper call or a context passed to a called operation is
// treated the same way return is: an ordinary statement, not subject to
// break-target scoping, so any nesting depth within the loop counts.
//
// This is lexical containment plus Go's static break-target rules, not
// reachability analysis: it does not prove the identified path is
// reachable from every entry into the loop. See docs/limitations.md.
// trustedTerminator returns a predicate recognizing a call as a "trusted
// terminator" for CFG construction: a configured stop-wrapper call, or a
// call receiving one of contexts' tracked objects as an argument (context
// delegation). "Terminator" is shorthand for "trusted to be able to end
// the worker": internal/cfg models such a call as a branch (an extra edge
// to Exit alongside the ordinary continuation), never as the end of
// control flow, because the call may return normally. This is exactly the call-recognition loopExitEvidence
// already applies when collecting loop-scoped evidence, extracted into a
// form internal/cfg can consult without needing to know about config or
// tracked contexts itself -- internal/cfg only ever sees this predicate,
// never the config or contexts map it was built from.
func (b *builder) trustedTerminator(contexts map[types.Object]string) func(*ast.CallExpr) bool {
	return func(call *ast.CallExpr) bool {
		if b.hasWrapper(b.stopWrappers, b.callName(call)) {
			return true
		}
		args := objectsUsedInExpressions(call.Args, b.in.Info, true)
		for obj := range contexts {
			if hasObject(args, obj) {
				return true
			}
		}
		return false
	}
}

func (b *builder) loopExitEvidence(loop *ast.ForStmt, label string, contexts map[types.Object]string) (hasReturn, contextStop, channelStop, explicitStop bool, evidence []model.Evidence) {
	if loop.Body == nil {
		return
	}
	breakDepth := 0
	var breakable []bool
	b.inspect(loop.Body, func(n ast.Node) bool {
		if n == nil {
			if last := len(breakable) - 1; last >= 0 {
				if breakable[last] {
					breakDepth--
				}
				breakable = breakable[:last]
			}
			return true
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			breakable = append(breakable, false)
			return false
		case *ast.SelectStmt:
			breakable = append(breakable, true)
			breakDepth++
			var sub model.Goroutine
			b.inspectSelect(x, contexts, &sub)
			if sub.ContextStop {
				contextStop = true
			}
			if sub.ChannelStop {
				channelStop = true
			}
			evidence = append(evidence, sub.Evidence...)
			return true
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt:
			breakable = append(breakable, true)
			breakDepth++
			return true
		case *ast.ReturnStmt:
			hasReturn = true
			evidence = append(evidence, model.Evidence{Kind: "loop-exit", Message: "a return provides a loop exit", Span: ptrSpan(b.span(x))})
			breakable = append(breakable, false)
			return true
		case *ast.BranchStmt:
			if x.Tok == token.BREAK {
				targetsThisLoop := breakDepth == 0
				if x.Label != nil {
					targetsThisLoop = label != "" && x.Label.Name == label
				}
				if targetsThisLoop {
					hasReturn = true
					evidence = append(evidence, model.Evidence{Kind: "loop-exit", Message: "an explicit break provides a possible loop exit", Span: ptrSpan(b.span(x))})
				}
			}
			breakable = append(breakable, false)
			return true
		case *ast.CallExpr:
			callName := b.callName(x)
			if callName == "os.Exit" || callName == "runtime.Goexit" {
				explicitStop = true
				evidence = append(evidence, model.Evidence{Kind: "explicit-termination", Message: "non-returning termination operation: " + callName, Span: ptrSpan(b.span(x))})
			}
			if b.hasWrapper(b.stopWrappers, callName) {
				explicitStop = true
				evidence = append(evidence, model.Evidence{Kind: "configured-stop", Message: "configured stop operation: " + callName, Span: ptrSpan(b.span(x))})
			}
			args := objectsUsedInExpressions(x.Args, b.in.Info, true)
			for obj := range contexts {
				if hasObject(args, obj) {
					contextStop = true
					evidence = append(evidence, model.Evidence{Kind: "context-delegation", Message: "context is delegated to a called operation", Span: ptrSpan(b.span(x))})
					break
				}
			}
			breakable = append(breakable, false)
			return true
		default:
			breakable = append(breakable, false)
			return true
		}
	})
	return
}

func (b *builder) observeLifecycleNode(n ast.Node, contexts map[types.Object]string, labels map[*ast.ForStmt]string, g *model.Goroutine) {
	switch x := n.(type) {
	case *ast.ForStmt:
		if value, known := flowgraph.ConstantBool(x.Cond, b.in.Info); x.Cond == nil || known && value {
			g.InfiniteLoop = true
			g.Evidence = append(g.Evidence, model.Evidence{Kind: "infinite-loop", Message: "unconditional for loop", Span: ptrSpan(b.span(x))})
			hasReturn, contextStop, channelStop, explicitStop, loopEvidence := b.loopExitEvidence(x, labels[x], contexts)
			g.HasReturn = g.HasReturn || hasReturn
			g.ContextStop = g.ContextStop || contextStop
			g.ChannelStop = g.ChannelStop || channelStop
			g.ExplicitStop = g.ExplicitStop || explicitStop
			g.Evidence = append(g.Evidence, loopEvidence...)
		}
	}
}

func (b *builder) inspectSelect(sel *ast.SelectStmt, contexts map[types.Object]string, g *model.Goroutine) {
	for _, stmt := range sel.Body.List {
		clause, ok := stmt.(*ast.CommClause)
		if !ok || clause.Comm == nil || !statementsContainReturn(clause.Body) {
			continue
		}
		expr := receivedExpr(clause.Comm)
		if expr == nil {
			continue
		}
		if call, ok := expr.(*ast.CallExpr); ok && selectorMethod(call.Fun) == "Done" {
			if recv := selectorReceiverObject(call.Fun, b.in.Info); recv != nil {
				if _, ok := contexts[recv]; ok || isContextType(recv.Type(), b.contextInterface) {
					g.ContextStop = true
					g.Evidence = append(g.Evidence, model.Evidence{Kind: "context-select", Message: "select case returns after context cancellation", Span: ptrSpan(b.span(clause))})
					continue
				}
			}
		}
		if t := b.in.Info.TypeOf(expr); t != nil {
			if _, ok := t.Underlying().(*types.Chan); ok {
				g.ChannelStop = true
				g.Evidence = append(g.Evidence, model.Evidence{Kind: "channel-select", Message: "select case returns after a channel signal", Span: ptrSpan(b.span(clause))})
			}
		}
	}
}

func (b *builder) isConfigured(call *ast.CallExpr, set map[string]struct{}) bool {
	return b.hasWrapper(set, b.callName(call))
}

func (b *builder) hasWrapper(set map[string]struct{}, name string) bool {
	_, ok := set[name]
	return ok
}

func (b *builder) isContextFactory(name string) bool {
	switch name {
	case "context.WithCancel", "context.WithCancelCause", "context.WithDeadline", "context.WithDeadlineCause", "context.WithTimeout", "context.WithTimeoutCause":
		return true
	}
	return b.hasWrapper(b.contextFactories, name)
}

func (b *builder) callName(call *ast.CallExpr) string {
	if call == nil {
		return ""
	}
	obj := calledObject(call.Fun, b.in.Info)
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return ""
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		recv := deref(sig.Recv().Type())
		if named, ok := recv.(*types.Named); ok && named.Obj().Pkg() != nil {
			return named.Obj().Pkg().Path() + "." + named.Obj().Name() + "." + fn.Name()
		}
	}
	return fn.Pkg().Path() + "." + fn.Name()
}

func (b *builder) span(n ast.Node) model.Span {
	if n == nil {
		return model.Span{}
	}
	return spanPositions(b.in.Fset, n.Pos(), n.End())
}

func spanPositions(fset *token.FileSet, start, end token.Pos) model.Span {
	sp := fset.PositionFor(start, true)
	ep := fset.PositionFor(end, true)
	s := model.Span{File: filepath.Clean(sp.Filename), StartLine: sp.Line, StartColumn: sp.Column, EndLine: ep.Line, EndColumn: ep.Column}
	if file := fset.File(start); file != nil {
		s.StartOffset = file.Offset(start)
	}
	if file := fset.File(end); file != nil {
		s.EndOffset = file.Offset(end)
	}
	return s
}

func zeroWidthAtEnd(s model.Span) model.Span {
	s.StartLine, s.StartColumn, s.StartOffset = s.EndLine, s.EndColumn, s.EndOffset
	return s
}

func ptrSpan(s model.Span) *model.Span { return &s }

func isNamedResult(ft *ast.FuncType, obj types.Object, info *types.Info) bool {
	if ft == nil || ft.Results == nil || obj == nil {
		return false
	}
	for _, field := range ft.Results.List {
		for _, id := range field.Names {
			if info.Defs[id] == obj {
				return true
			}
		}
	}
	return false
}

func findContextInterface(pkg *types.Package) *types.Interface {
	seen := map[*types.Package]bool{}
	var visit func(*types.Package) *types.Interface
	visit = func(p *types.Package) *types.Interface {
		if p == nil || seen[p] {
			return nil
		}
		seen[p] = true
		if p.Path() == "context" {
			if obj := p.Scope().Lookup("Context"); obj != nil {
				if named, ok := obj.Type().(*types.Named); ok {
					if iface, ok := named.Underlying().(*types.Interface); ok {
						return iface.Complete()
					}
				}
			}
		}
		for _, imported := range p.Imports() {
			if iface := visit(imported); iface != nil {
				return iface
			}
		}
		return nil
	}
	return visit(pkg)
}

func isContextType(t types.Type, contextInterface *types.Interface) bool {
	if t == nil {
		return false
	}
	base := deref(t)
	if named, ok := base.(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context" {
		return true
	}
	if contextInterface == nil {
		return false
	}
	return types.Implements(t, contextInterface) || (base != t && types.Implements(base, contextInterface))
}

// fieldGroupKey identifies one group-typed field of one specific local
// variable -- e.g. (w, "a") for `w.a` where w is `var w struct{ a, b
// sync.WaitGroup }` -- the key fieldGroupObject memoizes a synthetic
// identity under. base is the field's own owning variable's types.Object,
// never the field's own (shared-per-type, not per-variable) *types.Var
// from the struct's own definition -- two different Workers-typed
// variables must never collide on the same identity.
type fieldGroupKey struct {
	base  types.Object
	field string
}

// fieldGroupObject returns the synthetic identity for base's own field
// named fieldName, of type fieldType, creating and memoizing one on first
// use so every later call for the same (base, field) pair -- whether from
// collectBindings' own eager scan or a later Add/Wait/Done call site --
// returns the identical pointer (see builder.fieldGroupObjects' own doc
// comment for why that identity, not just a value, is what's needed).
func (b *builder) fieldGroupObject(base types.Object, fieldName string, fieldType types.Type) *types.Var {
	key := fieldGroupKey{base: base, field: fieldName}
	if v, ok := b.fieldGroupObjects[key]; ok {
		return v
	}
	v := types.NewVar(base.Pos(), base.Pkg(), base.Name()+"."+fieldName, fieldType)
	b.fieldGroupObjects[key] = v
	b.fieldGroupOwners[v] = key
	return v
}

// markFieldGroupEscapes is the conservative safety net that makes
// synthetic field groups (fieldGroupObject) safe to track at all. Every
// other ownership-transfer mechanism in this file (observeEscapeAssignment,
// observeContainerEscape, observeReturn, argument passing, ...) recognizes
// a group by resolving an expression to a real types.Object, which a
// synthetic identity can never be for an expression like `&w.a` -- so
// without this, `waitFor(&w.a)` or `keep = &w.a` would each look like a
// group that starts workers and is never joined (a false LL1003), where
// before synthetic groups existed the field was simply invisible and
// silent. So for a synthetic group the rule is the opposite of every
// other tracked binding's: any use of the owning struct variable other
// than a recognized direct call (`w.f.Add/Go/Wait/Done(...)` on that
// group's own field, or an access to some unrelated field of w) is
// assumed to hand the group off somewhere this check does not follow,
// and marks it Escapes -- the same assume-transferred fallback used
// everywhere else, never a false finding. That covers passing or
// returning or storing w or &w or &w.f, copying w (`x := w`), calling a
// method on w (whose body might touch the field), and taking a field
// through embedding. A blank discard (`_ = w`) is inert, matching
// classifyFieldCaptureUse's own treatment of it.
func (b *builder) markFieldGroupEscapes(body ast.Node, groups []*groupState) {
	byBase := map[types.Object][]*groupState{}
	for _, g := range groups {
		v, ok := g.obj.(*types.Var)
		if !ok {
			continue
		}
		if key, ok := b.fieldGroupOwners[v]; ok {
			byBase[key.base] = append(byBase[key.base], g)
		}
	}
	if len(byBase) == 0 || body == nil {
		return
	}
	escape := func(g *groupState) {
		if !g.group.Escapes {
			g.group.Escapes = true
			g.group.Evidence = append(g.group.Evidence, model.Evidence{Kind: "field-group-escape", Message: "the struct holding this group, or the group's own field, is used in a way this check does not follow; assuming ownership is transferred"})
		}
	}
	var stack []ast.Node
	b.inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if id, ok := n.(*ast.Ident); ok {
			if gs, tracked := byBase[b.in.Info.Uses[id]]; tracked && b.in.Info.Uses[id] != nil {
				b.classifyFieldGroupBaseUse(stack, id, gs, escape)
			}
		}
		stack = append(stack, n)
		return true
	})
}

// classifyFieldGroupBaseUse decides what one occurrence of a synthetic
// field group's owning variable does to each of that variable's synthetic
// groups gs -- see markFieldGroupEscapes.
func (b *builder) classifyFieldGroupBaseUse(stack []ast.Node, id *ast.Ident, gs []*groupState, escape func(*groupState)) {
	escapeAll := func() {
		for _, g := range gs {
			escape(g)
		}
	}
	parent := ancestor(stack, 1)
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.X == ast.Expr(id) {
		selection := b.in.Info.Selections[sel]
		if selection == nil || selection.Kind() != types.FieldVal || len(selection.Index()) != 1 {
			escapeAll() // a method on the struct, or a field promoted through embedding
			return
		}
		for _, g := range gs {
			key := b.fieldGroupOwners[g.obj.(*types.Var)]
			if key.field != sel.Sel.Name {
				continue // an access to some other field of the same struct
			}
			outer, ok := ancestor(stack, 2).(*ast.SelectorExpr)
			call, isCall := ancestor(stack, 3).(*ast.CallExpr)
			if ok && outer.X == ast.Expr(sel) && isCall && call.Fun == ast.Expr(outer) {
				switch outer.Sel.Name {
				case "Add", "Go", "Wait", "Done":
					continue // a recognized direct call on this group's own field
				}
			}
			escape(g)
		}
		return
	}
	if as, ok := parent.(*ast.AssignStmt); ok {
		for i, rhs := range as.Rhs {
			if rhs == ast.Expr(id) && pairedLHSIsBlank(as, i) {
				return // `_ = w`
			}
		}
	}
	escapeAll()
}

// isOwnedGroupField reports whether a struct field of type t is a group
// the enclosing struct itself owns: a group *value* (`sync.WaitGroup`,
// `errgroup.Group`) lives inside the struct's own memory and can only be
// reached through it, whereas a *pointer* to a group can alias any other
// group at all -- including one this same function already tracks under
// its own, real identity (`h := &Handle{wg: &wg}` makes h.wg and wg the
// same group). Claiming a synthetic identity for a pointer field would
// double-count that group and, worse, report the synthetic copy as
// never joined whenever the real one is (a false LL1003), so only owned,
// value-typed fields qualify.
func isOwnedGroupField(t types.Type) bool {
	if _, isPtr := t.Underlying().(*types.Pointer); isPtr {
		return false
	}
	return groupKind(t) != ""
}

// structGroupFields returns every direct field of t (a struct type, or a
// pointer to one) that isOwnedGroupField -- the fields of `var w
// struct{ a, b sync.WaitGroup }` collectBindings scans to synthesize one
// groupState per field. A field promoted from an embedded struct is not
// visited: NumField/Field only enumerate t's own direct fields, matching
// how this file treats promoted methods elsewhere (never followed).
func structGroupFields(t types.Type) []*types.Var {
	st, ok := deref(t).Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	var fields []*types.Var
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if isOwnedGroupField(f.Type()) {
			fields = append(fields, f)
		}
	}
	return fields
}

// resolveGroupReceiver is selectorReceiverObject's own builder-aware
// extension, tried only where a group's Starts/Joined accounting itself
// is established (observeCall's own Add/Go/Wait handling): where the
// plain, unextended resolution finds nothing, this additionally
// recognizes `w.a.Method()` -- fun's own receiver (w.a) is itself a
// selector, on a plain local variable w, naming a direct field whose type
// looks like a group -- and returns fieldGroupObject's synthetic identity
// for it, the same one collectBindings already minted when it first saw
// w's own declaration.
//
// This is deliberately not a wholesale replacement of
// selectorReceiverObject at its other call sites (computeGroupBalances'
// own count-mismatch tally, computeGroupRoundBalances' own round
// splitting, and the stop-signal search these feed): those still use the
// plain, unextended function, so a group-typed struct field gets this
// file's original, pre-Phase-6 level of support -- Starts/Joined and
// LL1003 itself -- but not that later work's own further refinements
// (CountMismatch, UnjoinedRound, JoinedOnAllPaths/StopAfterWait ordering).
// This is a deliberate, narrower scope for this capability, not an
// oversight; see docs/limitations.md for why extending every one of those
// consistently was judged separately from getting the core gap (a
// group-typed struct field being invisible at all) closed.
func (b *builder) resolveGroupReceiver(fun ast.Expr) types.Object {
	if recv := selectorReceiverObject(fun, b.in.Info); recv != nil {
		return recv
	}
	outer, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	inner, ok := outer.X.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	baseID, ok := inner.X.(*ast.Ident)
	if !ok {
		return nil
	}
	baseObj := b.in.Info.Uses[baseID]
	if baseObj == nil {
		return nil
	}
	selection := b.in.Info.Selections[inner]
	if selection == nil || selection.Kind() != types.FieldVal || len(selection.Index()) != 1 {
		return nil // not a direct field of base's own type, or not a field at all
	}
	if !isOwnedGroupField(selection.Type()) {
		return nil
	}
	return b.fieldGroupObject(baseObj, inner.Sel.Name, selection.Type())
}

func groupKind(t types.Type) string {
	t = deref(t)
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return ""
	}
	switch named.Obj().Pkg().Path() + "." + named.Obj().Name() {
	case "sync.WaitGroup":
		return "waitgroup"
	case "golang.org/x/sync/errgroup.Group":
		return "errgroup"
	default:
		return ""
	}
}

func deref(t types.Type) types.Type {
	if p, ok := t.(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

func calledObject(fun ast.Expr, info *types.Info) types.Object {
	var obj types.Object
	switch x := fun.(type) {
	case *ast.Ident:
		obj = info.ObjectOf(x)
	case *ast.SelectorExpr:
		if sel := info.Selections[x]; sel != nil {
			obj = sel.Obj()
		} else {
			obj = info.ObjectOf(x.Sel)
		}
	case *ast.IndexExpr:
		return calledObject(x.X, info)
	case *ast.IndexListExpr:
		return calledObject(x.X, info)
	case *ast.ParenExpr:
		return calledObject(x.X, info)
	default:
		return nil
	}

	// A selector on an instantiated generic receiver (for example
	// h.Drop where h has type Handler[int]) denotes an instantiated
	// *types.Func whose identity differs from the method declaration's
	// object. All interprocedural frontend tables and exported facts are
	// keyed by declaration objects, so keep call resolution in that same
	// identity space. Origin is the function itself for non-instantiated
	// functions and methods.
	if fn, ok := obj.(*types.Func); ok {
		return fn.Origin()
	}
	return obj
}

func selectorReceiverObject(fun ast.Expr, info *types.Info) types.Object {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	return identObject(sel.X, info)
}

func selectorMethod(fun ast.Expr) string {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	return sel.Sel.Name
}

// directlyTransferredObject returns the tracked object only when expr itself
// denotes that value for an ownership handoff. It deliberately does not walk
// into ordinary call arguments: a sent call result is a distinct value even
// when the call mentions a tracked cancel function. A one-argument type
// conversion preserves the value and is therefore transparent here.
func directlyTransferredObject(expr ast.Expr, info *types.Info) types.Object {
	switch x := expr.(type) {
	case *ast.Ident:
		return info.ObjectOf(x)
	case *ast.ParenExpr:
		return directlyTransferredObject(x.X, info)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return directlyTransferredObject(x.X, info)
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			if tv, ok := info.Types[x.Fun]; ok && tv.IsType() {
				return directlyTransferredObject(x.Args[0], info)
			}
		}
	}
	return nil
}

func identObject(expr ast.Expr, info *types.Info) types.Object {
	switch x := expr.(type) {
	case *ast.Ident:
		return info.ObjectOf(x)
	case *ast.ParenExpr:
		return identObject(x.X, info)
	case *ast.UnaryExpr:
		return identObject(x.X, info)
	default:
		return nil
	}
}

func objectsUsedInExpressions(exprs []ast.Expr, info *types.Info, skipFuncLits bool) map[types.Object]struct{} {
	out := map[types.Object]struct{}{}
	for _, expr := range exprs {
		for obj := range objectsUsed(expr, info, skipFuncLits) {
			out[obj] = struct{}{}
		}
	}
	return out
}

func objectsUsed(n ast.Node, info *types.Info, skipFuncLits bool) map[types.Object]struct{} {
	out := map[types.Object]struct{}{}
	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil {
			return true
		}
		if skipFuncLits {
			if _, ok := child.(*ast.FuncLit); ok {
				return false
			}
		}
		if id, ok := child.(*ast.Ident); ok {
			if obj := info.ObjectOf(id); obj != nil {
				out[obj] = struct{}{}
			}
		}
		return true
	})
	return out
}

func hasObject(set map[types.Object]struct{}, obj types.Object) bool {
	if obj == nil {
		return false
	}
	_, ok := set[obj]
	return ok
}

// firstStartTarget finds the first argument to a configured start-wrapper
// call that can represent a goroutine's entry point: either an inline
// function literal, or a reference whose static type is a function type
// (e.g. Launch(myWorker) where myWorker is a top-level declared function).
// A function literal is preferred over a function-typed reference when both
// are present, matching the argument priority the closure-only version of
// this check used. Whether a function-typed reference can actually be
// resolved to a specific declaration (as opposed to, say, a local variable
// or struct field of function type, which is not resolved) is decided by
// buildGoroutine itself, via the same calledObject resolution it already
// applies to `go` statements — this keeps both call sites conservative in
// exactly the same way rather than duplicating that decision here.
func firstStartTarget(args []ast.Expr, info *types.Info) ast.Expr {
	for _, arg := range args {
		if _, ok := arg.(*ast.FuncLit); ok {
			return arg
		}
	}
	for _, arg := range args {
		t := info.TypeOf(arg)
		if t == nil {
			continue
		}
		if _, ok := t.Underlying().(*types.Signature); ok {
			return arg
		}
	}
	return nil
}

func statementsContainReturn(stmts []ast.Stmt) bool {
	for _, stmt := range stmts {
		found := false
		ast.Inspect(stmt, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if _, ok := n.(*ast.ReturnStmt); ok {
				found = true
				return false
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

func receivedExpr(stmt ast.Stmt) ast.Expr {
	switch x := stmt.(type) {
	case *ast.ExprStmt:
		if u, ok := x.X.(*ast.UnaryExpr); ok && u.Op == token.ARROW {
			return u.X
		}
	case *ast.AssignStmt:
		for _, rhs := range x.Rhs {
			if u, ok := rhs.(*ast.UnaryExpr); ok && u.Op == token.ARROW {
				return u.X
			}
		}
	}
	return nil
}

func identifierNames(n ast.Node) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(n, func(child ast.Node) bool {
		if id, ok := child.(*ast.Ident); ok {
			out[id.Name] = true
		}
		return true
	})
	return out
}

func uniqueName(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		name := fmt.Sprintf("%s%d", base, i)
		if !used[name] {
			return name
		}
	}
}

func stringSet(list []string) map[string]struct{} {
	out := make(map[string]struct{}, len(list))
	for _, item := range list {
		out[item] = struct{}{}
	}
	return out
}

func cloneGoroutine(g model.Goroutine) model.Goroutine {
	g.AvailableContexts = append([]string(nil), g.AvailableContexts...)
	g.CapturedNames = append([]string(nil), g.CapturedNames...)
	g.Evidence = append([]model.Evidence(nil), g.Evidence...)
	return g
}

func appendUnique(list []string, value string) []string {
	for _, item := range list {
		if item == value {
			return list
		}
	}
	return append(list, value)
}

// indexSource records all launch sites and impossible constant branches once.
// Unreachable literals retain stable unit identities without reviving effects.
func (b *builder) indexSource(root ast.Node) {
	var deadStack []bool
	ast.Inspect(root, func(n ast.Node) bool {
		if b.cancelled() {
			return false
		}
		if n == nil {
			deadStack = deadStack[:len(deadStack)-1]
			return true
		}
		dead := b.constantDead[n] || len(deadStack) > 0 && deadStack[len(deadStack)-1]
		deadStack = append(deadStack, dead)
		markDead := func(node ast.Node) {
			if node == nil {
				return
			}
			if b.constantDead == nil {
				b.constantDead = make(map[ast.Node]bool)
			}
			b.constantDead[node] = true
		}
		switch x := n.(type) {
		case *ast.GoStmt:
			b.asyncCalls[x.Call] = true
		case *ast.FuncLit:
			if dead {
				markDead(x.Body)
			}
		case *ast.IfStmt:
			if value, known := flowgraph.ConstantBool(x.Cond, b.in.Info); known {
				if value {
					markDead(x.Else)
				} else {
					markDead(x.Body)
				}
			}
		case *ast.ForStmt:
			if value, known := flowgraph.ConstantBool(x.Cond, b.in.Info); known && !value {
				markDead(x.Body)
				markDead(x.Post)
			}
		}
		return true
	})
}
