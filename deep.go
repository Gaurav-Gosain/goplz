// Lexical completion as gopls gives it: the names in scope, a breadth-first
// search into their fields, methods and package members (deep completion),
// packages the file does not import, and keywords, ranked with gopls's
// scores. The search and the scores follow gopls
// (golang.org/x/tools/gopls/internal/golang/completion), BSD-3-Clause,
// Copyright The Go Authors.

package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	stdScore  = 1.0
	highScore = 10.0
	// maxDeep is how many deep items gopls keeps: MaxDeepCompletions.
	maxDeep = 3
	// maxUnimportedNames bounds the packages the file does not import.
	maxUnimportedNames = 5
	// deepBudget is gopls's completion budget: the deep search stops when
	// it is spent.
	deepBudget = 100 * time.Millisecond
	// stdRelevance and modRelevance rank import paths as goimports does.
	stdRelevance = 7.0
	modRelevance = 6.0
)

// lexCand is a completion candidate: an object and the objects before it
// in a deep name, as s for s.Name.
type lexCand struct {
	obj         types.Object
	score       float64
	path        []types.Object
	invoke      uint64 // bit i: path[i] is called, as f in f().x
	addressable bool
	imp         string    // the import path of a package the file does not import
	mods        []typeMod // how cand gives the expected type: a call, an address
	converted   bool      // cand gives the expected type by a conversion
}

type lexItem struct {
	it    compItem
	score float64
}

type msKey struct {
	t    types.Type
	addr bool
}

type lexer struct {
	pkg      *types.Package
	m        *gMatcher
	wantType bool
	inf      inference
	sliceAt  map[int]bool // the items whose object is a slice, by index
	snip     bool
	qual     types.Qualifier
	raw      func(label string, kind int, detail, newText string) compItem
	start    time.Time
	queue    []lexCand
	seen     map[types.Object]bool
	high     [maxDeep]float64
	closed   bool
	count    int
	msets    map[msKey]*types.MethodSet
	items    []lexItem
	mk       func(label string, obj types.Object, imp string) (compItem, bool)
	kw       func(kw string) compItem
	kwSeen   map[string]bool
}

