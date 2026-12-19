package goplz

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"
)

// rewriteReq is one request for the refactor.rewrite actions: the file,
// its type check and the byte positions of the selection.
type rewriteReq struct {
	c          *checked
	af         *ast.File
	tf         *token.File
	text       []byte
	uri        string
	start, end token.Pos
	tvs        map[ast.Expr]types.TypeAndValue // expression types, checked on demand
}

// tv is the type and value of e. The lean check keeps no expression
// types, so tv checks e on demand in the scope where it is.
func (r *rewriteReq) tv(e ast.Expr) (types.TypeAndValue, bool) {
	if r.tvs == nil {
		r.tvs = map[ast.Expr]types.TypeAndValue{}
	}
	if tv, ok := r.tvs[e]; ok {
		return tv, true
	}
	if types.CheckExpr(r.c.fset, r.c.pkg, e.Pos(), e, &types.Info{Types: r.tvs}) != nil {
		return types.TypeAndValue{}, false
	}
	tv, ok := r.tvs[e]
	return tv, ok
}

func (r *rewriteReq) typeOf(e ast.Expr) types.Type {
	tv, _ := r.tv(e)
	return tv.Type
}

// rewriteReqFor returns the request for rng in path, or false when the file
// has no type check or rng is outside it.
func (s *server) rewriteReqFor(uri, path string, rng lspRange) (rewriteReq, bool) {
	c, err := s.checkedFor(path)
	if err != nil {
		return rewriteReq{}, false
	}
	text, af := c.text[path], c.files[path]
	if text == nil || af == nil {
		return rewriteReq{}, false
	}
	tf := c.fset.File(af.Pos())
	off := func(p lspPos) int {
		return offsetOf(text, p.Line, byteCol(lineAt(text, p.Line), p.Character))
	}
	so, eo := off(rng.Start), off(rng.End)
	if so > len(text) || eo > len(text) || so > eo {
		return rewriteReq{}, false
	}
	return rewriteReq{c: c, af: af, tf: tf, text: text, uri: uri, start: tf.Pos(so), end: tf.Pos(eo)}, true
}

// edit is the text edit that replaces pos..end with s.
func (r *rewriteReq) edit(pos, end token.Pos, s string) textEdit {
	p, e := r.tf.PositionFor(pos, false), r.tf.PositionFor(end, false)
	return textEdit{Range: rangeOf(r.text, p.Line-1, p.Column-1, e.Line-1, e.Column-1), NewText: s}
}

// src is the source text of pos..end.
func (r *rewriteReq) src(pos, end token.Pos) string {
	return string(r.text[r.tf.Offset(pos):r.tf.Offset(end)])
}

func (r *rewriteReq) action(title, kind string, es []textEdit) codeAction {
	if es == nil {
		es = []textEdit{} // (an action with nothing to change, as gopls offers on an empty struct)
	}
	a := codeAction{Title: title, Kind: kind}
	a.Edit.Changes = map[string][]textEdit{r.uri: es}
	return a
}

// enclosing is the chain of nodes from the file down to the innermost node
// n with n.Pos() <= start and end <= n.End() (the rule of gopls's
// Cursor.FindByPos: a node also encloses the point just after it).
func (r *rewriteReq) enclosing() []ast.Node {
	var path []ast.Node
	ast.Inspect(r.af, func(n ast.Node) bool {
		if n == nil || n.Pos() > r.start || r.end > n.End() {
			return false
		}
		if k := len(path); k > 0 && (n.Pos() < path[k-1].Pos() || n.End() > path[k-1].End()) {
			return false // a later sibling that touches the point
		}
		path = append(path, n)
		return true
	})
	return path
}

