package goplz

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

type codeAction struct {
	Title       string    `json:"title"`
	Kind        string    `json:"kind"`
	Diagnostics []lspDiag `json:"diagnostics,omitempty"`
	IsPreferred bool      `json:"isPreferred,omitempty"`
	Edit        struct {
		Changes map[string][]textEdit `json:"changes"`
	} `json:"edit"`
}

// lspDiag is a diagnostic as the protocol sends it.
type lspDiag struct {
	Range    lspRange `json:"range"`
	Severity int      `json:"severity"`
	Source   string   `json:"source"`
	Message  string   `json:"message"`
}

// codeActionKinds are the kinds codeActions can return.
var codeActionKinds = []string{"quickfix", "source.organizeImports", "refactor.extract", "refactor.rewrite"}

// wants reports whether the client asked for actions of kind (only is the
// context.only filter; empty means every kind).
func wants(only []string, kind string) bool {
	if len(only) == 0 {
		return true
	}
	for _, o := range only {
		if kind == o || strings.HasPrefix(kind, o+".") {
			return true
		}
	}
	return false
}

// invoked is a request the user made (triggerKind Invoked), not one sent as
// the cursor moves.
func (s *server) codeActions(uri, path string, rng lspRange, only []string, invoked bool) (any, error) {
	out := []codeAction{}
	if wants(only, "quickfix") {
		qs, err := s.quickFixes(uri, path, rng)
		if err != nil {
			return nil, err
		}
		out = append(out, qs...)
	}
	if wants(only, "source.organizeImports") {
		// An explicit request (on save, or a command) may wait for go
		// list; the actions offered at the cursor may not.
		es, err := s.organizeImports(path, len(only) > 0)
		if err != nil {
			return nil, err
		}
		if len(es) > 0 {
			a := codeAction{Title: "Organize Imports", Kind: "source.organizeImports"}
			a.Edit.Changes = map[string][]textEdit{uri: es}
			out = append(out, a)
		}
	}
	out = append(out, s.extractFunctions(uri, path, rng, only)...)
	out = append(out, s.extractVariables(uri, path, rng, only)...)
	if wants(only, "refactor.rewrite.fillStruct") {
		if a, ok := s.fillStruct(uri, path, rng); ok {
			out = append(out, a)
		}
	}
	out = append(out, s.rewrites(uri, path, rng, only, invoked)...)
	return out, nil
}

// overlaps reports whether the diagnostic d touches the range r (lines and
// byte columns of d; r in the client's columns, compared by line only when
// the lines differ).
func overlaps(d diag, text []byte, r lspRange) bool {
	dr := rangeOf(text, d.Line, d.Col, d.EndLine, d.EndCol)
	before := func(a, b lspPos) bool { return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character }
	return !before(dr.End, r.Start) && !before(r.End, dr.Start)
}

