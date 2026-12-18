package goplz

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/types/objectpath"
)

// The parameter rewrites of gopls: remove an unused parameter, and move a
// parameter left or right. They edit the declaration and every call in
// the workspace. gopls rewrites calls through its inliner, which keeps
// the effects of arguments; goplz offers the action only when every
// reference to the function is a direct call and each argument it drops
// or swaps has no effects. It needs the workspace references, so it runs
// only for an explicit request (triggerKind Invoked, or an only filter
// that names the kind), never for the actions offered as the cursor moves.
const (
	kindRemoveParam = "refactor.rewrite.removeUnusedParam"
	kindMoveLeft    = "refactor.rewrite.moveParamLeft"
	kindMoveRight   = "refactor.rewrite.moveParamRight"
)

// paramAt is the parameter at the selection (a port of gopls's findParam):
// the outermost function declaration, field and identifier around it, and
// the index of the parameter among the flat list. index is -1 when the
// field is not a parameter of decl.
type paramAt struct {
	decl  *ast.FuncDecl
	field *ast.Field
	name  *ast.Ident
	index int
}

func findParamAt(r *rewriteReq) (paramAt, bool) {
	info := paramAt{index: -1}
	path, _ := astutil.PathEnclosingInterval(r.af, r.start, r.end)
	var id *ast.Ident
	var field *ast.Field
	for _, n := range path {
		switch n := n.(type) {
		case *ast.Ident:
			id = n
		case *ast.Field:
			field = n
		case *ast.FuncDecl:
			info.decl = n
		}
	}
	if info.decl == nil {
		return info, false
	}
	if field == nil {
		return info, true
	}
	pi := 0
	for _, f := range info.decl.Type.Params.List {
		if f != field {
			pi += max(len(f.Names), 1)
			continue
		}
		info.index, info.field = pi, f
		for _, n := range f.Names {
			if n == id {
				info.index, info.name = pi, n
				break
			}
			pi++
		}
		if info.name == nil && len(f.Names) == 1 {
			info.name = f.Names[0]
		}
		break
	}
	return info, true
}

// param is one parameter of a signature: its name ("" when unnamed) and
// the source text of its type.
type param struct{ name, typ string }

func paramsOf(r *rewriteReq, fl *ast.FieldList) []param {
	var ps []param
	for _, f := range fl.List {
		t := r.src(f.Type.Pos(), f.Type.End())
		if len(f.Names) == 0 {
			ps = append(ps, param{"", t})
		}
		for _, n := range f.Names {
			ps = append(ps, param{n.Name, t})
		}
	}
	return ps
}

// printParams writes a parameter list as gopls prints the new signature:
// named neighbours with the same type share it ("a, c int").
func printParams(ps []param) string {
	var b strings.Builder
	for i, p := range ps {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p.name)
		if p.name != "" && i+1 < len(ps) && ps[i+1].name != "" && ps[i+1].typ == p.typ {
			continue
		}
		if p.name != "" {
			b.WriteByte(' ')
		}
		b.WriteString(p.typ)
	}
	return b.String()
}

// paramRewrites returns the parameter actions the request asks for.
func (s *server) paramRewrites(r *rewriteReq, only []string, invoked bool) []codeAction {
	asked := func(kind string) bool { return wants(only, kind) && (invoked || len(only) > 0) }
	if !asked(kindRemoveParam) && !asked(kindMoveLeft) && !asked(kindMoveRight) {
		return nil
	}
	if hasErrors(r.c) {
		return nil // gopls's change signature fails on a package with errors
	}
	info, ok := findParamAt(r)
	if !ok || info.field == nil || info.index < 0 || info.decl.Recv != nil || info.decl.Type.TypeParams != nil {
		return nil // (methods and generic functions are not offered)
	}
	ps := paramsOf(r, info.decl.Type.Params)
	variadic := false
	if fl := info.decl.Type.Params.List; len(fl) > 0 {
		_, variadic = fl[len(fl)-1].Type.(*ast.Ellipsis)
	}
	_, isEll := info.field.Type.(*ast.Ellipsis)
	var out []codeAction
	if asked(kindRemoveParam) && removable(r, info) {
		next := slices.Delete(slices.Clone(ps), info.index, info.index+1)
		if a, ok := s.changeSignature(r, info, ps, next, "Remove unused parameter", kindRemoveParam, variadic); ok {
			out = append(out, a)
		}
	}
	if asked(kindMoveLeft) && info.index > 0 && !isEll {
		next := slices.Clone(ps)
		next[info.index-1], next[info.index] = next[info.index], next[info.index-1]
		if a, ok := s.changeSignature(r, info, ps, next, "Move parameter left", kindMoveLeft, variadic); ok {
			out = append(out, a)
		}
	}
	if asked(kindMoveRight) && info.index < len(ps)-1 && !(info.index == len(ps)-2 && variadic) {
		next := slices.Clone(ps)
		next[info.index], next[info.index+1] = next[info.index+1], next[info.index]
		if a, ok := s.changeSignature(r, info, ps, next, "Move parameter right", kindMoveRight, variadic); ok {
			out = append(out, a)
		}
	}
	return out
}