// rewrites returns the refactor.rewrite actions that only the client's
// only filter selects, in the order of gopls.
func (s *server) rewrites(uri, path string, rng lspRange, only []string, invoked bool) []codeAction {
	if !wants(only, "refactor.rewrite") && !slices.ContainsFunc(only, func(o string) bool { return strings.HasPrefix(o, "refactor.rewrite.") }) {
		return nil
	}
	r, ok := s.rewriteReqFor(uri, path, rng)
	if !ok {
		return nil
	}
	var out []codeAction
	if wants(only, "refactor.rewrite.fillSwitch") {
		out = append(out, fillSwitch(&r)...)
	}
	add := func(kind string, f func(*rewriteReq) (codeAction, bool)) {
		if wants(only, kind) {
			if a, ok := f(&r); ok {
				out = append(out, a)
			}
		}
	}
	add("refactor.rewrite.changeQuote", changeQuote)
	add("refactor.rewrite.invertIf", invertIf)
	add("refactor.rewrite.joinLines", func(r *rewriteReq) (codeAction, bool) { return splitJoin(r, false) })
	out = append(out, s.paramRewrites(&r, only, invoked)...)
	add("refactor.rewrite.splitLines", func(r *rewriteReq) (codeAction, bool) { return splitJoin(r, true) })
	add("refactor.rewrite.eliminateDotImport", eliminateDotImport)
	// The struct tag actions format the file: only an explicit request
	// computes them, as for the parameter actions.
	explicit := func(kind string) bool { return invoked || len(only) > 0 && wants(only, kind) }
	if explicit("refactor.rewrite.addTags") {
		add("refactor.rewrite.addTags", func(r *rewriteReq) (codeAction, bool) { return modifyTags(r, false) })
	}
	if explicit("refactor.rewrite.removeTags") {
		add("refactor.rewrite.removeTags", func(r *rewriteReq) (codeAction, bool) { return modifyTags(r, true) })
	}
	return out
}

// changeQuote converts the string literal at the selection between its
// interpreted and raw forms, when the raw form can hold the value.
func changeQuote(r *rewriteReq) (codeAction, bool) {
	path, _ := astutil.PathEnclosingInterval(r.af, r.start, r.end)
	if len(path) == 0 {
		return codeAction{}, false
	}
	lit, ok := path[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return codeAction{}, false
	}
	str, err := strconv.Unquote(lit.Value)
	if err != nil {
		return codeAction{}, false
	}
	interpreted := lit.Value[0] == '"'
	if interpreted && !strconv.CanBackquote(strings.ReplaceAll(str, "\n", "")) {
		return codeAction{}, false
	}
	title, s := "Convert to interpreted string literal", strconv.Quote(str)
	if interpreted {
		title, s = "Convert to raw string literal", "`"+str+"`"
	}
	return r.action(title, "refactor.rewrite.changeQuote", []textEdit{r.edit(lit.Pos(), lit.End(), s)}), true
}

// invertIf inverts the condition of the innermost if statement with a
// plain else and swaps the two branches. When the else branch ends in a
// return, the if body moves after the statement instead.
func invertIf(r *rewriteReq) (codeAction, bool) {
	var st *ast.IfStmt
	for _, n := range slices.Backward(r.enclosing()) {
		if x, ok := n.(*ast.IfStmt); ok {
			st = x
			break
		}
	}
	if st == nil || st.Else == nil {
		return codeAction{}, false
	}
	els, ok := st.Else.(*ast.BlockStmt)
	if !ok {
		return codeAction{}, false // else if
	}
	var tail textEdit
	// The body moves after the statement only when the if has no init
	// statement: its names would go out of scope. (gopls 0.24 moves it
	// anyway.)
	if k := len(els.List); k > 0 && isReturn(els.List[k-1]) && st.Init == nil {
		indent := max(r.tf.PositionFor(st.Pos(), false).Column-1, 0)
		body := strings.TrimSpace(r.src(st.Body.Lbrace+1, st.Body.Rbrace))
		body = strings.ReplaceAll(body, "\n\t", "\n")
		tail = r.edit(st.Body.Rbrace+1, st.End(), "\n\n"+strings.Repeat("\t", indent)+body)
	} else {
		tail = r.edit(st.Else.Pos(), st.Else.End(), r.src(st.Body.Lbrace, st.Body.Rbrace+1))
	}
	es := []textEdit{
		r.edit(st.Cond.Pos(), st.Cond.End(), invertCond(r, st.Cond)),
		r.edit(st.Body.Pos(), st.Body.End(), r.src(st.Else.Pos(), st.Else.End())),
		tail,
	}
	return r.action("Invert 'if' condition", "refactor.rewrite.invertIf", es), true
}

func isReturn(s ast.Stmt) bool {
	_, ok := s.(*ast.ReturnStmt)
	return ok
}