// lexicalItems completes the identifier before the cursor outside a
// selector. more reports items cut at 100.
func (s *server) lexicalItems(c *checked, af *ast.File, nodes []ast.Node, path string, text []byte, prefix string, repl lspRange, p token.Pos, end int, snip bool, qual types.Qualifier, sel *ast.SelectorExpr) (items []compItem, more bool) {
	goroot := s.buildContext().GOROOT
	l := &lexer{pkg: c.pkg, m: newGMatcher(prefix), start: time.Now(), seen: map[types.Object]bool{}, msets: map[msKey]*types.MethodSet{}, kwSeen: map[string]bool{}, sliceAt: map[int]bool{}}
	edit := func(it *compItem, newText string) {
		if snip {
			it.InsertTextFormat = 2
		}
		it.TextEdit = &struct {
			Range   lspRange `json:"range"`
			NewText string   `json:"newText"`
		}{repl, newText}
	}
	l.mk = func(label string, obj types.Object, imp string) (compItem, bool) {
		it := compItem{Label: label, Kind: itemKind(obj)}
		switch o := obj.(type) {
		case *types.PkgName:
			it.Detail = strconv.Quote(o.Imported().Path())
		case *types.Builtin:
			it.Detail = builtinDetail(goroot, o.Name())
		default:
			if obj.Parent() != types.Universe {
				it.Detail = itemDetail(obj, qual)
			}
		}
		newText := label
		if snip && (end >= len(text) || text[end] != '(') {
			switch o := obj.(type) {
			case *types.Func:
				// A call with the cursor in its parentheses, as gopls
				// writes it with placeholders off.
				if o.Type().(*types.Signature).Params().Len() == 0 {
					newText += "()"
				} else {
					newText += "(${1:})"
				}
			case *types.Builtin:
				newText += "(${1:})"
			}
		}
		edit(&it, newText)
		if imp != "" {
			if it.AdditionalTextEdits = importEdits(path, text, imp, ""); it.AdditionalTextEdits == nil {
				return it, false
			}
		}
		return it, true
	}
	l.snip, l.qual = snip, qual
	l.raw = func(label string, kind int, detail, newText string) compItem {
		it := compItem{Label: label, Kind: kind, Detail: detail}
		edit(&it, newText)
		return it
	}
	l.kw = func(kw string) compItem {
		it := compItem{Label: kw, Kind: ckKeyword}
		edit(&it, kw)
		return it
	}
	if len(nodes) == 0 {
		return nil, false
	}
	switch nodes[0].(type) {
	case *ast.File, *ast.BadDecl:
		// At the top of a file only declaration keywords fit.
		l.keywords(nodes, p)
		return l.result()
	}
	l.wantType = wantTypeName(nodes)
	l.inf = inferExpected(c, nodes, p)
	if sel != nil {
		// The members of x in x.sel, as gopls's selector: no literals and
		// no keywords.
		l.selector(c, sel)
		l.search()
		l.statements(c, nodes, p)
		return l.result()
	}
	l.injectType(l.inf.objType)

	// The names in scope, innermost first, as gopls's lexical does.
	var scopes []*types.Scope
	for _, n := range nodes {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body != nil && fn.Body.Pos() <= p && p <= fn.Body.End() {
				n = fn.Type
			}
		case *ast.FuncLit:
			if fn.Body != nil && fn.Body.Pos() <= p && p <= fn.Body.End() {
				n = fn.Type
			}
		}
		scopes = append(scopes, c.info.Scopes[n])
	}
	scopes = append(scopes, c.pkg.Scope(), types.Universe)
	lhs := enclosingDeclLHS(nodes)
	iotaObj, nilObj := types.Universe.Lookup("iota"), types.Universe.Lookup("nil")
	inConst := inConstDecl(nodes)
	names := map[string]bool{}
	for i, sc := range scopes {
		if sc == nil {
			continue
		}
	Names:
		for _, name := range sc.Names() {
			declScope, obj := sc.LookupParent(name, p)
			if declScope != sc {
				continue
			}
			for _, id := range lhs {
				if obj.Pos() == id.Pos() {
					continue Names // not the left side of a declaration in its right side
				}
			}
			if obj == iotaObj && !inConst {
				continue
			}
			score := stdScore * math.Pow(.99, float64(i))
			if obj == nilObj {
				score /= 2
			}
			if !names[name] {
				names[name] = true
				l.queue = append(l.queue, lexCand{obj: obj, score: score, addressable: isVarObj(obj)})
			}
		}
	}
	if prefix != "" {
		l.queue = append(l.queue, s.unimportedCands(c, af, path, prefix, names)...)
	}
	l.search()
	l.keywords(nodes, p)
	l.statements(c, nodes, p)
	return l.result()
}

func (l *lexer) result() ([]compItem, bool) {
	sort.SliceStable(l.items, func(i, j int) bool {
		if l.items[i].score != l.items[j].score {
			return l.items[i].score > l.items[j].score
		}
		return l.items[i].it.Label < l.items[j].it.Label
	})
	items := []compItem{}
	for i, x := range l.items {
		if i >= 100 {
			return items, true
		}
		x.it.SortText = itoa5(i)
		items = append(items, x.it)
	}
	return items, false
}

