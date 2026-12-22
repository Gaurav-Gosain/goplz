package goplz

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"
)

// LSP symbol kinds.
const (
	skFile        = 1
	skModule      = 2
	skPackage     = 4
	skClass       = 5
	skMethod      = 6
	skField       = 8
	skConstructor = 9
	skInterface   = 11
	skFunction    = 12
	skVariable    = 13
	skConstant    = 14
	skStruct      = 23
	skTypeParam   = 26
)

type docSymbol struct {
	Name           string      `json:"name"`
	Detail         string      `json:"detail,omitempty"`
	Kind           int         `json:"kind"`
	Range          lspRange    `json:"range"`
	SelectionRange lspRange    `json:"selectionRange"`
	Children       []docSymbol `json:"children,omitempty"`
}

// documentSymbols lists the declarations of a file from its syntax alone.
func (s *server) documentSymbols(path string) (any, error) {
	text, ok := s.source(path)
	if !ok {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, path, text, parser.SkipObjectResolution)
	if af == nil {
		return []docSymbol{}, nil
	}
	rng := func(a, b token.Pos) lspRange {
		p, q := fset.PositionFor(a, false), fset.PositionFor(b, false)
		return rangeOf(text, p.Line-1, p.Column-1, q.Line-1, q.Column-1)
	}
	out := []docSymbol{}
	for _, d := range af.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			sym := docSymbol{Name: d.Name.Name, Kind: skFunction, Range: rng(d.Pos(), d.End()), SelectionRange: rng(d.Name.Pos(), d.Name.End())}
			sym.Detail = exprString(fset, text, d.Type)
			if d.Recv != nil && len(d.Recv.List) > 0 {
				sym.Kind = skMethod
				sym.Name = "(" + recvString(d.Recv.List[0].Type) + ")." + d.Name.Name
			}
			out = append(out, sym)
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					sym := docSymbol{Name: sp.Name.Name, Kind: skClass, Range: rng(sp.Pos(), sp.End()), SelectionRange: rng(sp.Name.Pos(), sp.Name.End())}
					switch t := sp.Type.(type) {
					case *ast.StructType:
						sym.Kind, sym.Detail = skStruct, "struct{...}"
						for _, f := range t.Fields.List {
							for _, n := range fieldNames(f) {
								sym.Children = append(sym.Children, docSymbol{Name: n.Name, Kind: skField, Detail: exprString(fset, text, f.Type), Range: rng(f.Pos(), f.End()), SelectionRange: rng(n.Pos(), n.End())})
							}
						}
					case *ast.InterfaceType:
						sym.Kind, sym.Detail = skInterface, "interface{...}"
						for _, f := range t.Methods.List {
							for _, n := range f.Names {
								sym.Children = append(sym.Children, docSymbol{Name: n.Name, Kind: skMethod, Detail: exprString(fset, text, f.Type), Range: rng(f.Pos(), f.End()), SelectionRange: rng(n.Pos(), n.End())})
							}
						}
					default:
						sym.Detail = exprString(fset, text, sp.Type)
					}
					out = append(out, sym)
				case *ast.ValueSpec:
					kind := skVariable
					if d.Tok == token.CONST {
						kind = skConstant
					}
					for _, n := range sp.Names {
						if n.Name == "_" {
							continue
						}
						sym := docSymbol{Name: n.Name, Kind: kind, Range: rng(sp.Pos(), sp.End()), SelectionRange: rng(n.Pos(), n.End())}
						if sp.Type != nil {
							sym.Detail = exprString(fset, text, sp.Type)
						}
						out = append(out, sym)
					}
				}
			}
		}
	}
	return out, nil
}

func fieldNames(f *ast.Field) []*ast.Ident {
	if len(f.Names) > 0 {
		return f.Names
	}
	// An embedded field is named by its type.
	t := f.Type
	if st, ok := t.(*ast.StarExpr); ok {
		t = st.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	switch t := t.(type) {
	case *ast.Ident:
		return []*ast.Ident{t}
	case *ast.SelectorExpr:
		return []*ast.Ident{t.Sel}
	}
	return nil
}

func recvString(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return "*" + recvString(e.X)
	case *ast.IndexExpr:
		return recvString(e.X)
	case *ast.IndexListExpr:
		return recvString(e.X)
	case *ast.Ident:
		return e.Name
	}
	return "?"
}

