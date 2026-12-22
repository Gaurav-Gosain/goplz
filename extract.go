package goplz

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"reflect"
	"strings"
	"unicode"

	"golang.org/x/tools/go/ast/astutil"
)

// extractVariables returns the refactor.extract.{constant,variable} actions
// and their -all forms for the expression the selection holds, in the order
// of gopls: one occurrence first, then all occurrences in the function.
func (s *server) extractVariables(uri, path string, rng lspRange, only []string) []codeAction {
	kinds := []string{"refactor.extract.constant", "refactor.extract.variable", "refactor.extract.constant-all", "refactor.extract.variable-all"}
	asked := false
	for _, k := range kinds {
		asked = asked || wants(only, k)
	}
	if !asked {
		return nil
	}
	r, ok := s.rewriteReqFor(uri, path, rng)
	if !ok || r.start == r.end {
		return nil
	}
	expr, ok := selectedExpr(&r)
	if !ok {
		return nil
	}
	tv, _ := r.tv(expr)
	constant := tv.Value != nil
	var out []codeAction
	if es, ok := extractVariable(&r, []ast.Expr{expr}); ok {
		kind, title := "refactor.extract.variable", "Extract variable"
		if constant {
			kind, title = "refactor.extract.constant", "Extract constant"
		}
		if wants(only, kind) {
			out = append(out, r.action(title, kind, es))
		}
	}
	kind := "refactor.extract.variable-all"
	if constant {
		kind = "refactor.extract.constant-all"
	}
	if !wants(only, kind) {
		return out
	}
	all, ok := sameExprs(&r, expr)
	if !ok || len(all) < 2 {
		return out
	}
	if es, ok := extractVariable(&r, all); ok {
		desc := r.src(all[0].Pos(), all[0].End())
		if len(desc) >= 40 || strings.Contains(desc, "\n") {
			desc = astutil.NodeDescription(all[0])
		}
		title := fmt.Sprintf("Extract %d occurrences of %s", len(all), desc)
		if constant {
			title = fmt.Sprintf("Extract %d occurrences of const expression: %s", len(all), desc)
		}
		out = append(out, r.action(title, kind, es))
	}
	return out
}

// selectedExpr is the expression that the selection holds, as gopls's
// Select finds it: the first node in the selection (whitespace around it
// does not count) must also end last. The expression must be a single value
// with a type: not a type, a builtin, a two-valued map index or type
// assertion, or a name that the type check records no type for (a
// declaration, a selected field or method, a struct literal key), and not
// part of an import or the left side of an assignment.
func selectedExpr(r *rewriteReq) (ast.Expr, bool) {
	path := enclosingRange(r.af, r.start, r.end)
	if len(path) == 0 {
		return nil, false
	}
	var first ast.Node
	ok := true
	ast.Inspect(path[len(path)-1], func(n ast.Node) bool {
		if n == nil || !ok {
			return false
		}
		if r.start <= n.Pos() && n.End() <= r.end {
			if first == nil {
				first = n
			} else if n.End() > first.End() {
				ok = false
			}
		}
		return true
	})
	expr, isExpr := first.(ast.Expr)
	if !ok || !isExpr {
		return nil, false
	}
	path = enclosingRange(r.af, expr.Pos(), expr.End())
	for len(path) > 1 && path[len(path)-1] != ast.Node(expr) {
		path = path[:len(path)-1] // (an inner node with the same range)
	}
	if len(path) < 2 || path[len(path)-1] != ast.Node(expr) {
		return nil, false
	}
	for _, n := range path {
		if _, ok := n.(*ast.ImportSpec); ok {
			return nil, false
		}
	}
	if !valueExpr(r, expr, path[len(path)-2]) || inLHS(expr, path[len(path)-2]) {
		return nil, false
	}
	return expr, true
}

// valueExpr reports whether the type check of gopls records e (with parent
// parent) as one value with a type.
func valueExpr(r *rewriteReq, e ast.Expr, parent ast.Node) bool {
	if id, ok := e.(*ast.Ident); ok {
		if _, def := r.c.info.Defs[id]; def {
			return false
		}
		if v, ok := r.c.info.Uses[id].(*types.Var); ok && v.IsField() {
			return false // a struct literal key
		}
		if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == id {
			return false
		}
	}
	tv, ok := r.tv(e)
	return ok && tv.IsValue() && tv.Type != nil && !tv.HasOk()
}