// search is gopls's deepSearch: breadth first, until the queue is empty or
// the budget is spent past the first level.
func (l *lexer) search() {
	depth := 0
	spent := func() bool { return depth > 1 && time.Since(l.start) > deepBudget }
	for len(l.queue) > 0 {
		depth++
		if spent() {
			return
		}
		cur := l.queue
		l.queue = nil
	outer:
		for _, cand := range cur {
			obj := cand.obj
			if obj == nil {
				continue
			}
			if len(cand.path) == 0 {
				if l.seen[obj] {
					continue
				}
				l.seen[obj] = true
			}
			if obj.Pkg() != nil && obj.Pkg() != l.pkg && !obj.Exported() {
				continue
			}
			if l.wantType && obj.Type() != nil && !isTypeNameObj(obj) && !isPkgNameObj(obj) {
				continue
			}
			for _, o := range cand.path {
				if o == obj {
					continue outer // a cycle
				}
			}
			l.add(cand)
			l.count++
			if l.count%100 == 0 {
				if spent() {
					return
				}
				if !l.closed && time.Since(l.start) >= deepBudget*85/100 {
					l.closed = true
				}
			}
			if l.closed || isTypeNameObj(obj) || obj.Type() == nil {
				continue
			}
			if v, ok := obj.(*types.Var); ok && v.Embedded() {
				continue // its fields come with its parent's
			}
			path := append(cand.path[:len(cand.path):len(cand.path)], obj)
			if sig, ok := obj.Type().Underlying().(*types.Signature); ok && sig.Params().Len() == 0 && sig.Results().Len() == 1 {
				mask := cand.invoke | 1<<uint(len(cand.path))
				l.methodsAndFields(sig.Results().At(0).Type(), false, func(n lexCand) {
					n.invoke, n.path = mask, path
					l.queue = append(l.queue, n)
				})
			}
			switch o := obj.(type) {
			case *types.PkgName:
				sc := o.Imported().Scope()
				for _, name := range sc.Names() {
					m := sc.Lookup(name)
					l.queue = append(l.queue, lexCand{obj: m, score: stdScore, path: path, invoke: cand.invoke, addressable: isVarObj(m)})
				}
			default:
				l.methodsAndFields(obj.Type(), cand.addressable, func(n lexCand) {
					n.invoke, n.path = cand.invoke, path
					l.queue = append(l.queue, n)
				})
			}
		}
	}
}

// add scores cand as gopls's addCandidate and item do and keeps it when the
// name matches. A candidate that fits the expected type ranks highScore
// times higher.
func (l *lexer) add(cand lexCand) {
	obj := cand.obj
	if obj.Name() == "_" {
		return
	}
	ok, invoked := l.inf.matches(&cand, l.wantType)
	if ok {
		cand.score *= highScore
		if p := l.inf.penalty(&cand); p > 0 {
			cand.score *= 1 - p
		}
	} else if tn, isTN := obj.(*types.TypeName); isTN {
		// A literal of a type in scope may fit: "&pt{}" for *pt.
		if n, isN := types.Unalias(tn.Type()).(*types.Named); isN && n.TypeParams().Len() == 0 {
			l.literal(tn.Type())
		}
	}
	if f, isFunc := obj.(*types.Func); invoked && isFunc && f.Type().(*types.Signature).Recv() != nil {
		cand.score *= 0.9 // fields and variables before method calls
	}
	if !obj.Exported() && obj.Parent() != types.Universe {
		cand.score *= 1.1
	}
	cand.score -= cand.score * deepPenalty(cand.path)
	if cand.score < 0 {
		cand.score = 0
	}
	name := deepName(cand)
	ms := l.m.Score(name)
	if ms <= 0 {
		return
	}
	cand.score *= float64(ms)
	if len(cand.path) != 0 && !l.isHigh(cand.score) {
		return
	}
	if it, ok := l.mk(name, obj, cand.imp); ok {
		if obj.Type() != nil {
			if _, isSl := obj.Type().Underlying().(*types.Slice); isSl {
				l.sliceAt[len(l.items)] = true
			}
		}
		l.items = append(l.items, lexItem{it, cand.score})
	}
}

// isHigh reports whether score is among the maxDeep best deep scores so
// far, and records it.
func (l *lexer) isHigh(score float64) bool {
	for i, d := range l.high {
		if score <= d {
			continue
		}
		if d != 0 && i != len(l.high)-1 {
			copy(l.high[i+1:], l.high[i:])
		}
		l.high[i] = score
		return true
	}
	return false
}

// deepPenalty favours short deep names: 0.1 per step, less for unexported
// steps and more for calls.
func deepPenalty(path []types.Object) float64 {
	var p float64
	for _, o := range path {
		p++
		if !o.Exported() {
			p -= 0.1
		}
		if _, ok := o.Type().Underlying().(*types.Signature); ok {
			p += 0.1
		}
	}
	return p / 10
}

// deepName is the whole name of cand: "foo.bar().baz" for baz.
func deepName(cand lexCand) string {
	if len(cand.path) == 0 {
		return cand.obj.Name()
	}
	var b strings.Builder
	for i, o := range cand.path {
		b.WriteString(o.Name())
		if cand.invoke&(1<<uint(i)) != 0 {
			b.WriteString("()")
		}
		b.WriteByte('.')
	}
	b.WriteString(cand.obj.Name())
	return b.String()
}