func exprString(fset *token.FileSet, text []byte, e ast.Node) string {
	if e == nil {
		return ""
	}
	a, b := fset.PositionFor(e.Pos(), false).Offset, fset.PositionFor(e.End(), false).Offset
	if a < 0 || b > len(text) || a > b {
		return ""
	}
	return strings.Join(strings.Fields(string(text[a:b])), " ")
}

// ----- workspace symbols -----

type symRec struct {
	Name, Container string
	Kind            int
	F, L, C, U      int
}

type symInfo struct {
	Name          string   `json:"name"`
	Kind          int      `json:"kind"`
	Location      location `json:"location"`
	ContainerName string   `json:"containerName,omitempty"`
}

// symbolsOf lists the package-level declarations, methods and fields of a
// checked package for its index.
func symbolsOf(c *checked, fileIdx func(string) int) []symRec {
	var out []symRec
	if c.pkg == nil {
		return nil
	}
	add := func(name, container string, kind int, pos token.Pos) {
		p := c.fset.PositionFor(pos, false)
		out = append(out, symRec{Name: name, Container: container, Kind: kind, F: fileIdx(p.Filename), L: p.Line - 1, C: p.Column - 1})
	}
	scope := c.pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		switch o := obj.(type) {
		case *types.Func:
			add(name, c.pkg.Path(), skFunction, o.Pos())
		case *types.Var:
			add(name, c.pkg.Path(), skVariable, o.Pos())
		case *types.Const:
			add(name, c.pkg.Path(), skConstant, o.Pos())
		case *types.TypeName:
			kind := skClass
			switch u := o.Type().Underlying().(type) {
			case *types.Struct:
				kind = skStruct
				for i := range u.NumFields() {
					f := u.Field(i)
					if f.Pkg() == c.pkg {
						add(f.Name(), c.pkg.Path()+"."+name, skField, f.Pos())
					}
				}
			case *types.Interface:
				kind = skInterface
				for i := range u.NumExplicitMethods() {
					m := u.ExplicitMethod(i)
					add(m.Name(), c.pkg.Path()+"."+name, skMethod, m.Pos())
				}
			}
			add(name, c.pkg.Path(), kind, o.Pos())
			if n, ok := o.Type().(*types.Named); ok {
				for i := range n.NumMethods() {
					m := n.Method(i)
					add(m.Name(), c.pkg.Path()+"."+name, skMethod, m.Pos())
				}
			}
		}
	}
	return out
}

// fuzzyScore scores name against query: 0 means no match. Every rune of
// the query must appear in order (case-insensitive); a prefix, a case
// match and adjacent runes score higher.
func fuzzyScore(query, name string) int {
	return newFuzzyQuery(query).score([]byte(name))
}

// fuzzyQuery is a query of fuzzyScore with its runes decoded once: scoring
// a name allocates nothing.
type fuzzyQuery struct {
	s string
	r []rune
}

func newFuzzyQuery(q string) fuzzyQuery { return fuzzyQuery{q, []rune(q)} }

// score is fuzzyScore(q.s, string(name)).
func (q fuzzyQuery) score(name []byte) int {
	if q.s == "" {
		return 1
	}
	score, qi, run := 0, 0, 0
	var prev rune
	for i := 0; i < len(name) && qi < len(q.r); {
		c, w := utf8.DecodeRune(name[i:])
		if unicode.ToLower(c) == unicode.ToLower(q.r[qi]) {
			s := 1 + run
			if c == q.r[qi] {
				s++
			}
			if i == 0 || !unicode.IsLetter(prev) || unicode.IsUpper(c) && !unicode.IsUpper(prev) {
				s += 2 // the start of a word
			}
			score += s
			qi++
			run++
		} else {
			run = 0
		}
		prev = c
		i += w
	}
	if qi < len(q.r) {
		return 0
	}
	if equalFoldBytes(q.s, name) {
		score += 100
	} else if hasPrefixLower(name, q.s) {
		score += 20
	}
	return score
}

// equalFoldBytes is strings.EqualFold(s, string(b)).
func equalFoldBytes(s string, b []byte) bool {
	for s != "" && len(b) > 0 {
		r1, w1 := utf8.DecodeRuneInString(s)
		r2, w2 := utf8.DecodeRune(b)
		if r1 != r2 && !foldEq(r1, r2) {
			return false
		}
		s, b = s[w1:], b[w2:]
	}
	return s == "" && len(b) == 0
}

