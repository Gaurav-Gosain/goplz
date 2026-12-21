package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/tools/go/ast/astutil"
)

// Quick fixes that write missing code, as gopls offers them: create a
// variable or a function for an undefined name, declare the methods a type
// needs for an interface, and fill in missing return values.

// posRange is the protocol range of [start, end) in the file tf of text.
func posRange(text []byte, tf *token.File, start, end token.Pos) lspRange {
	sl, el := tf.PositionFor(start, false).Line-1, tf.PositionFor(end, false).Line-1
	return rangeOf(text, sl, tf.Offset(start)-offsetOf(text, sl, 0), el, tf.Offset(end)-offsetOf(text, el, 0))
}

// inExprAt reports whether rng is inside the expression that starts at
// the diagnostic d. A type error covers only the token at its position
// (diagAt), but its fix applies to the whole expression: the cursor on Tri
// in &Tri{} asks for the fix of the error at &.
func inExprAt(af *ast.File, tf *token.File, text []byte, d diag, rng lspRange) bool {
	off := offsetOf(text, d.Line, d.Col)
	if off >= len(text) || rng.Start.Line != rng.End.Line {
		return false
	}
	pos := tf.Pos(off)
	nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
	var e ast.Node
	for _, n := range nodes {
		if _, ok := n.(ast.Expr); !ok || n.Pos() != pos {
			break
		}
		e = n
	}
	if e == nil {
		return false
	}
	at := offsetOf(text, rng.Start.Line, byteCol(lineAt(text, rng.Start.Line), rng.Start.Character))
	end := offsetOf(text, rng.End.Line, byteCol(lineAt(text, rng.End.Line), rng.End.Character))
	return tf.Offset(e.Pos()) <= at && end <= tf.Offset(e.End())
}

// indentAt returns the white space at the start of the line of pos.
func indentAt(text []byte, tf *token.File, pos token.Pos) string {
	ls := lineAt(text, tf.PositionFor(pos, false).Line-1)
	n := 0
	for n < len(ls) && (ls[n] == ' ' || ls[n] == '\t') {
		n++
	}
	return string(ls[:n])
}

// validType returns t, or nil for no type or the invalid type.
func validType(t types.Type) types.Type {
	if t == nil || t == types.Typ[types.Invalid] {
		return nil
	}
	return t
}