// inLHS reports whether e is assigned to or declared by its parent.
func inLHS(e ast.Expr, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.AssignStmt:
		for _, l := range p.Lhs {
			if l == e {
				return true
			}
		}
	case *ast.ValueSpec:
		for _, n := range p.Names {
			if n == e {
				return true
			}
		}
	}
	return false
}

// enclosingRange is the chain of nodes from the file down to the innermost
// node n with n.Pos() <= start and end <= n.End(), as
// [rewriteReq.enclosing] finds it.
func enclosingRange(af *ast.File, start, end token.Pos) []ast.Node {
	var path []ast.Node
	ast.Inspect(af, func(n ast.Node) bool {
		if n == nil || n.Pos() > start || end > n.End() {
			return false
		}
		if k := len(path); k > 0 && (n.Pos() < path[k-1].Pos() || n.End() > path[k-1].End()) {
			return false
		}
		path = append(path, n)
		return true
	})
	return path
}

// sameExprs returns the expressions of the function body around e that
// equal e, e among them, in source order. Two names are equal when they
// refer to the same object, or to objects that each expression declares
// with the same name. It is false outside a function declaration, or when
// one of them is on the left side of an assignment.
func sameExprs(r *rewriteReq, e ast.Expr) ([]ast.Expr, bool) {
	var fd *ast.FuncDecl
	for _, n := range enclosingRange(r.af, e.Pos(), e.End()) {
		if d, ok := n.(*ast.FuncDecl); ok {
			fd = d
		}
	}
	if fd == nil || fd.Body == nil {
		return nil, false
	}
	info := r.c.info
	var out []ast.Expr
	var parents []ast.Node
	ok := true
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if x, isExpr := n.(ast.Expr); isExpr && equalNodes(x, e, func(xi, yi *ast.Ident) bool {
			xo, yo := info.ObjectOf(xi), info.ObjectOf(yi)
			if xo != nil && nodeHas(x, xo.Pos()) && yo != nil && nodeHas(e, yo.Pos()) {
				return xi.Name == yi.Name
			}
			xu := info.Uses[xi]
			return xu != nil && xu == info.Uses[yi]
		}) {
			out = append(out, x)
			var p ast.Node = fd
			if len(stack) > 0 {
				p = stack[len(stack)-1]
			}
			parents = append(parents, p)
		}
		stack = append(stack, n)
		return true
	})
	for i, x := range out {
		if inLHS(x, parents[i]) {
			ok = false
		}
	}
	return out, ok
}

// nodeHas reports whether pos is in n, both ends included.
func nodeHas(n ast.Node, pos token.Pos) bool {
	return n != nil && n.Pos() <= pos && pos <= n.End()
}