func (l *lexer) methodsAndFields(t types.Type, addressable bool, cb func(lexCand)) {
	_, isPtr := t.(*types.Pointer)
	k := msKey{t, addressable}
	ms := l.msets[k]
	if ms == nil {
		if addressable && !types.IsInterface(t) && !isPtr {
			ms = types.NewMethodSet(types.NewPointer(t))
		} else {
			ms = types.NewMethodSet(t)
		}
		l.msets[k] = ms
	}
	for i := range ms.Len() {
		cb(lexCand{obj: ms.At(i).Obj(), score: stdScore, addressable: addressable || isPtr})
	}
	seen := map[*types.Struct]bool{}
	var visit func(t types.Type)
	visit = func(t types.Type) {
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok || seen[st] {
			return
		}
		for f := range st.Fields() {
			cb(lexCand{obj: f, score: stdScore - 0.01, addressable: addressable || isPtr})
			if f.Anonymous() {
				seen[st] = true
				visit(f.Type())
			}
		}
	}
	visit(t)
}

// unimportedCands are the packages whose names start with prefix and that
// the file does not import, at most maxUnimportedNames, ranked as goimports
// ranks import paths.
func (s *server) unimportedCands(c *checked, af *ast.File, path, prefix string, taken map[string]bool) []lexCand {
	imported := map[string]bool{}
	for _, spec := range af.Imports {
		if q, err := strconv.Unquote(spec.Path.Value); err == nil {
			imported[q] = true
		}
	}
	type pc struct {
		name, path string
		rel        float64
	}
	var cs []pc
	seen := map[string]bool{}
	consider := func(ip, name string, rel float64) {
		if seen[ip] || imported[ip] || taken[name] || name == "main" || name == "" || strings.HasSuffix(name, "_test") || !strings.HasPrefix(name, prefix) {
			return
		}
		seen[ip] = true
		cs = append(cs, pc{name, ip, rel})
	}
	for _, ip := range s.stdPackages() {
		consider(ip, pathName(ip), stdRelevance)
	}
	if g := s.peekGraph(path); g != nil {
		for _, w := range g.pkgs {
			if m := w.meta; !isStdPath(m.Path) && !strings.HasSuffix(m.ID, ".test") && m.ID == m.Path && importable(m.Path, path, g) && m.Path != c.pkg.Path() {
				consider(m.Path, m.Name, modRelevance)
			}
		}
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].rel != cs[j].rel {
			return cs[i].rel > cs[j].rel
		}
		return cs[i].path < cs[j].path
	})
	var out []lexCand
	for _, x := range cs {
		if len(out) == maxUnimportedNames {
			break
		}
		obj := types.NewPkgName(token.NoPos, nil, x.name, types.NewPackage(x.path, x.name))
		out = append(out, lexCand{obj: obj, score: (stdScore + .1*x.rel) / 2, imp: x.path})
	}
	return out
}

// keywords adds the keywords that fit at p, as gopls's
// addKeywordCompletions does.
func (l *lexer) keywords(nodes []ast.Node, p token.Pos) {
	if l.wantType {
		structIntf, funcChanMap := stdScore, highScore
		if len(nodes) > 1 {
			if _, ok := nodes[1].(*ast.TypeSpec); ok {
				structIntf, funcChanMap = highScore, stdScore
			}
		}
		l.addKw(structIntf, "struct", "interface")
		l.addKw(funcChanMap, "func", "chan", "map")
	}
	if len(nodes) == 1 {
		l.addKw(stdScore, "type", "const", "var", "func", "import")
		return
	}
	if _, ok := nodes[1].(*ast.File); ok {
		l.addKw(stdScore, "type", "const", "var", "func", "import")
		return
	}
	if _, ok := nodes[0].(*ast.Ident); !ok {
		return
	}
	if len(nodes) > 2 {
		if loop, ok := nodes[2].(*ast.ForStmt); ok && loop.Init != nil && loop.Init.Pos() <= p && p <= loop.Init.End() {
			l.addKw(stdScore, "range")
		}
	}
	switch n := nodes[1].(type) {
	case *ast.BlockStmt, *ast.ExprStmt:
	case *ast.CommClause:
		if !n.Colon.IsValid() || p <= n.Colon {
			return
		}
	case *ast.CaseClause:
		if !n.Colon.IsValid() || p <= n.Colon {
			return
		}
	default:
		return
	}
	path := nodes[1:]
	for i, n := range path {
		switch node := n.(type) {
		case *ast.CaseClause:
			if p > node.Colon {
				l.addKw(stdScore, "break")
				if i+2 < len(path) {
					if _, ok := path[i+2].(*ast.SwitchStmt); ok {
						l.addKw(stdScore, "fallthrough")
					}
				}
			}
		case *ast.CommClause:
			if p > node.Colon {
				l.addKw(stdScore, "break")
			}
		case *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.SwitchStmt:
			if !hasDefaultClause(node) {
				l.addKw(highScore, "case", "default")
			}
		case *ast.ForStmt, *ast.RangeStmt:
			l.addKw(stdScore, "break", "continue")
		case *ast.FuncDecl:
			if node.Body != nil && p > node.Body.Lbrace {
				ret := "return"
				if requireReturnObj(node.Type) {
					ret += " "
				}
				l.addKw(stdScore, "defer", ret, "for", "go", "switch", "select", "if", "else", "var", "const", "goto", "type")
			}
		}
	}
}