// typeOf returns the type of e from the check, else from a check of e
// alone: the check may hold no types for package-level declarations.
func typeOf(c *checked, e ast.Expr) types.Type {
	if t := validType(c.info.TypeOf(e)); t != nil {
		return t
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	if types.CheckExpr(c.fset, c.pkg, e.Pos(), e, info) != nil {
		return nil
	}
	return validType(info.TypeOf(e))
}

// enclosingSig returns the signature of the innermost function in nodes.
func enclosingSig(c *checked, nodes []ast.Node) *types.Signature {
	for _, n := range nodes {
		switch f := n.(type) {
		case *ast.FuncLit:
			s, _ := typeOf(c, f.Type).(*types.Signature)
			return s
		case *ast.FuncDecl:
			if o := c.info.Defs[f.Name]; o != nil {
				s, _ := o.Type().(*types.Signature)
				return s
			}
			s, _ := typeOf(c, f.Type).(*types.Signature)
			return s
		}
	}
	return nil
}

// contextType returns the type that the place of e asks for: the other
// operand of a binary expression, the parameter of a call, the left side
// of an assignment, the type of a var spec, or the result of a return.
// nodes[i] is e; nil if the place does not tell.
func contextType(c *checked, nodes []ast.Node, i int) types.Type {
	if i+1 >= len(nodes) {
		return nil
	}
	e := nodes[i]
	switch p := nodes[i+1].(type) {
	case *ast.ParenExpr:
		return contextType(c, nodes, i+1)
	case *ast.BinaryExpr:
		if p.Op == token.SHL || p.Op == token.SHR || p.Op == token.LAND || p.Op == token.LOR {
			return nil
		}
		other := p.X
		if other == e {
			other = p.Y
		}
		if t := typeOf(c, other); t != nil {
			return types.Default(t)
		}
	case *ast.CallExpr:
		sig, ok := typeOf(c, p.Fun).(*types.Signature)
		if !ok || p.Fun == e {
			return nil
		}
		ps := sig.Params()
		for j, a := range p.Args {
			if a != e {
				continue
			}
			if sig.Variadic() && j >= ps.Len()-1 {
				t := ps.At(ps.Len() - 1).Type()
				if s, ok := t.(*types.Slice); ok && !p.Ellipsis.IsValid() {
					return s.Elem()
				}
				return t
			}
			if j < ps.Len() {
				return ps.At(j).Type()
			}
		}
	case *ast.AssignStmt:
		if p.Tok != token.ASSIGN || len(p.Lhs) != len(p.Rhs) {
			return nil
		}
		for j, r := range p.Rhs {
			if r != e {
				continue
			}
			l := p.Lhs[j]
			if id, ok := l.(*ast.Ident); ok {
				if id.Name == "_" {
					return nil
				}
				if o := c.info.Uses[id]; o != nil {
					return validType(o.Type())
				}
			}
			return typeOf(c, l)
		}
	case *ast.ValueSpec:
		if p.Type != nil {
			return typeOf(c, p.Type)
		}
	case *ast.ReturnStmt:
		sig := enclosingSig(c, nodes[i+1:])
		if sig == nil || len(p.Results) != sig.Results().Len() {
			return nil
		}
		for j, r := range p.Results {
			if r == e {
				return sig.Results().At(j).Type()
			}
		}
	}
	return nil
}

// declareUndefined offers "Create variable" for the undefined name at pos,
// or "Create function" when the name is called.
func (s *server) declareUndefined(c *checked, uri string, af *ast.File, text []byte, pos token.Pos, name string) (codeAction, bool) {
	var a codeAction
	tf := c.fset.File(af.Pos())
	nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
	if len(nodes) < 2 {
		return a, false
	}
	id, ok := nodes[0].(*ast.Ident)
	if !ok || id.Name != name || id.Pos() != pos {
		return a, false
	}
	qual := fileQualifier(c, af)
	if call, ok := nodes[1].(*ast.CallExpr); ok && call.Fun == id {
		return createFunction(c, uri, text, tf, nodes, call, name, qual)
	}
	// The statement in a block that holds the name: the var goes before it.
	var stmt ast.Stmt
	for i := 1; i < len(nodes) && stmt == nil; i++ {
		switch nodes[i].(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			stmt, _ = nodes[i-1].(ast.Stmt)
		}
	}
	if stmt == nil {
		return a, false
	}
	typ := "any"
	if t := contextType(c, nodes, 0); t != nil {
		typ = types.TypeString(t, qual)
	}
	r := posRange(text, tf, stmt.Pos(), stmt.Pos())
	a = codeAction{Title: "Create variable " + name, Kind: "quickfix"}
	a.Edit.Changes = map[string][]textEdit{uri: {{Range: r, NewText: "var " + name + " " + typ + "\n" + indentAt(text, tf, stmt.Pos())}}}
	return a, true
}

// createFunction declares the called function name after the function
// that calls it: one parameter for each argument, a result when the call
// is a value of a known type.
func createFunction(c *checked, uri string, text []byte, tf *token.File, nodes []ast.Node, call *ast.CallExpr, name string, qual types.Qualifier) (codeAction, bool) {
	var a codeAction
	var fd *ast.FuncDecl
	for _, n := range nodes {
		if f, ok := n.(*ast.FuncDecl); ok {
			fd = f
		}
	}
	if fd == nil {
		return a, false
	}
	used := map[string]bool{}
	var params []string
	for _, arg := range call.Args {
		t := typeOf(c, arg)
		ts := "any"
		if t != nil {
			t = types.Default(t)
			ts = types.TypeString(t, qual)
		}
		n := ""
		switch x := arg.(type) {
		case *ast.Ident:
			n = x.Name
		case *ast.SelectorExpr:
			n = x.Sel.Name
		}
		if n == "" || n == "_" || n == "nil" || n == "true" || n == "false" {
			n = typeParamName(t)
		}
		n = lowerFirst(n)
		base := n
		for k := 2; used[n] || token.IsKeyword(n); k++ {
			n = base + strconv.Itoa(k)
		}
		used[n] = true
		params = append(params, n+" "+ts)
	}
	res := ""
	if i := slices.Index(nodes, ast.Node(call)); i >= 0 && i+1 < len(nodes) {
		if _, stmt := nodes[i+1].(*ast.ExprStmt); !stmt {
			if t := contextType(c, nodes, i); t != nil {
				res = " " + types.TypeString(t, qual)
			}
		}
	}
	body := "\n\nfunc " + name + "(" + strings.Join(params, ", ") + ")" + res + " {\n\tpanic(\"unimplemented\")\n}"
	a = codeAction{Title: "Create function " + name, Kind: "quickfix"}
	a.Edit.Changes = map[string][]textEdit{uri: {{Range: posRange(text, tf, fd.End(), fd.End()), NewText: body}}}
	return a, true
}

// typeParamName names a parameter by its type: s for a string, r for a
// Reader.
func typeParamName(t types.Type) string {
	for t != nil {
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
			continue
		case *types.Slice:
			t = u.Elem()
			continue
		case *types.Named:
			return u.Obj().Name()
		case *types.Basic:
			return u.Name()[:1]
		}
		break
	}
	return "x"
}