// invertCond is the text of the negation of cond, by gopls's rules: "!" on
// an operand, drop a "!", flip a comparison, De Morgan on && and ||, and
// "!(...)" for the rest.
func invertCond(r *rewriteReq, cond ast.Expr) string {
	old := r.src(cond.Pos(), cond.End())
	switch x := cond.(type) {
	case *ast.Ident, *ast.ParenExpr, *ast.CallExpr, *ast.StarExpr, *ast.IndexExpr, *ast.IndexListExpr, *ast.SelectorExpr:
		switch old {
		case "true":
			return "false"
		case "false":
			return "true"
		}
		return "!" + old
	case *ast.UnaryExpr:
		if x.Op != token.NOT {
			return "!(" + old + ")"
		}
		in := x.X
		if p, ok := in.(*ast.ParenExpr); ok {
			in = p.X
			if r.tf.PositionFor(in.Pos(), false).Line != r.tf.PositionFor(in.End(), false).Line {
				in = x.X // keep the parentheses of a multi-line expression
			}
		}
		return r.src(in.Pos(), in.End())
	case *ast.BinaryExpr:
		neg, ok := map[token.Token]string{
			token.EQL: "!=", token.LSS: ">=", token.GTR: "<=",
			token.NEQ: "==", token.LEQ: ">", token.GEQ: "<",
		}[x.Op]
		if ok {
			op := r.src(x.OpPos, x.Y.Pos())
			return r.src(x.X.Pos(), x.OpPos) + neg + op[len(x.Op.String()):] + r.src(x.Y.Pos(), cond.End())
		}
		if x.Op != token.LAND && x.Op != token.LOR {
			return "!(" + old + ")"
		}
		opp := "&&"
		if x.Op == token.LAND {
			opp = "||"
		}
		// The negation of an && side is an || expression: inside the &&
		// that negates an ||, it needs parentheses. (gopls 0.24 leaves
		// them out, which changes the meaning.)
		side := func(e ast.Expr) string {
			s := invertCond(r, e)
			if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.LAND && x.Op == token.LOR {
				s = "(" + s + ")"
			}
			return s
		}
		op := r.src(x.OpPos, x.Y.Pos())
		return side(x.X) + r.src(x.X.End(), x.OpPos) + opp + op[len(x.Op.String()):] + side(x.Y)
	}
	return "!(" + old + ")"
}

// splitJoin puts the items of the innermost parameter list, result list,
// call argument list or composite literal around the selection on separate
// lines (split) or on one line (join), as gopls does. Lists with a //
// comment or one item are left alone.
func splitJoin(r *rewriteReq, split bool) (codeAction, bool) {
	what, items, open, close := splitTarget(r)
	if what == "" {
		return codeAction{}, false
	}
	var comments []*ast.CommentGroup
	for _, cg := range r.af.Comments {
		if open <= cg.Pos() && cg.End() <= close {
			if !strings.HasPrefix(cg.List[0].Text, "/*") {
				return codeAction{}, false
			}
			comments = append(comments, cg)
		}
	}
	lineOf := func(p token.Pos) int { return r.tf.PositionFor(p, false).Line }
	offer := false
	for i := 1; i < len(items); i++ {
		if same := lineOf(items[i-1].End()) == lineOf(items[i].Pos()); same == split {
			offer = true
			break
		}
	}
	if !offer {
		return codeAction{}, false
	}
	ls := lineAt(r.text, lineOf(open)-1)
	indent := string(ls[:len(ls)-len(bytes.TrimLeft(ls, " \t"))])
	sep, prefix, suffix, in := ", ", "", "", ""
	title, kind := "Join "+what+" into one line", "refactor.rewrite.joinLines"
	if split {
		sep, prefix, suffix, in = ",\n", "\n", ",\n"+indent, indent+"\t"
		title, kind = "Split "+what+" into separate lines", "refactor.rewrite.splitLines"
	}
	nodes := slices.Clone(items)
	for _, cg := range comments {
		nodes = append(nodes, cg)
	}
	slices.SortStableFunc(nodes, func(a, b ast.Node) int { return int(a.Pos()) - int(b.Pos()) })
	es := []textEdit{
		r.edit(open+1, nodes[0].Pos(), prefix+in),
		r.edit(nodes[len(nodes)-1].End(), close, suffix),
	}
	for i := 1; i < len(nodes); i++ {
		pos, end := nodes[i-1].End(), nodes[i].Pos()
		if pos > end || !strings.Contains(r.src(pos, end), ",") {
			continue // a /* */ comment inside an item, or no delimiter
		}
		es = append(es, r.edit(pos, end, sep+in))
		if _, ok := nodes[i].(*ast.Ellipsis); ok {
			es = append(es, r.edit(nodes[i].End(), nodes[i].End(), "..."))
		}
	}
	return r.action(title, kind, es), true
}