// quickFixes returns the fixes of the diagnostics in rng: missing and
// unused imports, undefined names, missing methods and missing return
// values from the type check of the open file, and the suggested fixes of
// the analyzers.
func (s *server) quickFixes(uri, path string, rng lspRange) ([]codeAction, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, err
	}
	text := c.text[path]
	af := c.files[path]
	if text == nil || af == nil {
		return nil, nil
	}
	out := []codeAction{}
	toLSP := func(d diag) lspDiag {
		sev := d.Severity
		if sev == 0 {
			sev = 1
		}
		return lspDiag{Range: rangeOf(text, d.Line, d.Col, d.EndLine, d.EndCol), Severity: sev, Source: d.Source, Message: d.Msg}
	}
	tf := c.fset.File(af.Pos())
	for _, d := range c.diags[path] {
		if !overlaps(d, text, rng) && !inExprAt(af, tf, text, d, rng) {
			continue
		}
		switch {
		case strings.HasPrefix(d.Msg, "undefined: "):
			name := strings.TrimPrefix(d.Msg, "undefined: ")
			off := offsetOf(text, d.Line, d.Col)
			if !token.IsIdentifier(name) || off >= len(text) {
				continue
			}
			// A name that is not X in X.Sel: declare it.
			if !isPkgUse(af, tf.Pos(off), name) {
				if a, ok := s.declareUndefined(c, uri, af, text, tf.Pos(off), name); ok {
					a.Diagnostics = []lspDiag{toLSP(d)}
					out = append(out, a)
				}
				continue
			}
			sels := selectorsOf(af, name)
			if len(sels) == 0 {
				continue
			}
			n := 0
			for _, p := range s.importCandidates(path, name, false) {
				if n == 3 {
					break
				}
				if !s.exportsAll(p, path, sels) {
					continue
				}
				es := importEdits(path, text, p, "")
				if len(es) == 0 {
					continue
				}
				a := codeAction{Title: "Add import: " + strconv.Quote(p), Kind: "quickfix", Diagnostics: []lspDiag{toLSP(d)}, IsPreferred: n == 0}
				a.Edit.Changes = map[string][]textEdit{uri: es}
				out = append(out, a)
				n++
			}
		case strings.Contains(d.Msg, " does not implement ") && strings.Contains(d.Msg, "(missing method "):
			if off := offsetOf(text, d.Line, d.Col); off < len(text) {
				if a, ok := s.declareMissingMethods(c, uri, path, af, tf.Pos(off)); ok {
					a.Diagnostics = []lspDiag{toLSP(d)}
					out = append(out, a)
				}
			}
		case strings.HasPrefix(d.Msg, "not enough return values"):
			if off := offsetOf(text, d.Line, d.Col); off < len(text) {
				if a, ok := fillReturns(c, uri, af, text, tf.Pos(off)); ok {
					a.Diagnostics = []lspDiag{toLSP(d)}
					out = append(out, a)
				}
			}
		case strings.HasSuffix(d.Msg, " imported and not used") || strings.Contains(d.Msg, " imported as ") && strings.HasSuffix(d.Msg, " and not used"):
			p, err := strconv.Unquote(strings.Fields(d.Msg)[0])
			if err != nil {
				continue
			}
			name := ""
			for _, spec := range af.Imports {
				if q, _ := strconv.Unquote(spec.Path.Value); q == p && spec.Name != nil {
					name = spec.Name.Name
				}
			}
			es := importEdits(path, text, "", p+"\x00"+name)
			if len(es) == 0 {
				continue
			}
			a := codeAction{Title: "Remove import: " + strconv.Quote(p), Kind: "quickfix", Diagnostics: []lspDiag{toLSP(d)}, IsPreferred: true}
			a.Edit.Changes = map[string][]textEdit{uri: es}
			out = append(out, a)
		}
	}
	// Suggested fixes of the analyzers, while the file is as they saw it.
	if d := s.docs[path]; d == nil || s.workerVer[c.meta.ID][path] == d.version {
		for _, d := range s.worker[c.meta.ID][path] {
			if len(d.Fixes) == 0 || !overlaps(d, text, rng) {
				continue
			}
			for _, f := range d.Fixes {
				a := codeAction{Title: f.Msg, Kind: "quickfix", Diagnostics: []lspDiag{toLSP(d)}}
				a.Edit.Changes = map[string][]textEdit{}
				ok := true
				for _, e := range f.Edits {
					t, found := s.source(e.File)
					if !found {
						ok = false
						break
					}
					u := pathURI(clientPath(e.File))
					if e.File == path {
						u = uri
					}
					a.Edit.Changes[u] = append(a.Edit.Changes[u], textEdit{Range: rangeOf(t, e.Line, e.Col, e.EndLine, e.EndCol), NewText: e.NewText})
				}
				if ok && len(a.Edit.Changes) > 0 {
					out = append(out, a)
				}
			}
		}
	}
	return out, nil
}

// selectorsOf returns the names selected from name in the file: Sel in
// every name.Sel.
func selectorsOf(af *ast.File, name string) map[string]bool {
	sels := map[string]bool{}
	ast.Inspect(af, func(n ast.Node) bool {
		if se, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := se.X.(*ast.Ident); ok && x.Name == name && se.Sel.Name != "_" {
				sels[se.Sel.Name] = true
			}
		}
		return true
	})
	return sels
}

// isPkgUse reports whether the identifier name at pos is the X of a
// selector expression.
func isPkgUse(af *ast.File, pos token.Pos, name string) bool {
	found := false
	ast.Inspect(af, func(n ast.Node) bool {
		if found {
			return false
		}
		if se, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := se.X.(*ast.Ident); ok && x.Name == name && x.Pos() == pos {
				found = true
			}
		}
		return n == nil || n.Pos() <= pos && pos < n.End()
	})
	return found
}

// importEdits returns the edits that add the import add or remove the
// import remove ("path\x00name") in text, grouped as organizeImports
// groups them.
func importEdits(path string, text []byte, add, remove string) []textEdit {
	// Only the package clause and the imports: the rest of the file may not
	// parse while it is typed.
	n := headerLen(text)
	if n < 0 {
		return nil
	}
	head := text[:n]
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, path, head, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	if add != "" && !astutil.AddImport(fset, af, add) {
		return nil
	}
	if remove != "" {
		p, name, _ := strings.Cut(remove, "\x00")
		if !astutil.DeleteNamedImport(fset, af, name, p) {
			return nil
		}
	}
	var b bytes.Buffer
	if err := format.Node(&b, fset, af); err != nil {
		return nil
	}
	out := groupImports(b.Bytes())
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	if !bytes.HasSuffix(head, []byte("\n")) {
		head = append(slices.Clip(head), '\n')
	}
	return edits(head, out)
}