func lowerFirst(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return "x"
	}
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// declareMissingMethods offers to declare the methods that the type of the
// expression at pos needs to implement the interface its place asks for.
// The methods go after the type declaration, with a receiver like the
// type's other methods.
func (s *server) declareMissingMethods(c *checked, uri, path string, af *ast.File, pos token.Pos) (codeAction, bool) {
	var a codeAction
	nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
	i := -1 // the outermost expression that starts at pos
	for j, n := range nodes {
		if _, ok := n.(ast.Expr); !ok || n.Pos() != pos {
			break
		}
		i = j
	}
	if i < 0 {
		return a, false
	}
	want := contextType(c, nodes, i)
	if want == nil {
		return a, false
	}
	iface, ok := want.Underlying().(*types.Interface)
	if !ok {
		return a, false
	}
	t := typeOf(c, nodes[i].(ast.Expr))
	ptr := false
	if p, ok := t.(*types.Pointer); ok {
		ptr, t = true, p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() != c.pkg || named.TypeParams().Len() > 0 {
		return a, false
	}
	if _, isIface := named.Underlying().(*types.Interface); isIface {
		return a, false
	}
	var missing []*types.Func
	for m := range iface.Methods() {
		if o, _, _ := types.LookupFieldOrMethod(types.NewPointer(named), false, m.Pkg(), m.Name()); o == nil {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return a, false
	}
	// The receiver of the type's other methods, else the first letter.
	recv := lowerFirst(named.Obj().Name()[:1])
	for m := range named.Methods() {
		r := m.Type().(*types.Signature).Recv()
		if r.Name() != "" && r.Name() != "_" {
			recv = r.Name()
		}
		_, ptr = r.Type().(*types.Pointer)
		break
	}
	// The type declaration in its file.
	fn := c.fset.PositionFor(named.Obj().Pos(), false).Filename
	af2 := c.files[fn]
	text2, ok := c.text[fn]
	if !ok {
		text2, ok = s.source(fn)
	}
	if af2 == nil || !ok {
		return a, false
	}
	tf2 := c.fset.File(af2.Pos())
	if tf2.Size() != len(text2) {
		return a, false
	}
	var decl ast.Decl
	for _, d := range af2.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Pos() <= named.Obj().Pos() && named.Obj().Pos() < gd.End() {
			decl = gd
		}
	}
	if decl == nil {
		return a, false
	}
	qual := fileQualifier(c, af2)
	rt := named.Obj().Name()
	if ptr {
		rt = "*" + rt
	}
	in := types.TypeString(want, qual)
	var b strings.Builder
	for _, m := range missing {
		sig := strings.TrimPrefix(types.TypeString(m.Type(), qual), "func")
		fmtWrite(&b, "\n\n// ", m.Name(), " implements [", in, "].\nfunc (", recv, " ", rt, ") ", m.Name(), sig, " {\n\tpanic(\"unimplemented\")\n}")
	}
	u := uri
	if fn != path {
		u = pathURI(clientPath(fn))
	}
	a = codeAction{Title: "Declare missing methods of " + in, Kind: "quickfix"}
	a.Edit.Changes = map[string][]textEdit{u: {{Range: posRange(text2, tf2, decl.End(), decl.End()), NewText: b.String()}}}
	return a, true
}

// fillReturns offers to complete the return statement at pos: the results
// it has stay in order where their types fit, and each missing result is
// the nearest variable of its type declared before the return in the
// function, else its zero value.
func fillReturns(c *checked, uri string, af *ast.File, text []byte, pos token.Pos) (codeAction, bool) {
	var a codeAction
	tf := c.fset.File(af.Pos())
	nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
	var ret *ast.ReturnStmt
	k := 0
	for j, n := range nodes {
		if r, ok := n.(*ast.ReturnStmt); ok {
			ret, k = r, j
			break
		}
	}
	if ret == nil {
		return a, false
	}
	sig := enclosingSig(c, nodes[k:])
	if sig == nil || len(ret.Results) >= sig.Results().Len() {
		return a, false
	}
	qual := fileQualifier(c, af)
	var funcScope *types.Scope
	if sc := c.pkg.Scope().Innermost(ret.Pos()); sc != nil {
		for funcScope = sc; funcScope.Parent() != nil && funcScope.Parent() != c.pkg.Scope(); funcScope = funcScope.Parent() {
		}
	}
	nearest := func(t types.Type) string {
		for sc := c.pkg.Scope().Innermost(ret.Pos()); sc != nil && sc != c.pkg.Scope() && sc != types.Universe; sc = sc.Parent() {
			best := types.Object(nil)
			for _, n := range sc.Names() {
				o := sc.Lookup(n)
				if v, ok := o.(*types.Var); ok && n != "_" && v.Pos() < ret.Pos() && types.Identical(v.Type(), t) && (best == nil || v.Pos() > best.Pos()) {
					best = v
				}
			}
			if best != nil {
				return best.Name()
			}
			if sc == funcScope {
				break
			}
		}
		return ""
	}
	var vals []string
	j := 0
	for i := range sig.Results().Len() {
		t := sig.Results().At(i).Type()
		if j < len(ret.Results) {
			e := ret.Results[j]
			if et := typeOf(c, e); et != nil && types.AssignableTo(et, t) {
				vals = append(vals, string(text[tf.Offset(e.Pos()):tf.Offset(e.End())]))
				j++
				continue
			}
		}
		if n := nearest(t); n != "" {
			vals = append(vals, n)
		} else {
			vals = append(vals, zeroValue(t, qual))
		}
	}
	if j < len(ret.Results) {
		return a, false
	}
	a = codeAction{Title: "Fill in return values", Kind: "quickfix"}
	a.Edit.Changes = map[string][]textEdit{uri: {{Range: posRange(text, tf, ret.Pos(), ret.End()), NewText: "return " + strings.Join(vals, ", ")}}}
	return a, true
}