// splitTarget finds the list for splitJoin: the first enclosing node that is
// the parameters or results of a function type, an argument of a call, or
// an element of a composite literal.
func splitTarget(r *rewriteReq) (what string, items []ast.Node, open, close token.Pos) {
	path := r.enclosing()
	var want byte
	found := false
	for i := len(path) - 1; i > 0 && !found; i-- {
		n := path[i]
		switch p := path[i-1].(type) {
		case *ast.FuncType:
			fl, ok := n.(*ast.FieldList)
			if !ok || fl != p.Params && fl != p.Results || !fl.Opening.IsValid() || !fl.Closing.IsValid() {
				continue
			}
			what, open, close, want, found = "parameters", fl.Opening, fl.Closing, '(', true
			if fl == p.Results {
				what = "results"
			}
			for _, f := range fl.List {
				items = append(items, f)
			}
		case *ast.CallExpr:
			if e, ok := n.(ast.Expr); !ok || !slices.Contains(p.Args, e) {
				continue
			}
			if !p.Lparen.IsValid() || !p.Rparen.IsValid() {
				return "", nil, 0, 0
			}
			what, open, close, want, found = "arguments", p.Lparen, p.Rparen, '(', true
			for _, a := range p.Args {
				items = append(items, a)
			}
			if p.Ellipsis.IsValid() && len(items) > 0 {
				last := items[len(items)-1].(ast.Expr)
				items[len(items)-1] = &ast.Ellipsis{Ellipsis: last.Pos(), Elt: last}
			}
		case *ast.CompositeLit:
			if e, ok := n.(ast.Expr); !ok || !slices.Contains(p.Elts, e) {
				continue
			}
			if !p.Lbrace.IsValid() || !p.Rbrace.IsValid() {
				return "", nil, 0, 0
			}
			what, open, close, want, found = "elements", p.Lbrace, p.Rbrace, '{', true
			for _, e := range p.Elts {
				items = append(items, e)
			}
		}
	}
	if !found || !open.IsValid() || !close.IsValid() || open >= close {
		return "", nil, 0, 0
	}
	for _, it := range items {
		if _, bad := it.(*ast.BadExpr); bad || !it.Pos().IsValid() || !it.End().IsValid() || it.Pos() <= open || it.End() > close {
			return "", nil, 0, 0
		}
	}
	oo, co := r.tf.Offset(open), r.tf.Offset(close)
	closer := map[byte]byte{'(': ')', '{': '}'}[want]
	if oo >= len(r.text) || co >= len(r.text) || r.text[oo] != want || r.text[co] != closer {
		return "", nil, 0, 0
	}
	return what, items, open, close
}

// eliminateDotImport turns the dot import at the selection into a plain
// import and qualifies each use of its package-level names, unless the
// package name is shadowed where the use is.
func eliminateDotImport(r *rewriteReq) (codeAction, bool) {
	var spec *ast.ImportSpec
	for _, imp := range r.af.Imports {
		if imp.Pos() <= r.start && r.end <= imp.End() {
			spec = imp
			break
		}
	}
	if spec == nil || spec.Name == nil || spec.Name.Name != "." {
		return codeAction{}, false
	}
	pn := r.c.info.PkgNameOf(spec)
	if pn == nil {
		return codeAction{}, false
	}
	imported := pn.Imported()
	name := imported.Name()
	scope := r.c.info.Scopes[r.af]
	if scope == nil {
		return codeAction{}, false
	}
	es := []textEdit{r.edit(spec.Name.Pos(), spec.Path.Pos(), "")}
	sels := map[*ast.Ident]bool{}
	ast.Inspect(r.af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			sels[n.Sel] = true
		case *ast.Ident:
			use := r.c.info.Uses[n]
			if use == nil || use.Pkg() != imported || sels[n] || use.Parent() != imported.Scope() {
				return true
			}
			sc := scope.Innermost(n.Pos())
			if sc == nil {
				return true
			}
			if _, obj := sc.LookupParent(name, n.Pos()); obj != nil {
				return true
			}
			es = append(es, r.edit(n.Pos(), n.Pos(), name+"."))
		}
		return true
	})
	return r.action("Eliminate dot import", "refactor.rewrite.eliminateDotImport", es), true
}

// fillSwitch offers, for each switch around the selection with no default
// case, the cases it lacks, as gopls does: the constants of the named type
// of an expression switch, or the accessible concrete types that implement
// the interface of a type switch. A default case that panics follows.
func fillSwitch(r *rewriteReq) []codeAction {
	var out []codeAction
	qual := fileQualifier(r.c, r.af)
	ast.Inspect(r.af, func(n ast.Node) bool {
		if n == nil || n.End() < r.start || n.Pos() > r.end {
			return false
		}
		var title string
		var es []textEdit
		switch n := n.(type) {
		case *ast.SwitchStmt:
			title, es = fillExprSwitch(r, n, qual)
		case *ast.TypeSwitchStmt:
			title, es = fillTypeSwitch(r, n, qual)
		}
		if title != "" {
			out = append(out, r.action(title, "refactor.rewrite.fillSwitch", es))
		}
		return true
	})
	return out
}

