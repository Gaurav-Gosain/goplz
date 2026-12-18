package goplz

import (
	"bytes"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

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
func (s *server) rewrites(uri, path string, rng lspRange, only []string) []codeAction {
	if !wants(only, "refactor.rewrite") && !slices.ContainsFunc(only, func(o string) bool { return strings.HasPrefix(o, "refactor.rewrite.") }) {
		return nil
	}
	r, ok := s.rewriteReqFor(uri, path, rng)
	if !ok {
		return nil
	}
	var out []codeAction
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
	add("refactor.rewrite.splitLines", func(r *rewriteReq) (codeAction, bool) { return splitJoin(r, true) })
	add("refactor.rewrite.eliminateDotImport", eliminateDotImport)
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
	if k := len(els.List); k > 0 && isReturn(els.List[k-1]) {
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
		op := r.src(x.OpPos, x.Y.Pos())
		return invertCond(r, x.X) + r.src(x.X.End(), x.OpPos) + opp + op[len(x.Op.String()):] + invertCond(r, x.Y)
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
