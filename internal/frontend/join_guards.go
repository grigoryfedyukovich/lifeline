package frontend

import (
	"go/ast"
	"go/token"
	"go/types"

	flowgraph "github.com/gfedyukovich/lifeline/internal/cfg"
	"github.com/gfedyukovich/lifeline/internal/model"
)

type joinGuardRange struct{ start, end int }

type joinGuardEdge struct {
	span joinGuardRange
	kind model.EdgeKind
}

type joinChannelGuard struct {
	makeSite           flowgraph.CallSite
	reachedWithoutMake map[model.BlockID]bool
}

type joinChannelGuards map[joinGuardEdge]*joinChannelGuard

func joinGuardObject(info *types.Info, expr ast.Expr) types.Object {
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		return info.ObjectOf(id)
	}
	return nil
}

// indexJoinChannelGuards finds branches that test a stable local queue for
// nil. The fact is relative to a worker start, since some paths through the
// function may never allocate the queue or start a worker.
func (b *builder) indexJoinChannelGuards(body *ast.BlockStmt, g *model.CFG) joinChannelGuards {
	info := b.in.Info
	sourceRange := func(n ast.Node) joinGuardRange {
		return joinGuardRange{b.in.Fset.Position(n.Pos()).Offset, b.in.Fset.Position(n.End()).Offset}
	}
	type channelWrites struct {
		local, blocked   bool
		allocation, zero ast.Node
	}
	channels := map[types.Object]*channelWrites{}
	edges := map[joinGuardEdge]types.Object{}
	b.inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false // guards in another function are outside this CFG
		case *ast.IfStmt:
			cmp, ok := ast.Unparen(x.Cond).(*ast.BinaryExpr)
			if !ok || (cmp.Op != token.EQL && cmp.Op != token.NEQ) {
				break
			}
			left, right := joinGuardObject(info, cmp.X), joinGuardObject(info, cmp.Y)
			if _, ok := left.(*types.Nil); ok {
				left, right = right, left
			}
			v, isVar := left.(*types.Var)
			if _, isNil := right.(*types.Nil); !isVar || !isNil {
				break
			}
			if _, isChannel := v.Type().Underlying().(*types.Chan); !isChannel {
				break
			}
			if channels[v] == nil {
				channels[v] = &channelWrites{}
			}
			nilEdge := model.EdgeFalse
			if cmp.Op == token.EQL {
				nilEdge = model.EdgeTrue
			}
			edges[joinGuardEdge{sourceRange(x.Cond), nilEdge}] = v
		}
		return true
	})
	if len(edges) == 0 {
		return nil
	}

	block := func(expr ast.Expr) {
		if q := channels[joinGuardObject(info, expr)]; q != nil {
			q.blocked = true
		}
	}
	record := func(lhs ast.Expr, rhs ast.Expr, stmt ast.Node, zero bool) {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok {
			return
		}
		obj := info.ObjectOf(id)
		q := channels[obj]
		if q == nil || q.blocked {
			return
		}
		q.local = q.local || info.Defs[id] == obj
		if zero {
			q.zero = stmt // a var declaration can reset the value on re-entry
			return
		}
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok && q.allocation == nil {
			if builtin, ok := joinGuardObject(info, call.Fun).(*types.Builtin); ok && builtin.Name() == "make" {
				q.allocation = stmt
				return
			}
		}
		q.blocked = true
	}
	// Include writes and address-taking in nested closures. Without a
	// points-to proof, either can invalidate a fact about the owner's queue.
	b.inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
				record(x.Lhs[0], x.Rhs[0], x, false)
			} else {
				for _, lhs := range x.Lhs {
					block(lhs)
				}
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				if len(x.Values) == 0 {
					record(id, nil, x, true)
				} else if len(x.Names) == 1 && len(x.Values) == 1 {
					record(id, x.Values[0], x, false)
				} else {
					block(id)
				}
			}
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN {
				block(x.Key)
				block(x.Value)
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				block(x.X)
			}
		}
		return true
	})

	// Use instruction positions so the assignment, rather than evaluation
	// of its RHS, must precede the start. This also locates zero declarations.
	sites := map[joinGuardRange]flowgraph.CallSite{}
	for _, block := range g.Blocks {
		for _, instr := range block.Instructions {
			if instr.Op == "assign" || instr.Op == "decl" {
				span := joinGuardRange{instr.Span.StartOffset, instr.Span.EndOffset}
				sites[span] = flowgraph.CallSite{Block: block.ID, Index: instr.Index}
			}
		}
	}
	proofs := map[types.Object]*joinChannelGuard{}
	for obj, q := range channels {
		if b.cancelled() {
			return nil
		}
		if !q.local || q.blocked || q.allocation == nil {
			continue
		}
		makeSite, ok := sites[sourceRange(q.allocation)]
		if !ok {
			continue
		}
		if q.zero != nil {
			zeroSite, ok := sites[sourceRange(q.zero)]
			if !ok || (zeroSite.Block == makeSite.Block && zeroSite.Index >= makeSite.Index) ||
				(zeroSite.Block != makeSite.Block && g.Reachable(makeSite.Block)[zeroSite.Block]) {
				continue // the declaration could reset the queue after make
			}
		}
		proofs[obj] = &joinChannelGuard{
			makeSite:           makeSite,
			reachedWithoutMake: g.ReachableAvoiding(g.Entry, map[model.BlockID]bool{makeSite.Block: true}),
		}
	}
	guards := joinChannelGuards{}
	for edge, obj := range edges {
		if proof := proofs[obj]; proof != nil {
			guards[edge] = proof
		}
	}
	return guards
}

func (guards joinChannelGuards) skipNilEdges(starts []flowgraph.CallSite) func(model.Edge) bool {
	if len(guards) == 0 || len(starts) == 0 {
		return nil
	}
	skip := map[joinGuardEdge]bool{}
	for edge, proof := range guards {
		established := true
		for _, start := range starts {
			if proof.reachedWithoutMake[start.Block] ||
				(start.Block == proof.makeSite.Block && start.Index <= proof.makeSite.Index) {
				established = false
				break
			}
		}
		if established {
			skip[edge] = true
		}
	}
	if len(skip) == 0 {
		return nil
	}
	return func(e model.Edge) bool {
		return skip[joinGuardEdge{joinGuardRange{e.Span.StartOffset, e.Span.EndOffset}, e.Kind}]
	}
}