// headerLen returns the length of the package clause and import
// declarations of src, up to the line after the last import.
func headerLen(src []byte) int {
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "", src, parser.ImportsOnly|parser.ParseComments)
	if af == nil || err != nil && len(af.Imports) == 0 && af.Name == nil {
		return -1
	}
	end := af.Name.End()
	for _, d := range af.Decls {
		end = max(end, d.End())
	}
	off := fset.PositionFor(end, false).Offset
	if i := bytes.IndexByte(src[off:], '\n'); i >= 0 {
		return off + i + 1
	}
	return len(src)
}

// fillStruct offers to fill the empty struct literal at rng with every
// field and its zero value.
func (s *server) fillStruct(uri, path string, rng lspRange) (codeAction, bool) {
	var a codeAction
	c, err := s.checkedFor(path)
	if err != nil {
		return a, false
	}
	text, af := c.text[path], c.files[path]
	if text == nil || af == nil {
		return a, false
	}
	tf := c.fset.File(af.Pos())
	off := offsetOf(text, rng.Start.Line, byteCol(lineAt(text, rng.Start.Line), rng.Start.Character))
	if off > len(text) {
		return a, false
	}
	nodes, _ := astutil.PathEnclosingInterval(af, tf.Pos(off), tf.Pos(off))
	var cl *ast.CompositeLit
	for _, n := range nodes {
		if x, ok := n.(*ast.CompositeLit); ok {
			cl = x
			break
		}
	}
	if cl == nil || cl.Type == nil || len(cl.Elts) > 0 || !cl.Rbrace.IsValid() {
		return a, false
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if types.CheckExpr(c.fset, c.pkg, cl.Pos(), cl.Type, info) != nil {
		return a, false
	}
	tv, ok := info.Types[cl.Type]
	if !ok || tv.Type == nil {
		return a, false
	}
	st, ok := tv.Type.Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 {
		return a, false
	}
	qual := fileQualifier(c, af)
	line := tf.PositionFor(cl.Pos(), false).Line - 1
	ls := lineAt(text, line)
	indent := ls[:len(ls)-len(bytes.TrimLeft(ls, " \t"))]
	var b strings.Builder
	b.WriteString("{\n")
	n := 0
	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Exported() && f.Pkg() != c.pkg {
			continue
		}
		fmtWrite(&b, string(indent), "\t", f.Name(), ": ", zeroValue(f.Type(), qual), ",\n")
		n++
	}
	if n == 0 {
		return a, false
	}
	b.Write(indent)
	b.WriteString("}")
	lb, rb := tf.Offset(cl.Lbrace), tf.Offset(cl.Rbrace)+1
	r := rangeOf(text, tf.PositionFor(cl.Lbrace, false).Line-1, lb-offsetOf(text, tf.PositionFor(cl.Lbrace, false).Line-1, 0), tf.PositionFor(cl.Rbrace, false).Line-1, rb-offsetOf(text, tf.PositionFor(cl.Rbrace, false).Line-1, 0))
	a = codeAction{Title: "Fill " + types.TypeString(tv.Type, qual), Kind: "refactor.rewrite.fillStruct"}
	a.Edit.Changes = map[string][]textEdit{uri: {{Range: r, NewText: b.String()}}}
	return a, true
}

func fmtWrite(b *strings.Builder, parts ...string) {
	for _, p := range parts {
		b.WriteString(p)
	}
}

// fileQualifier names packages as the file imports them.
func fileQualifier(c *checked, af *ast.File) types.Qualifier {
	names := map[*types.Package]string{}
	if fs := c.info.Scopes[af]; fs != nil {
		for _, n := range fs.Names() {
			if pn, ok := fs.Lookup(n).(*types.PkgName); ok {
				names[pn.Imported()] = pn.Name()
			}
		}
	}
	return func(p *types.Package) string {
		if p == c.pkg {
			return ""
		}
		if n, ok := names[p]; ok {
			return n
		}
		return p.Name()
	}
}

// zeroValue returns Go source for the zero value of t.
func zeroValue(t types.Type, qual types.Qualifier) string {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return "false"
		case u.Info()&types.IsString != 0:
			return `""`
		case u.Info()&types.IsNumeric != 0:
			return "0"
		}
		return "nil"
	case *types.Struct, *types.Array:
		return types.TypeString(t, qual) + "{}"
	case *types.TypeParam:
		return "*new(" + types.TypeString(t, qual) + ")"
	}
	return "nil"
}