// foldEq reports whether r1 and r2 are equal under simple Unicode case
// folding, as strings.EqualFold compares them.
func foldEq(r1, r2 rune) bool {
	for r := unicode.SimpleFold(r1); r != r1; r = unicode.SimpleFold(r) {
		if r == r2 {
			return true
		}
	}
	return false
}

// hasPrefixLower is strings.HasPrefix(strings.ToLower(string(b)),
// strings.ToLower(prefix)).
func hasPrefixLower(b []byte, prefix string) bool {
	for prefix != "" {
		if len(b) == 0 {
			return false
		}
		r1, w1 := utf8.DecodeRuneInString(prefix)
		r2, w2 := utf8.DecodeRune(b)
		if unicode.ToLower(r1) != unicode.ToLower(r2) {
			return false
		}
		prefix, b = prefix[w1:], b[w2:]
	}
	return true
}

func (s *server) workspaceSymbols(query string) (any, error) {
	var g *graph
	for path := range s.docs {
		var err error
		if g, err = s.graphFor(path); err == nil {
			break
		}
	}
	if g == nil {
		return []symInfo{}, nil
	}
	defer s.reading()()
	idxs, err := s.indexes(g, g.mainIDs(), true)
	type hit struct {
		score int
		sym   symInfo
	}
	var hits []hit
	seen := map[locKey]bool{}
	q := newFuzzyQuery(query)
	var qual []byte // reused: scoring a symbol allocates nothing
	for _, sg := range idxs {
		for i := range sg.n[secSyms] {
			r := sg.sym(i)
			sc := q.score(r.Name)
			if sc == 0 {
				// Also match the qualified name, as gopls does with
				// "pkg.Name" queries.
				c := r.Container
				if j := bytes.LastIndexByte(c, '/'); j >= 0 {
					c = c[j+1:]
				}
				qual = append(append(append(qual[:0], c...), '.'), r.Name...)
				if sc = q.score(qual); sc == 0 {
					continue
				}
			}
			name := string(r.Name)
			file := sg.file(r.F)
			k := locKey{file, r.L, r.U}
			if seen[k] {
				continue
			}
			seen[k] = true
			hits = append(hits, hit{sc, symInfo{Name: name, Kind: r.Kind, ContainerName: string(r.Container),
				Location: location{URI: pathURI(file), Range: lspRange{Start: lspPos{r.L, r.U}, End: lspPos{r.L, r.U + utf16Len(name)}}}}})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].sym.Name < hits[j].sym.Name
	})
	out := []symInfo{}
	for i := 0; i < len(hits) && i < 100; i++ {
		out = append(out, hits[i].sym)
	}
	return out, err
}

func itoa2(i int) string {
	var b [20]byte
	n := len(b)
	if i == 0 {
		return "0"
	}
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	return string(b[n:])
}

// ----- completion -----

type compItem struct {
	Label    string `json:"label"`
	Kind     int    `json:"kind"`
	Detail   string `json:"detail,omitempty"`
	SortText string `json:"sortText,omitempty"`
	TextEdit *struct {
		Range   lspRange `json:"range"`
		NewText string   `json:"newText"`
	} `json:"textEdit,omitempty"`
	// AdditionalTextEdits add the import of a package the file does not
	// import yet, or remove "x." for a postfix completion.
	AdditionalTextEdits []textEdit `json:"additionalTextEdits,omitempty"`
	// InsertTextFormat is 2 when NewText is a snippet ($0, ${1:}).
	InsertTextFormat int           `json:"insertTextFormat,omitempty"`
	LabelDetails     *labelDetails `json:"labelDetails,omitempty"`
}

type labelDetails struct {
	Detail      string `json:"detail,omitempty"`
	Description string `json:"description,omitempty"`
}

// LSP completion item kinds.
const (
	ckMethod    = 2
	ckFunction  = 3
	ckField     = 5
	ckVariable  = 6
	ckInterface = 8
	ckModule    = 9
	ckConstant  = 21
	ckStruct    = 22
	ckClass     = 7
	ckKeyword   = 14
	ckSnippet   = 15
)

// itemDetail is the detail of a completion item as gopls writes it: the
// type, with struct{...} and interface{...} for the body of a type.
func itemDetail(obj types.Object, q types.Qualifier) string {
	switch o := obj.(type) {
	case *types.TypeName:
		u := o.Type().Underlying()
		if types.IsInterface(u) {
			return "interface{...}"
		}
		if _, ok := u.(*types.Struct); ok {
			return "struct{...}"
		}
		return types.TypeString(u, q)
	case *types.Var:
		if _, ok := o.Type().(*types.Struct); ok {
			return "struct{...}"
		}
	}
	return types.TypeString(obj.Type(), q)
}