func hasDefault(body *ast.BlockStmt) bool {
	for _, cl := range body.List {
		if cc, ok := cl.(*ast.CaseClause); ok && cc.List == nil {
			return true
		}
	}
	return false
}

func fillExprSwitch(r *rewriteReq, st *ast.SwitchStmt, qual types.Qualifier) (string, []textEdit) {
	if st.Tag == nil || hasDefault(st.Body) {
		return "", nil
	}
	named, ok := r.typeOf(st.Tag).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return "", nil
	}
	have := map[*types.Const]bool{}
	for _, cl := range st.Body.List {
		for _, e := range cl.(*ast.CaseClause).List {
			if tv, _ := r.tv(e); tv.Value == nil {
				continue
			}
			if sel, ok := e.(*ast.SelectorExpr); ok {
				e = sel.Sel
			}
			if id, ok := e.(*ast.Ident); ok {
				if k, ok := r.c.info.Uses[id].(*types.Const); ok {
					have[k] = true
				}
			}
		}
	}
	var b strings.Builder
	scope := named.Obj().Pkg().Scope()
	for _, name := range scope.Names() {
		k, ok := scope.Lookup(name).(*types.Const)
		if !ok || k.Pkg() != r.c.pkg && !k.Exported() || !types.Identical(k.Type(), named.Obj().Type()) || have[k] {
			continue
		}
		writeCase(&b, k.Pkg(), k.Name(), false, r.c.pkg, qual)
	}
	if b.Len() == 0 {
		return "", nil
	}
	es := defaultCase(r, &b, named, st.Tag, st.Body.Rbrace)
	es = append(es, r.edit(st.Body.Rbrace, st.Body.Rbrace, b.String()))
	return "Add cases for " + types.TypeString(named, qual), es
}

func fillTypeSwitch(r *rewriteReq, st *ast.TypeSwitchStmt, qual types.Qualifier) (string, []textEdit) {
	if hasDefault(st.Body) {
		return "", nil
	}
	var x, shown ast.Expr // the interface value, and what the default case prints
	switch a := st.Assign.(type) {
	case *ast.ExprStmt:
		if ta, ok := a.X.(*ast.TypeAssertExpr); ok {
			x, shown = ta.X, ta.X
		}
	case *ast.AssignStmt:
		if ta, ok := a.Rhs[0].(*ast.TypeAssertExpr); ok {
			x, shown = ta.X, a.Lhs[0]
		}
	}
	if x == nil {
		return "", nil
	}
	named, ok := r.typeOf(x).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return "", nil // (error has no package)
	}
	type caseType struct {
		named *types.Named
		ptr   bool
	}
	have := map[caseType]bool{}
	for _, cl := range st.Body.List {
		for _, e := range cl.(*ast.CaseClause).List {
			tv, ok := r.tv(e)
			if !ok || !tv.IsType() {
				continue
			}
			t, ptr := tv.Type, false
			if p, ok := t.(*types.Pointer); ok {
				t, ptr = p.Elem(), true
			}
			if n, ok := t.(*types.Named); ok {
				have[caseType{n, ptr}] = true
			}
		}
	}
	var b strings.Builder
	scope := named.Obj().Pkg().Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		// (An alias has type *types.Alias, so the key below stays nil.)
		if _, ok := obj.(*types.TypeName); !ok || types.IsInterface(obj.Type()) {
			continue
		}
		if obj.Pkg() != r.c.pkg && !obj.Exported() {
			continue
		}
		if n, ok := obj.Type().(*types.Named); ok && n.TypeParams().Len() > 0 {
			continue // a generic type is no case without its type arguments
		}
		var key caseType
		if types.AssignableTo(obj.Type(), named.Obj().Type()) {
			key.named, _ = obj.Type().(*types.Named)
		} else if types.AssignableTo(types.NewPointer(obj.Type()), named.Obj().Type()) {
			key.named, _ = obj.Type().(*types.Named)
			key.ptr = true
		}
		if key.named == nil || have[key] {
			continue
		}
		writeCase(&b, key.named.Obj().Pkg(), key.named.Obj().Name(), key.ptr, r.c.pkg, qual)
	}
	if b.Len() == 0 {
		return "", nil
	}
	es := defaultCase(r, &b, named, shown, st.Body.Rbrace)
	es = append(es, r.edit(st.Body.Rbrace, st.Body.Rbrace, b.String()))
	return "Add cases for " + types.TypeString(named, qual), es
}