// hasErrors reports whether the package has a syntax or type error.
func hasErrors(c *checked) bool {
	for _, ds := range c.diags {
		for _, d := range ds {
			if d.Source == "syntax" || d.Source == "compiler" {
				return true
			}
		}
	}
	return false
}

// removable reports whether the parameter is unused, by gopls's rules: the
// function has a body, and the parameter has no name, is "_", or is not
// used in the body.
func removable(r *rewriteReq, info paramAt) bool {
	if info.decl.Body == nil {
		return false
	}
	if len(info.field.Names) == 0 {
		return true
	}
	if info.name == nil {
		return false
	}
	// (A "_" parameter has a variable with no uses, so the check below
	// accepts it, as gopls's rule for "_" does.)
	obj := r.c.info.Defs[info.name]
	if obj == nil {
		return false
	}
	used := false
	ast.Inspect(info.decl.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && r.c.info.Uses[id] == obj {
			used = true
		}
		return !used
	})
	return !used
}

// changeSignature edits the declaration to the parameters next and each
// call to match: drop the argument of a removed parameter, or swap the
// arguments of two moved ones. It fails when a reference is not a direct
// call or an argument it touches may have effects.
func (s *server) changeSignature(r *rewriteReq, info paramAt, old, next []param, title, kind string, variadic bool) (codeAction, bool) {
	fn, ok := r.c.info.Defs[info.decl.Name].(*types.Func)
	if !ok {
		return codeAction{}, false
	}
	locs, ok := s.callRefs(r, fn)
	if !ok {
		return codeAction{}, false
	}
	changes := map[string][]textEdit{}
	pl := info.decl.Type.Params
	changes[r.uri] = append(changes[r.uri], r.edit(pl.Opening+1, pl.Closing, printParams(next)))
	removed := len(next) < len(old)
	files := map[string]*callFile{}
	type span struct {
		file     string
		pos, end token.Pos
	}
	var calls []span
	for _, l := range locs {
		file := uriPath(l.URI)
		cf := files[file]
		if cf == nil {
			text, ok := s.source(file)
			if !ok {
				return codeAction{}, false
			}
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, file, text, parser.SkipObjectResolution)
			if err != nil {
				return codeAction{}, false
			}
			cf = &callFile{rewriteReq{af: af, tf: fset.File(af.Pos()), text: text, uri: l.URI}}
			files[file] = cf
		}
		cr := &cf.r
		line := lineAt(cr.text, l.Range.Start.Line)
		off := offsetOf(cr.text, l.Range.Start.Line, byteCol(line, l.Range.Start.Character))
		call, ok := directCall(cr.af, cr.tf.Pos(off), fn.Name())
		if !ok {
			return codeAction{}, false
		}
		// A call inside another call to the function would get edits that
		// overlap the edit of the outer call.
		for _, sp := range calls {
			if sp.file == file && sp.pos < call.End() && call.Pos() < sp.end {
				return codeAction{}, false
			}
		}
		calls = append(calls, span{file, call.Pos(), call.End()})
		args := call.Args
		if !variadic && (len(args) != len(old) || call.Ellipsis.IsValid()) || variadic && len(args) < len(old)-1 {
			return codeAction{}, false // a multi-value call, or a call with errors
		}
		var es []textEdit
		if removed {
			i, j := info.index, info.index+1
			if variadic && i == len(old)-1 {
				j = len(args) // the variadic arguments
			}
			if i >= len(args) {
				continue // no argument for an empty variadic parameter
			}
			if !slices.ContainsFunc(args[i:j], func(e ast.Expr) bool { return !pure(e) }) {
				end := args[j-1].End()
				if j == len(args) && call.Ellipsis.IsValid() {
					end = call.Ellipsis + token.Pos(len("..."))
				}
				switch {
				case i > 0:
					es = append(es, cr.edit(args[i-1].End(), end, ""))
				case j < len(args):
					es = append(es, cr.edit(args[0].Pos(), args[j].Pos(), ""))
				default:
					es = append(es, cr.edit(args[0].Pos(), end, ""))
				}
			} else {
				return codeAction{}, false
			}
		} else {
			i := info.index
			if kind == kindMoveLeft {
				i--
			}
			a, b := args[i], args[i+1]
			if !pure(a) || !pure(b) {
				return codeAction{}, false
			}
			es = append(es, cr.edit(a.Pos(), a.End(), cr.src(b.Pos(), b.End())), cr.edit(b.Pos(), b.End(), cr.src(a.Pos(), a.End())))
		}
		changes[l.URI] = append(changes[l.URI], reprintCall(cr, call, es)...)
	}
	a := codeAction{Title: title, Kind: kind}
	a.Edit.Changes = changes
	return a, true
}