func itemKind(obj types.Object) int {
	switch o := obj.(type) {
	case *types.Func:
		if o.Type().(*types.Signature).Recv() != nil {
			return ckMethod
		}
		return ckFunction
	case *types.Var:
		if o.IsField() {
			return ckField
		}
		return ckVariable
	case *types.Const:
		return ckConstant
	case *types.PkgName:
		return ckModule
	case *types.TypeName:
		switch o.Type().Underlying().(type) {
		case *types.Interface:
			return ckInterface
		case *types.Struct:
			return ckStruct
		}
		return ckClass
	case *types.Builtin:
		return ckFunction
	}
	return ckVariable
}

func (s *server) completion(path string, pos lspPos) (any, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, err
	}
	af, text := c.files[path], c.text[path]
	if af == nil || text == nil {
		return nil, nil
	}
	off := offsetOf(text, pos.Line, byteCol(lineAt(text, pos.Line), pos.Character))
	tf := c.fset.File(af.Pos())
	p := tf.Pos(off)
	// The identifier being typed: the run of identifier bytes before the cursor.
	start := off
	for start > 0 && isIdentByte(text[start-1]) && text[start-1] < 0x80 {
		start--
	}
	prefix := string(text[start:off])
	line := pos.Line
	// The item replaces the whole identifier under the cursor, as gopls's
	// does: the part after the cursor too.
	end := off
	for end < len(text) && isIdentByte(text[end]) && text[end] < 0x80 {
		end++
	}
	repl := rangeOf(text, line, start-offsetOf(text, line, 0), line, end-offsetOf(text, line, 0))
	snip := s.snippets.Load()
	qual := func(q *types.Package) string {
		if q == c.pkg {
			return ""
		}
		return q.Name()
	}
	var cands []types.Object
	pathNodes, _ := astutil.PathEnclosingInterval(af, tf.Pos(start), tf.Pos(start))
	var sel *ast.SelectorExpr
	for _, n := range pathNodes {
		if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Pos() <= tf.Pos(start) && tf.Pos(start) <= se.Sel.End() {
			sel = se
			break
		}
	}
	if sel == nil && start > 0 && text[start-1] == '.' {
		// "x." with nothing after it parses as a selector with a missing name.
		for _, n := range pathNodes {
			if se, ok := n.(*ast.SelectorExpr); ok {
				sel = se
				break
			}
		}
	}
	var importPath string // the package of an unimported X in X.Sel
	var srcs []srcMember  // its members read from source, when it is not listed
	if sel != nil {
		cands = members(c, sel.X, p)
		if x, ok := sel.X.(*ast.Ident); ok && len(cands) == 0 && unresolved(c, pathNodes, x, p) {
			importPath, cands, srcs = s.unimportedMembers(c, path, x.Name)
		}
	} else {
		cands = inScope(c, pathNodes, p)
	}
	type scored struct {
		name  string
		obj   types.Object // nil for a member read from source
		src   srcMember
		score int
	}
	var sc []scored
	seen := map[string]bool{}
	for _, o := range cands {
		if o == nil || seen[o.Name()] || o.Name() == "_" {
			continue
		}
		if sel != nil && !o.Exported() && o.Pkg() != c.pkg {
			continue
		}
		f := fuzzyScore(prefix, o.Name())
		if f == 0 {
			continue
		}
		seen[o.Name()] = true
		sc = append(sc, scored{name: o.Name(), obj: o, score: f})
	}
	for _, m := range srcs {
		if seen[m.name] {
			continue
		}
		if f := fuzzyScore(prefix, m.name); f > 0 {
			seen[m.name] = true
			sc = append(sc, scored{name: m.name, src: m, score: f})
		}
	}
	sort.SliceStable(sc, func(i, j int) bool {
		if sc[i].score != sc[j].score {
			return sc[i].score > sc[j].score
		}
		if sel != nil {
			return false // members keep their order: fields, then methods
		}
		return sc[i].name < sc[j].name
	})
	items := []compItem{}
	for i, x := range sc {
		if i >= 100 {
			break
		}
		it := compItem{Label: x.name, SortText: itoa5(i)}
		if x.obj == nil {
			it.Kind, it.Detail = x.src.kind, x.src.detail
		} else {
			it.Kind = itemKind(x.obj)
			if _, ok := x.obj.(*types.PkgName); !ok {
				it.Detail = itemDetail(x.obj, qual)
			}
		}
		newText := x.name
		if snip {
			it.InsertTextFormat = 2
			if f, ok := x.obj.(*types.Func); ok && (end >= len(text) || text[end] != '(') {
				// A call with the cursor in its parentheses, as gopls
				// writes it with placeholders off.
				if f.Type().(*types.Signature).Params().Len() == 0 {
					newText += "()"
				} else {
					newText += "(${1:})"
				}
			}
		}
		it.TextEdit = &struct {
			Range   lspRange `json:"range"`
			NewText string   `json:"newText"`
		}{repl, newText}
		if importPath != "" {
			if it.AdditionalTextEdits = importEdits(path, text, importPath, ""); it.AdditionalTextEdits == nil {
				continue
			}
			it.Detail += " (from " + strconv.Quote(importPath) + ")"
		}
		items = append(items, it)
	}
	if sel != nil && snip && importPath == "" {
		// Postfix completions of x. after its members.
		for _, it := range s.postfixItems(c, af, pathNodes, sel, path, text, prefix, repl, p, qual) {
			if len(items) >= 100 {
				break
			}
			it.SortText = itoa5(len(items))
			items = append(items, it)
		}
	}
	if sel == nil && prefix != "" {
		// Packages the file does not import yet, after the names in scope.
		items = append(items, s.unimportedPackages(c, af, pathNodes, path, text, prefix, repl, p, len(items))...)
	}
	return map[string]any{"isIncomplete": len(sc) > 100, "items": items}, nil
}