// writeCase writes "case [*][pkg.]Name:" for fillSwitch.
func writeCase(b *strings.Builder, pkg *types.Package, name string, ptr bool, here *types.Package, qual types.Qualifier) {
	if b.Len() > 0 {
		b.WriteString("\t")
	}
	b.WriteString("case ")
	if ptr {
		b.WriteByte('*')
	}
	if pkg != here {
		if q := qual(pkg); q != "" { // not a dot import
			b.WriteString(q)
			b.WriteByte('.')
		}
	}
	b.WriteString(name)
	b.WriteString(":\n")
}

// defaultCase writes the default case of fillSwitch: a panic that shows
// the value when the tag is a dotted path, which is safe to evaluate
// again. It returns the edits that import fmt for it.
func defaultCase(r *rewriteReq, b *strings.Builder, named *types.Named, tag ast.Expr, rbrace token.Pos) []textEdit {
	var dotted strings.Builder
	var write func(e ast.Expr) bool
	write = func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.SelectorExpr:
			if !write(e.X) {
				return false
			}
			dotted.WriteByte('.')
			dotted.WriteString(e.Sel.Name)
			return true
		case *ast.Ident:
			dotted.WriteString(e.Name)
			return true
		}
		return false
	}
	b.WriteString("\tdefault:\n")
	typeName := named.Obj().Pkg().Name() + "." + named.Obj().Name()
	if !write(tag) {
		fmt.Fprintf(b, "\t\tpanic(%q)\n\t", "unexpected "+typeName)
		return nil
	}
	prefix, es := addImport(r, "fmt", "fmt", "Sprintf", rbrace)
	fmt.Fprintf(b, "\t\tpanic(%sSprintf(%q, %s))\n\t", prefix, "unexpected "+typeName+": %#v", dotted.String())
	return es
}

// addImport is the qualifier for member of the package pkgpath at pos, and
// the edits that import the package when the file lacks it (a port of
// x/tools internal/refactor.AddImport).
func addImport(r *rewriteReq, preferred, pkgpath, member string, pos token.Pos) (string, []textEdit) {
	fileScope := r.c.info.Scopes[r.af]
	if fileScope == nil {
		return preferred + ".", nil
	}
	scope := fileScope.Innermost(pos)
	if scope == nil {
		scope = fileScope
	}
	for _, spec := range r.af.Imports {
		pn := r.c.info.PkgNameOf(spec)
		if pn == nil || pn.Imported().Path() != pkgpath {
			continue
		}
		if pn.Name() == "." {
			if s, _ := scope.LookupParent(member, pos); s == fileScope {
				return "", nil
			}
		} else if _, obj := scope.LookupParent(pn.Name(), pos); obj == pn {
			return pn.Name() + ".", nil
		}
	}
	name := preferred
	for i := 0; ; i++ {
		if _, obj := scope.LookupParent(name, pos); obj == nil {
			break
		}
		name = fmt.Sprintf("%s%d", preferred, i)
	}
	prefix := name + "."
	if name == preferred && name == path.Base(pkgpath) {
		name = ""
	}
	text := strconv.Quote(pkgpath)
	if name != "" {
		text = name + " " + text
	}
	var at token.Pos
	var decl0 ast.Decl
	if len(r.af.Decls) > 0 {
		decl0 = r.af.Decls[0]
		at = decl0.Pos()
		switch d := decl0.(type) {
		case *ast.GenDecl:
			if d.Doc != nil {
				at = d.Doc.Pos()
			}
		case *ast.FuncDecl:
			if d.Doc != nil {
				at = d.Doc.Pos()
			}
		}
	} else {
		at = r.af.FileEnd
	}
	if gd, ok := decl0.(*ast.GenDecl); ok && gd.Tok == token.IMPORT && gd.Rparen.IsValid() {
		if maybeStd(pkgpath) && len(gd.Specs) > 0 {
			first := gd.Specs[0].(*ast.ImportSpec)
			at = first.Pos()
			if !maybeStd(first.Path.Value) {
				text += "\n"
			}
			text += "\n\t"
		} else {
			at = gd.Rparen
			text = "\t" + text + "\n"
		}
	} else {
		text = "import " + text + "\n\n"
	}
	return prefix, []textEdit{r.edit(at, at, text)}
}

// maybeStd reports whether path may be a standard library package: no dot
// in its first segment. (It is also called on a quoted path, as in gopls.)
func maybeStd(p string) bool {
	slash := strings.IndexByte(p, '/')
	if slash < 0 {
		slash = len(p)
	}
	return !strings.Contains(p[:slash], ".") && p != "testdata"
}