// extractVariable is the edits of gopls's extractVariable for the
// occurrences es of one expression: a declaration of fresh names (newVar,
// newVar1, ... or newConst for a constant; one name per result of a call)
// before the first statement where every occurrence can see it, and each
// occurrence replaced by the names. It is false where gopls refuses: no
// statement to insert before, or a name the expression uses that the
// statement before which it would go declares in its init.
func extractVariable(r *rewriteReq, es []ast.Expr) ([]textEdit, bool) {
	info := r.c.info
	fileScope := info.Scopes[r.af]
	if fileScope == nil {
		return nil, false
	}
	e0 := es[0]
	tv, _ := r.tv(e0)
	constant := tv.Value != nil
	scopes := make([]*types.Scope, len(es))
	for i, e := range es {
		scopes[i] = fileScope.Innermost(e.Pos())
		if scopes[i] == nil {
			return nil, false
		}
	}
	taken := func(name string) bool {
		for _, s := range scopes {
			if s, _ := s.LookupParent(name, token.NoPos); s != nil {
				return true
			}
		}
		return false
	}
	base := "newVar"
	if constant {
		base = "newConst"
	}
	var names []string
	n := 1
	if tup, ok := tv.Type.(*types.Tuple); ok {
		if _, call := e0.(*ast.CallExpr); call {
			n = tup.Len()
		}
	}
	idx := 0
	for range n {
		var name string
		name, idx = freshName(idx, base, taken)
		names = append(names, name)
	}

	// The innermost scope that holds every occurrence.
	var common *types.Scope
	count := map[*types.Scope]int{}
outer:
	for _, sc := range scopes {
		for s := sc; s != nil; s = s.Parent() {
			count[s]++
			if count[s] == len(scopes) {
				common = s
				break outer
			}
		}
	}
	visible := enclosingRange(r.af, e0.Pos(), e0.End())
	for len(visible) > 1 && visible[len(visible)-1] != ast.Node(e0) {
		visible = visible[:len(visible)-1]
	}
	if common != scopes[0] {
		child := scopes[0]
		for p := child; p != nil && p != common; p = p.Parent() {
			child = p
		}
		visible = enclosingRange(r.af, child.Pos(), child.End())
	}
	objs := exprObjects(info, r.af, fileScope, e0)

	var fd *ast.FuncDecl
	for _, n := range visible {
		if d, ok := n.(*ast.FuncDecl); ok {
			fd = d
		}
	}
	var at token.Pos
	indent := "\n"
	stmtOK := false
	if fd != nil && fd.Body != nil && nodeHas(fd.Body, r.start) {
		pos, ok := stmtBefore(visible, objs)
		if !ok {
			return nil, false
		}
		at = pos
		indent = "\n" + r.indentation(pos)
		stmtOK = !constant
	} else {
		for _, n := range visible {
			switch n.(type) {
			case *ast.FuncDecl, *ast.GenDecl:
				if at == token.NoPos {
					at = n.Pos()
				}
			}
		}
	}
	var decl ast.Node
	if stmtOK {
		var lhs []ast.Expr
		for _, name := range names {
			lhs = append(lhs, ast.NewIdent(name))
		}
		decl = &ast.AssignStmt{Tok: token.DEFINE, Lhs: lhs, Rhs: []ast.Expr{e0}}
	} else {
		var ids []*ast.Ident
		for _, name := range names {
			ids = append(ids, ast.NewIdent(name))
		}
		tok := token.VAR
		if constant {
			tok = token.CONST
		}
		decl = &ast.GenDecl{Tok: tok, Specs: []ast.Spec{&ast.ValueSpec{Names: ids, Values: []ast.Expr{e0}}}}
	}
	var b bytes.Buffer
	if err := format.Node(&b, r.c.fset, decl); err != nil {
		return nil, false
	}
	edits := []textEdit{r.edit(at, at, strings.ReplaceAll(b.String(), "\n", indent)+indent)}
	for _, e := range es {
		edits = append(edits, r.edit(e.Pos(), e.End(), strings.Join(names, ", ")))
	}
	return edits, true
}

// freshName is gopls's generateName: base, or base with the first number
// from idx on that taken does not hold, and the next number to try.
func freshName(idx int, base string, taken func(string) bool) (string, int) {
	name := base
	if idx != 0 {
		name += fmt.Sprint(idx)
	}
	for taken(name) {
		idx++
		name = fmt.Sprintf("%s%d", base, idx)
	}
	return name, idx + 1
}

// exprObjects returns the objects that the names in e refer to, as gopls's
// collectFreeVars finds them for extractVariable: local objects declared in
// this file (not imports, nor objects of the file or package scope), and the
// objects that e itself declares. For x.y.z only x counts.
func exprObjects(info *types.Info, af *ast.File, fileScope *types.Scope, e ast.Expr) []types.Object {
	id := func(n *ast.Ident) types.Object {
		obj := info.Uses[n]
		if obj == nil {
			return info.Defs[n]
		}
		if obj.Name() == "_" {
			return nil
		}
		if _, ok := obj.(*types.PkgName); ok {
			return nil
		}
		if !(af.FileStart <= obj.Pos() && obj.Pos() <= af.FileEnd) {
			return nil
		}
		s := obj.Parent()
		if s == nil || s == fileScope || s == fileScope.Parent() {
			return nil
		}
		return obj
	}
	var objs []types.Object
	ast.Inspect(e, func(n ast.Node) bool {
		var obj types.Object
		switch n := n.(type) {
		case *ast.BranchStmt:
			return false
		case *ast.Ident:
			obj = id(n)
		case *ast.SelectorExpr:
			x := ast.Unparen(n.X)
			for {
				sx, ok := x.(*ast.SelectorExpr)
				if !ok {
					break
				}
				x = ast.Unparen(sx.X)
			}
			if xi, ok := x.(*ast.Ident); ok {
				if obj = id(xi); obj != nil {
					objs = append(objs, obj)
					return false
				}
			}
			return true
		}
		if obj != nil {
			objs = append(objs, obj)
		}
		return true
	})
	return objs
}