type callFile struct{ r rewriteReq }

// callRefs returns the references to fn in the workspace, without its
// declaration. It is false when fn is outside the workspace or the index
// cannot answer.
func (s *server) callRefs(r *rewriteReq, fn *types.Func) ([]location, bool) {
	var enc objectpath.Encoder
	k := objKey(&enc, fn)
	if k == "" {
		return nil, false
	}
	path := uriPath(r.uri)
	g, err := s.graphFor(path)
	if err != nil {
		return nil, false
	}
	inWS := false
	for _, id := range g.byPath[fn.Pkg().Path()] {
		if w := g.pkgs[id]; w != nil && w.main {
			inWS = true
		}
	}
	if !inWS {
		return nil, false
	}
	defer s.reading()()
	b := newLocs(s)
	if err := s.refsOf(g, []string{k}, mainOnly(g, scopeIDs(g, fn)), false, b); err != nil {
		return nil, false
	}
	return b.result(), true
}

// directCall returns the call whose function is the identifier name at
// pos, as f(...) or pkg.f(...).
func directCall(af *ast.File, pos token.Pos, name string) (*ast.CallExpr, bool) {
	path, _ := astutil.PathEnclosingInterval(af, pos, pos+token.Pos(len(name)))
	if len(path) < 2 {
		return nil, false
	}
	id, ok := path[0].(*ast.Ident)
	if !ok || id.Name != name {
		return nil, false
	}
	var fun ast.Expr = id
	parent := path[1]
	if sel, ok := parent.(*ast.SelectorExpr); ok && sel.Sel == id {
		if len(path) < 3 {
			return nil, false
		}
		fun, parent = sel, path[2]
	}
	call, ok := parent.(*ast.CallExpr)
	if !ok || call.Fun != fun {
		return nil, false
	}
	return call, true
}

// pure reports whether evaluating e has no effects and cannot panic, so
// dropping it or changing its order keeps the program's behavior: names,
// literals, function literals, field and package selections, and
// operators that cannot panic.
func pure(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident, *ast.BasicLit, *ast.FuncLit:
		return true
	case *ast.ParenExpr:
		return pure(e.X)
	case *ast.SelectorExpr:
		return pure(e.X)
	case *ast.UnaryExpr:
		return e.Op != token.ARROW && pure(e.X)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.QUO, token.REM, token.SHL, token.SHR:
			return false
		}
		return pure(e.X) && pure(e.Y)
	case *ast.CompositeLit:
		for _, el := range e.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if !pure(kv.Key) || !pure(kv.Value) {
					return false
				}
			} else if !pure(el) {
				return false
			}
		}
		return true
	}
	return false
}

// reprintCall turns the edits es of a call on one line into one edit that
// prints the new call as go/printer does, as gopls's inliner prints the
// calls it rewrites (Rec(n-1, x) becomes Rec(n - 1)). A call over several
// lines, or with a comment inside, keeps es.
func reprintCall(r *rewriteReq, call *ast.CallExpr, es []textEdit) []textEdit {
	p, e := r.tf.PositionFor(call.Pos(), false), r.tf.PositionFor(call.End(), false)
	if p.Line != e.Line || len(es) == 0 {
		return es
	}
	for _, cg := range r.af.Comments {
		if cg.Pos() >= call.Pos() && cg.End() <= call.End() {
			return es
		}
	}
	// Apply es to the text of the call: es are in order and on its line.
	line := p.Line - 1
	text := lineAt(r.text, line)
	var b bytes.Buffer
	last := p.Column - 1
	for _, ed := range es {
		s, t := byteCol(text, ed.Range.Start.Character), byteCol(text, ed.Range.End.Character)
		if s < last {
			return es // the edits overlap or are out of order
		}
		b.Write(text[last:s])
		b.WriteString(ed.NewText)
		last = t
	}
	b.Write(text[last : e.Column-1])
	x, err := parser.ParseExpr(b.String())
	if err != nil {
		return es
	}
	var out bytes.Buffer
	if format.Node(&out, token.NewFileSet(), x) != nil {
		return es
	}
	return []textEdit{r.edit(call.Pos(), call.End(), out.String())}
}