// modifyTags adds json tags to the struct fields at the selection, or
// removes all their tags, with the defaults that gopls 0.24 uses when the
// client shows no dialog: the json key, the field name in snake_case, keep
// a json tag that is there. At a point the whole enclosing struct changes.
// gopls offers it as the command gopls.modify_tags; goplz sends the edit.
func modifyTags(r *rewriteReq, remove bool) (codeAction, bool) {
	if !tagTarget(r, remove) {
		return codeAction{}, false
	}
	start, end := r.start, r.end
	if start == end {
		var st *ast.StructType
		for _, n := range slices.Backward(r.enclosing()) {
			if x, ok := n.(*ast.StructType); ok {
				st = x
				break
			}
		}
		if st == nil {
			return codeAction{}, false
		}
		start, end = st.Pos(), st.End()
	}
	type change struct {
		pos, end token.Pos
		text     string
	}
	var cs []change
	// spans are the lines [lo, hi) of the old text that may change: each
	// changed field with the fields next to it on adjacent lines, whose
	// tags gofmt aligns with it.
	type span struct{ lo, hi int }
	var spans []span
	line := func(p token.Pos) int { return r.tf.PositionFor(p, false).Line - 1 }
	block := func(list []*ast.Field, i int) span {
		a, b := i, i
		for a > 0 && line(list[a-1].End()) == line(list[a].Pos())-1 {
			a--
		}
		for b+1 < len(list) && line(list[b+1].Pos()) == line(list[b].End())+1 {
			b++
		}
		return span{line(list[a].Pos()), line(list[b].End()) + 1}
	}
	failed := false
	ast.Inspect(r.af, func(n ast.Node) bool {
		x, ok := n.(*ast.StructType)
		if !ok || failed {
			return !failed
		}
		for fi, f := range x.Fields.List {
			if !(start <= f.End() && f.Pos() <= end) {
				continue
			}
			name := ""
			if len(f.Names) > 0 {
				name = f.Names[0].Name
			} else if id, ok := f.Type.(*ast.Ident); ok {
				name = id.Name
			}
			if name == "" {
				continue
			}
			cur := ""
			if f.Tag != nil {
				cur = f.Tag.Value
			}
			res, ok := retag(name, cur, remove)
			if !ok {
				failed = true // gopls fails the command on a tag it cannot parse
				return false
			}
			n := len(cs)
			switch {
			case res == "" && f.Tag != nil:
				cs = append(cs, change{f.Type.End(), f.Tag.End(), ""})
			case res != "" && f.Tag == nil:
				cs = append(cs, change{f.Type.End(), f.Type.End(), " " + res})
			case res != "" && res != f.Tag.Value:
				cs = append(cs, change{f.Tag.Pos(), f.Tag.End(), res})
			}
			if len(cs) > n {
				spans = append(spans, block(x.Fields.List, fi))
			}
		}
		return true
	})
	if failed {
		return codeAction{}, false
	}
	// A nested struct type comes after the field that holds it.
	slices.SortStableFunc(cs, func(a, b change) int { return int(a.pos) - int(b.pos) })
	var b bytes.Buffer
	last := 0
	for _, c := range cs {
		b.Write(r.text[last:r.tf.Offset(c.pos)])
		b.WriteString(c.text)
		last = r.tf.Offset(c.end)
	}
	b.Write(r.text[last:])
	after, err := format.Source(b.Bytes())
	if err != nil {
		return codeAction{}, false
	}
	title, kind := "Add struct tags", "refactor.rewrite.addTags"
	if remove {
		title, kind = "Remove struct tags", "refactor.rewrite.removeTags"
	}
	// Keep the formatting of the changed fields only: gofmt may change
	// other code of a file that is not formatted. A hunk that reaches both
	// into a span and out of every span holds a change that cannot be cut
	// from other formatting: then the action is not offered.
	var es []textEdit
	for _, h := range lineHunks(r.text, after) {
		in, touches := false, false
		for _, s := range spans {
			in = in || h.lo >= s.lo && h.hi <= s.hi
			touches = touches || h.lo < s.hi && s.lo < h.hi
		}
		switch {
		case in:
			es = append(es, textEdit{Range: lspRange{lspPos{h.lo, 0}, lspPos{h.hi, 0}}, NewText: h.text})
		case touches:
			return codeAction{}, false
		}
	}
	return r.action(title, kind, es), true
}