// unresolved reports whether x names nothing at p: an unimported package.
func unresolved(c *checked, path []ast.Node, x *ast.Ident, p token.Pos) bool {
	if c.info.Uses[x] != nil || c.info.Defs[x] != nil {
		return false
	}
	for _, o := range inScope(c, path, p) {
		if o != nil && o.Name() == x.Name {
			return false
		}
	}
	return true
}

// unimportedMembers returns the exported members of the package that
// X.Sel with X == name refers to when the file does not import X, chosen as
// gopls does (memberChoices). A package the realm has listed gives typed
// members; another one gives the members read from its source files.
// Completion runs no go list and no type check here.
func (s *server) unimportedMembers(c *checked, file, name string) (string, []types.Object, []srcMember) {
	meta, err := s.metaFor(file)
	if err != nil {
		return "", nil, nil
	}
	choices, sibling := s.memberChoices(c, file, name)
	for i, p := range choices {
		r := s.getRealm()
		r.mu.Lock()
		var pkg *types.Package
		if r.listedPath(p) {
			pkg, _ = r.load(meta.Dir, p, map[string]bool{})
		}
		r.mu.Unlock()
		if pkg != nil {
			var out []types.Object
			for _, n := range pkg.Scope().Names() {
				if o := pkg.Scope().Lookup(n); o.Exported() {
					out = append(out, o)
				}
			}
			return p, out, nil
		}
		if ms, ok := s.sourceMembers(c, file, p); ok {
			return p, nil, ms
		}
		if i < sibling {
			// The package imports this one elsewhere: members of another
			// package of that name would be wrong.
			return "", nil, nil
		}
	}
	return "", nil, nil
}

// maxUnimported bounds the completions of packages the file does not import.
const maxUnimported = 20