// stmtBefore is gopls's stmtToInsertVarBefore: the position of the
// statement before which the declaration goes, for the node at the end of
// path. It moves up to the head of an if-else chain or a switch, and out of
// the init or post statement of a for loop. It is false when the init of
// that if or switch declares one of objs.
func stmtBefore(path []ast.Node, objs []types.Object) (token.Pos, bool) {
	i := len(path) - 1
	for i >= 0 {
		if _, ok := path[i].(ast.Stmt); ok {
			break
		}
		i--
	}
	if i <= 0 {
		return token.NoPos, false
	}
	declares := func(s ast.Stmt) bool {
		if s == nil {
			return false
		}
		for _, o := range objs {
			if nodeHas(s, o.Pos()) {
				return true
			}
		}
		return false
	}
	// ifHead walks up from the if statement at path[j] through the else
	// branches to the head of the chain.
	ifHead := func(j int) (token.Pos, bool) {
		for j > 0 {
			p, ok := path[j-1].(*ast.IfStmt)
			if !ok || p.Else != path[j] {
				break
			}
			j--
			if declares(p.Init) {
				return token.NoPos, false
			}
		}
		return path[j].Pos(), true
	}
	switch st := path[i].(type) {
	case *ast.IfStmt:
		if declares(st.Init) {
			return token.NoPos, false
		}
		return ifHead(i)
	case *ast.CaseClause:
		for j := i - 1; j >= 0; j-- {
			var init ast.Stmt
			switch sw := path[j].(type) {
			case *ast.SwitchStmt:
				init = sw.Init
			case *ast.TypeSwitchStmt:
				init = sw.Init
			default:
				continue
			}
			if declares(init) {
				return token.NoPos, false
			}
			return path[j].Pos(), true
		}
	}
	switch p := path[i-1].(type) {
	case *ast.IfStmt:
		if declares(p.Init) {
			return token.NoPos, false
		}
		return ifHead(i - 1)
	case *ast.ForStmt:
		if path[i] == ast.Node(p.Init) || path[i] == ast.Node(p.Post) {
			return p.Pos(), true
		}
	case *ast.SwitchStmt:
		if declares(p.Init) {
			return token.NoPos, false
		}
		return p.Pos(), true
	case *ast.TypeSwitchStmt:
		if declares(p.Init) {
			return token.NoPos, false
		}
		return p.Pos(), true
	}
	return path[i].Pos(), true
}

// indentation is the white space at the start of the line of pos, up to pos.
func (r *rewriteReq) indentation(pos token.Pos) string {
	end := r.tf.Offset(pos)
	start := r.tf.Offset(r.tf.LineStart(r.tf.PositionFor(pos, false).Line))
	s := string(r.text[start:end])
	for i, c := range s {
		if !unicode.IsSpace(c) {
			return s[:i]
		}
	}
	return s
}

// equalNodes is the Equal of golang.org/x/tools/internal/astutil: x and y
// have the same structure, ignoring positions (except whether one is
// valid), objects, scopes and comments; same decides for two names.
func equalNodes(x, y ast.Node, same func(x, y *ast.Ident) bool) bool {
	if x == nil || y == nil {
		return x == y
	}
	return equalValues(reflect.ValueOf(x), reflect.ValueOf(y), same)
}

func equalValues(x, y reflect.Value, same func(x, y *ast.Ident) bool) bool {
	if x.Type() != y.Type() {
		return false
	}
	switch x.Kind() {
	case reflect.Pointer:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		switch t := x.Interface().(type) {
		case *ast.Object, *ast.Scope, *ast.CommentGroup:
			return true
		case *ast.Ident:
			return same(t, y.Interface().(*ast.Ident))
		}
		return equalValues(x.Elem(), y.Elem(), same)
	case reflect.Interface:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		return equalValues(x.Elem(), y.Elem(), same)
	case reflect.Struct:
		for i := range x.NumField() {
			xf, yf := x.Field(i), y.Field(i)
			if xp, ok := xf.Interface().(token.Pos); ok {
				if xp.IsValid() != yf.Interface().(token.Pos).IsValid() {
					return false
				}
			} else if !equalValues(xf, yf, same) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if x.IsNil() || y.IsNil() {
			return x.IsNil() == y.IsNil()
		}
		if x.Len() != y.Len() {
			return false
		}
		for i := range x.Len() {
			if !equalValues(x.Index(i), y.Index(i), same) {
				return false
			}
		}
		return true
	case reflect.String:
		return x.String() == y.String()
	case reflect.Bool:
		return x.Bool() == y.Bool()
	case reflect.Int:
		return x.Int() == y.Int()
	}
	return false
}