// tagTarget reports whether the selection is on a struct, or touches a
// field of an enclosing or enclosed struct (a field with a tag, to remove
// tags), as gopls decides whether to offer the struct tag actions.
func tagTarget(r *rewriteReq, needTag bool) bool {
	path := r.enclosing()
	if len(path) == 0 {
		return false
	}
	touches := func(st *ast.StructType) bool {
		for _, f := range st.Fields.List {
			if r.start <= f.End() && r.end >= f.Pos() && (!needTag || f.Tag != nil) {
				return true
			}
		}
		return false
	}
	inner := path[len(path)-1]
	if _, ok := inner.(*ast.StructType); ok {
		return true
	}
	for _, n := range path {
		if st, ok := n.(*ast.StructType); ok && touches(st) {
			return true
		}
	}
	found := false
	ast.Inspect(inner, func(n ast.Node) bool {
		if st, ok := n.(*ast.StructType); ok && touches(st) {
			found = true
		}
		return !found
	})
	return found
}

// structTag is one key:"name,options" entry of a struct tag.
type structTag struct {
	key, name string
	options   []string
}

// retag is the new tag literal of a field: all tags removed, or a json
// tag added when there is none. It is false for a tag that does not parse
// (the rules of github.com/fatih/structtag).
func retag(field, lit string, remove bool) (string, bool) {
	tag := ""
	if lit != "" {
		var err error
		if tag, err = strconv.Unquote(lit); err != nil {
			return "", false
		}
	}
	tags, ok := parseTags(tag)
	if !ok {
		return "", false
	}
	if remove {
		tags = nil
	} else if !slices.ContainsFunc(tags, func(t structTag) bool { return t.key == "json" }) {
		tags = append(tags, structTag{key: "json", name: snakeCase(field)})
	}
	if len(tags) == 0 {
		return "", true
	}
	parts := make([]string, len(tags))
	for i, t := range tags {
		v := t.name
		if len(t.options) > 0 {
			v += "," + strings.Join(t.options, ",")
		}
		parts[i] = t.key + ":" + strconv.Quote(v)
	}
	return "`" + strings.Join(parts, " ") + "`", true
}

// parseTags parses a struct tag by the rules of github.com/fatih/structtag.
func parseTags(tag string) ([]structTag, bool) {
	var tags []structTag
	for tag != "" {
		tag = strings.TrimLeft(tag, " ")
		if tag == "" {
			break
		}
		i := 0
		for i < len(tag) && tag[i] > ' ' && tag[i] != ':' && tag[i] != '"' && tag[i] != 0x7f {
			i++
		}
		if i == 0 || i+1 >= len(tag) || tag[i] != ':' || tag[i+1] != '"' {
			return nil, false
		}
		key := tag[:i]
		tag = tag[i+1:]
		i = 1
		for i < len(tag) && tag[i] != '"' {
			if tag[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(tag) {
			return nil, false
		}
		v, err := strconv.Unquote(tag[:i+1])
		if err != nil {
			return nil, false
		}
		tag = tag[i+1:]
		parts := strings.Split(v, ",")
		t := structTag{key: key, name: parts[0]}
		if len(parts) > 1 {
			t.options = parts[1:]
		}
		tags = append(tags, t)
	}
	return tags, true
}

// snakeCase is a field name in snake_case, split into words by the rules
// of github.com/fatih/camelcase: runs of lower case, upper case, digits and
// other characters, with the last capital of a run moved to a following
// lower case run (HTTPAddr is HTTP and Addr).
func snakeCase(s string) string {
	if !utf8.ValidString(s) {
		return strings.ToLower(strings.Trim(s, "_"))
	}
	var runs [][]rune
	last := 0
	for _, c := range s {
		class := 4
		switch {
		case unicode.IsLower(c):
			class = 1
		case unicode.IsUpper(c):
			class = 2
		case unicode.IsDigit(c):
			class = 3
		}
		if class == last {
			runs[len(runs)-1] = append(runs[len(runs)-1], c)
		} else {
			runs = append(runs, []rune{c})
		}
		last = class
	}
	for i := 0; i < len(runs)-1; i++ {
		if len(runs[i]) > 0 && unicode.IsUpper(runs[i][0]) && unicode.IsLower(runs[i+1][0]) {
			runs[i+1] = append([]rune{runs[i][len(runs[i])-1]}, runs[i+1]...)
			runs[i] = runs[i][:len(runs[i])-1]
		}
	}
	var words []string
	for _, w := range runs {
		if w := strings.Trim(string(w), "_"); w != "" {
			words = append(words, strings.ToLower(w))
		}
	}
	return strings.Join(words, "_")
}