func (l *lexer) addKw(score float64, kws ...string) {
	for _, kw := range kws {
		if l.kwSeen[kw] {
			continue
		}
		l.kwSeen[kw] = true
		if ms := l.m.Score(kw); ms > 0 {
			l.items = append(l.items, lexItem{l.kw(kw), score * float64(ms)})
		}
	}
}

// requireReturnObj reports whether a return in a function of type sig needs
// values: it has results and none is named.
func requireReturnObj(sig *ast.FuncType) bool {
	if sig.Results == nil || sig.Results.List == nil {
		return false
	}
	for _, r := range sig.Results.List {
		for _, name := range r.Names {
			if name.Name != "_" {
				return false
			}
		}
	}
	return true
}

func hasDefaultClause(node ast.Node) bool {
	var cases []ast.Stmt
	switch node := node.(type) {
	case *ast.TypeSwitchStmt:
		cases = node.Body.List
	case *ast.SelectStmt:
		cases = node.Body.List
	case *ast.SwitchStmt:
		cases = node.Body.List
	}
	for _, c := range cases {
		if clause, ok := c.(*ast.CaseClause); ok && clause.List == nil {
			return true
		}
	}
	return false
}

// wantTypeName reports whether the identifier nodes[0] stands where only a
// type fits: the type of a declaration, a field or a parameter.
func wantTypeName(nodes []ast.Node) bool {
	if len(nodes) < 2 {
		return false
	}
	id, ok := nodes[0].(*ast.Ident)
	if !ok {
		return false
	}
	switch n := nodes[1].(type) {
	case *ast.ValueSpec:
		return n.Type == id
	case *ast.Field:
		return n.Type == id
	case *ast.TypeSpec:
		return n.Type == id
	case *ast.StarExpr:
		if len(nodes) > 2 {
			switch nodes[2].(type) {
			case *ast.ValueSpec, *ast.Field:
				return true
			}
		}
	case *ast.ArrayType, *ast.MapType, *ast.ChanType:
		return true
	}
	return false
}

// enclosingDeclLHS are the names a declaration or assignment around the
// cursor declares: they are not in scope on its right side.
func enclosingDeclLHS(nodes []ast.Node) []*ast.Ident {
	for _, n := range nodes {
		switch n := n.(type) {
		case *ast.ValueSpec:
			return n.Names
		case *ast.AssignStmt:
			var ids []*ast.Ident
			for _, e := range n.Lhs {
				if id, ok := e.(*ast.Ident); ok {
					ids = append(ids, id)
				}
			}
			return ids
		}
	}
	return nil
}

func inConstDecl(nodes []ast.Node) bool {
	for _, n := range nodes {
		if d, ok := n.(*ast.GenDecl); ok && d.Tok == token.CONST {
			return true
		}
	}
	return false
}

func isVarObj(o types.Object) bool      { _, ok := o.(*types.Var); return ok }
func isTypeNameObj(o types.Object) bool { _, ok := o.(*types.TypeName); return ok }
func isPkgNameObj(o types.Object) bool  { _, ok := o.(*types.PkgName); return ok }
