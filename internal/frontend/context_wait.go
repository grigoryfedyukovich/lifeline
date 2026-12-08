package frontend

import (
	"go/ast"
	"go/token"
	"go/types"

	flowgraph "github.com/gfedyukovich/lifeline/internal/cfg"
	"github.com/gfedyukovich/lifeline/internal/model"
)

type contextWaitLocation struct {
	start, end int
	edge       model.EdgeKind // empty for an instruction, set for a communication edge
}

// blockingContextPaths finds contexts whose Done channel must be received from
// before the body can complete. Merely polling or forwarding a context is not
// a dependency. For select, only the particular receive edge requires Done.
func (b *builder) blockingContextPaths(body *ast.BlockStmt, group types.Object, aliases map[types.Object]types.Object, helper func(*ast.CallExpr) []contextFieldKey) map[contextFieldKey]bool {
	loc := func(n ast.Node, kind model.EdgeKind) contextWaitLocation {
		return contextWaitLocation{b.in.Fset.Position(n.Pos()).Offset, b.in.Fset.Position(n.End()).Offset, kind}
	}
	marks := map[contextWaitLocation][]contextFieldKey{}
	markDone := func(n ast.Node, kind model.EdgeKind, channel ast.Expr) {
		call, ok := ast.Unparen(channel).(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Done" || !isContextType(b.in.Info.TypeOf(sel.X), b.contextInterface) {
			return
		}
		if base, field, ok := localFieldPath(sel.X, b.in.Info); ok {
			key := loc(n, kind)
			marks[key] = append(marks[key], contextFieldKey{canonicalStorageBase(base, aliases), field})
		}
	}
	markExpr := func(n ast.Node, expr ast.Expr) {
		switch x := ast.Unparen(expr).(type) {
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				markDone(n, "", x.X)
			}
		case *ast.CallExpr:
			if paths := helper(x); len(paths) > 0 {
				key := loc(n, "")
				marks[key] = append(marks[key], paths...)
			}
		}
	}
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ExprStmt:
			markExpr(x, x.X)
		case *ast.AssignStmt:
			for _, expr := range x.Rhs {
				markExpr(x, expr)
			}
		case *ast.ValueSpec:
			for _, expr := range x.Values {
				markExpr(x, expr)
			}
		case *ast.CommClause:
			if x.Comm != nil {
				markDone(x, model.EdgeCase, receivedExpr(x.Comm))
			}
			// The select communication is represented by the edge, not a
			// standalone receive in its source block. Walk only the case body.
			for _, stmt := range x.Body {
				b.inspect(stmt, visit)
			}
			return false
		case *ast.RangeStmt:
			markDone(x.X, model.EdgeTrue, x.X)
			markDone(x.X, model.EdgeFalse, x.X)
		}
		return true
	}
	b.inspect(body, visit)
	if len(marks) == 0 {
		return nil
	}
	g, sites, err := b.structuralCFG("context-wait", body)
	if err != nil {
		b.err = err
		return nil
	}
	reachable := g.Reachable(g.Entry)
	if !reachable[g.Exit] {
		return nil
	}
	var completions []flowgraph.CallSite
	if group != nil {
		deferred := deferredCallSet(body)
		for call, site := range sites {
			if deferred[call] || !reachable[site.Block] {
				continue
			}
			if selectorReceiverObject(call.Fun, b.in.Info) == group && selectorMethod(call.Fun) == "Done" ||
				b.calleeDoneEffect(call, group).Has(model.EffectMay) {
				completions = append(completions, site)
			}
		}
	}
	type barrier struct {
		first map[model.BlockID]int
		edges map[contextWaitLocation]bool
	}
	barriers := map[contextFieldKey]*barrier{}
	barrierFor := func(key contextFieldKey) *barrier {
		if barriers[key] == nil {
			barriers[key] = &barrier{map[model.BlockID]int{}, map[contextWaitLocation]bool{}}
		}
		return barriers[key]
	}
	for _, block := range g.Blocks {
		if !reachable[block.ID] {
			continue
		}
		for _, instr := range block.Instructions {
			// A panic/terminator is not a completed statement with a
			// preceding mandatory receive in our structural model.
			switch instr.Op {
			case "stmt", "assign", "decl", "call":
				for _, key := range marks[contextWaitLocation{instr.Span.StartOffset, instr.Span.EndOffset, ""}] {
					first := barrierFor(key).first
					if _, ok := first[block.ID]; !ok {
						first[block.ID] = instr.Index
					}
				}
			}
		}
		for _, edge := range block.Successors {
			key := contextWaitLocation{edge.Span.StartOffset, edge.Span.EndOffset, edge.Kind}
			for _, path := range marks[key] {
				barrierFor(path).edges[key] = true
			}
		}
	}
	out := map[contextFieldKey]bool{}
	for key, stops := range barriers {
		if b.cancelled() {
			return nil
		}
		blocks := make(map[model.BlockID]bool, len(stops.first))
		for id := range stops.first {
			blocks[id] = true
		}
		skip := func(e model.Edge) bool {
			return stops.edges[contextWaitLocation{e.Span.StartOffset, e.Span.EndOffset, e.Kind}]
		}
		reach := g.ReachableAvoidingEdges(g.Entry, blocks, skip)
		if reach[g.Exit] {
			continue
		}
		early := false
		for _, site := range completions {
			if reach[site.Block] {
				early = true
				break
			}
			if first, ok := stops.first[site.Block]; ok && site.Index <= first &&
				canEnterStopBlock(g, site.Block, reach, skip) {
				early = true
				break
			}
		}
		if !early {
			out[key] = true
		}
	}
	return out
}

// A blocked CFG block can still be entered and execute its prefix. This
// matters when Done() occurs in the same block as a later receive.
func canEnterStopBlock(g *model.CFG, block model.BlockID, reach map[model.BlockID]bool, skip func(model.Edge) bool) bool {
	if block == g.Entry {
		return true
	}
	for _, pred := range g.Blocks[block].Predecessors {
		if !reach[pred] {
			continue
		}
		for _, edge := range g.Blocks[pred].Successors {
			if edge.To == block && !skip(edge) {
				return true
			}
		}
	}
	return false
}

// contextWaitsViaCall maps a visible helper's blocking paths back to the
// caller. A non-nil root restricts the query to paths through one parameter.
func (b *builder) contextWaitsViaCall(call *ast.CallExpr, aliases map[types.Object]types.Object, root types.Object, lookup func(*types.Func, int) map[string]bool) []contextFieldKey {
	callee, _ := calledObject(call.Fun, b.in.Info).(*types.Func)
	if callee == nil || b.funcs[callee] == nil {
		return nil
	}
	var paths []contextFieldKey
	for i, arg := range call.Args {
		base, prefix, ok := localFieldPath(arg, b.in.Info)
		if !ok {
			continue
		}
		base = canonicalStorageBase(base, aliases)
		if root != nil && base != root {
			continue
		}
		for field := range lookup(callee, i) {
			paths = append(paths, contextFieldKey{base, joinFieldPath(prefix, field)})
		}
	}
	return paths
}
