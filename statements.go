// Statement completions as gopls makes them
// (golang.org/x/tools/gopls/internal/golang/completion, statements.go),
// BSD-3-Clause, Copyright The Go Authors. With placeholders off, as in
// gopls's default, only the append assignment applies: gopls offers the
// error check and the return of zero values with placeholders on.

package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
)

// selector queues the members of x in x.sel, as gopls's selector: the
// members of an imported package, or the fields and methods of x's type.
func (l *lexer) selector(c *checked, sel *ast.SelectorExpr) {
	l.inf.objChain = objChain(c.info, sel.X)
	if id, ok := sel.X.(*ast.Ident); ok {
		if pn, ok := c.info.Uses[id].(*types.PkgName); ok {
			sc := pn.Imported().Scope()
			for _, name := range sc.Names() {
				m := sc.Lookup(name)
				l.queue = append(l.queue, lexCand{obj: m, score: stdScore, addressable: isVarObj(m)})
			}
			return
		}
	}
	tv, ok := selectorX(c, sel.X)
	if !ok {
		return
	}
	l.methodsAndFields(tv.Type, tv.Addressable(), func(n lexCand) {
		l.queue = append(l.queue, n)
	})
}

// selectorX is the type and mode of x, also when the type check recorded
// none next to an unresolved selection.
func selectorX(c *checked, x ast.Expr) (types.TypeAndValue, bool) {
	if tv, ok := c.info.Types[x]; ok && tv.Type != nil {
		return tv, true
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	if err := types.CheckExpr(c.fset, c.pkg, x.Pos(), x, info); err != nil {
		return types.TypeAndValue{}, false
	}
	tv, ok := info.Types[x]
	return tv, ok && tv.Type != nil && tv.Type != types.Typ[types.Invalid]
}

// selectable reports whether x in x.sel names an imported package or has
// a type: the lexer completes its members.
func selectable(c *checked, x ast.Expr) bool {
	if id, ok := x.(*ast.Ident); ok {
		if _, ok := c.info.Uses[id].(*types.PkgName); ok {
			return true
		}
	}
	_, ok := selectorX(c, x)
	return ok
}

// statements adds gopls's addAssignAppend: "s = append(s, )" for "s = ap",
// and "items = append(items, )" when the best item at the start of a
// statement is a slice.
func (l *lexer) statements(c *checked, nodes []ast.Node, p token.Pos) {
	if !l.snip || len(nodes) < 3 {
		return
	}
	if _, ok := nodes[0].(*ast.Ident); !ok {
		return
	}
	var sliceText string
	needsLHS := false
	switch n := nodes[1].(type) {
	case *ast.AssignStmt:
		if l.m.Score("append") <= 0 {
			return
		}
		i := exprAtPos(p, n.Rhs)
		if i == len(n.Rhs) || i > len(n.Lhs)-1 {
			return
		}
		t := lhsType(c, n.Lhs[i])
		if t == nil {
			return
		}
		if _, ok := t.Underlying().(*types.Slice); !ok {
			return
		}
		sliceText = nodeText(c.fset, n.Lhs[i])
	case *ast.SelectorExpr:
		if _, ok := nodes[2].(*ast.ExprStmt); !ok {
			return
		}
		sliceText = nodeText(c.fset, n.X) + "."
		needsLHS = true
	case *ast.ExprStmt:
		needsLHS = true
	default:
		return
	}
	label, score := "", float64(highScore)
	if needsLHS {
		best := l.top()
		if best < 0 || !l.sliceAt[best] {
			return
		}
		score = l.items[best].score - 0.01
		name := l.items[best].it.Label
		sliceText += name
		label = name + " = "
	}
	l.items = append(l.items, lexItem{l.raw(label+"append("+sliceText+", )", ckFunction, "", snippetText(label)+"append("+snippetText(sliceText)+", ${1:})"), score})
}

// top is gopls's topCandidate: the index of the strictly best item so far,
// or -1 on a tie.
func (l *lexer) top() int {
	best, second := -1, -1
	for i := range l.items {
		if best < 0 || l.items[i].score > l.items[best].score {
			best = i
		} else if second < 0 || l.items[i].score > l.items[second].score {
			second = i
		}
	}
	if second >= 0 && l.items[second].score == l.items[best].score {
		return -1
	}
	return best
}