// unimportedPackages completes prefix with the names of packages that the
// file does not import: the standard library and the packages of the
// workspace graph. Each item adds the import.
func (s *server) unimportedPackages(c *checked, af *ast.File, nodes []ast.Node, path string, text []byte, prefix string, repl lspRange, p token.Pos, n int) []compItem {
	taken := map[string]bool{}
	for _, o := range inScope(c, nodes, p) {
		if o != nil {
			taken[o.Name()] = true
		}
	}
	imported := map[string]bool{}
	for _, spec := range af.Imports {
		if q, err := strconv.Unquote(spec.Path.Value); err == nil {
			imported[q] = true
		}
	}
	type cand struct {
		name, path string
		score      int
	}
	var cs []cand
	seen := map[string]bool{}
	consider := func(ip, name string) {
		if seen[ip] || imported[ip] || taken[name] || name == "main" || name == "" || strings.HasSuffix(name, "_test") {
			return
		}
		seen[ip] = true
		if f := fuzzyScore(prefix, name); f > 0 && strings.HasPrefix(strings.ToLower(name), strings.ToLower(prefix[:1])) {
			cs = append(cs, cand{name, ip, f})
		}
	}
	for _, ip := range s.stdPackages() {
		consider(ip, pathName(ip))
	}
	if g := s.peekGraph(path); g != nil {
		for _, w := range g.pkgs {
			if m := w.meta; !isStdPath(m.Path) && !strings.HasSuffix(m.ID, ".test") && m.ID == m.Path && importable(m.Path, path, g) && m.Path != c.pkg.Path() {
				consider(m.Path, m.Name)
			}
		}
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].score != cs[j].score {
			return cs[i].score > cs[j].score
		}
		if len(cs[i].path) != len(cs[j].path) {
			return len(cs[i].path) < len(cs[j].path)
		}
		return cs[i].path < cs[j].path
	})
	var out []compItem
	for _, x := range cs {
		if len(out) == maxUnimported || n+len(out) >= 100 {
			break
		}
		es := importEdits(path, text, x.path, "")
		if es == nil {
			continue
		}
		it := compItem{Label: x.name, Kind: ckModule, Detail: strconv.Quote(x.path), SortText: itoa5(n + len(out)), AdditionalTextEdits: es}
		it.TextEdit = &struct {
			Range   lspRange `json:"range"`
			NewText string   `json:"newText"`
		}{repl, x.name}
		out = append(out, it)
	}
	return out
}

func itoa5(i int) string {
	s := itoa2(i)
	return strings.Repeat("0", max(0, 5-len(s))) + s
}

// members lists the fields and methods of the value x denotes, or the
// exported members of the package it names.
func members(c *checked, x ast.Expr, p token.Pos) []types.Object {
	if id, ok := x.(*ast.Ident); ok {
		if pn, ok := c.info.Uses[id].(*types.PkgName); ok {
			var out []types.Object
			sc := pn.Imported().Scope()
			for _, n := range sc.Names() {
				out = append(out, sc.Lookup(n))
			}
			return out
		}
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	if err := types.CheckExpr(c.fset, c.pkg, x.Pos(), x, info); err != nil {
		return nil
	}
	tv, ok := info.Types[x]
	if !ok || tv.Type == nil {
		return nil
	}
	t := tv.Type
	var out []types.Object
	seen := map[string]bool{}
	var fields func(t types.Type, depth int)
	fields = func(t types.Type, depth int) {
		if depth > 4 {
			return
		}
		if pt, ok := t.Underlying().(*types.Pointer); ok {
			t = pt.Elem()
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok {
			return
		}
		for i := range st.NumFields() {
			f := st.Field(i)
			if !seen[f.Name()] {
				seen[f.Name()] = true
				out = append(out, f)
			}
		}
		for i := range st.NumFields() {
			if f := st.Field(i); f.Embedded() {
				fields(f.Type(), depth+1)
			}
		}
	}
	if !tv.IsType() {
		fields(t, 0)
	}
	mt := t
	if _, ok := t.Underlying().(*types.Interface); !ok {
		if _, isPtr := t.(*types.Pointer); !isPtr && !tv.IsType() {
			mt = types.NewPointer(t)
		}
	}
	ms := types.NewMethodSet(mt)
	for i := range ms.Len() {
		o := ms.At(i).Obj()
		if !seen[o.Name()] {
			seen[o.Name()] = true
			out = append(out, o)
		}
	}
	return out
}

// inScope lists the objects visible at p, innermost first.
func inScope(c *checked, path []ast.Node, p token.Pos) []types.Object {
	var out []types.Object
	var sc *types.Scope
	for _, n := range path {
		if s := c.info.Scopes[n]; s != nil {
			sc = s.Innermost(p)
			if sc == nil {
				sc = s
			}
			break
		}
	}
	if sc == nil {
		sc = c.pkg.Scope()
	}
	for ; sc != nil; sc = sc.Parent() {
		local := sc != c.pkg.Scope() && sc != types.Universe && sc.Parent() != types.Universe
		for _, n := range sc.Names() {
			o := sc.Lookup(n)
			if local && o.Pos() > p {
				continue // declared after the cursor
			}
			out = append(out, o)
		}
		if sc == c.pkg.Scope() {
			// The file scope (imports) sits between the package and the
			// function scopes; add the imports of the file.
			for _, f := range path {
				if af, ok := f.(*ast.File); ok {
					if fs := c.info.Scopes[af]; fs != nil {
						for _, n := range fs.Names() {
							out = append(out, fs.Lookup(n))
						}
					}
				}
			}
		}
	}
	return out
}
