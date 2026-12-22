package goplz

// Postfix completion: after "x." the editor offers statements and
// expressions built from x, such as "for!" (range over a slice) or
// "iferr!" (check an error and return). The rules and the text they make
// follow gopls's postfix snippets (golang.org/x/tools/gopls, BSD-3-Clause,
// Copyright The Go Authors), with placeholders off as in gopls's default:
// each tab stop is ${N:}.

import (
	"bytes"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// pfArgs is what a postfix rule reads: the expression x and its type, and
// the scope it may declare names in.
type pfArgs struct {
	x       string // x as source text
	t       types.Type
	stmtOK  bool // x. is a whole statement: a rule may replace it with one
	obj     bool // x names a variable or field
	isIdent bool
	results []*types.Var // results of the enclosing function
	scope   *types.Scope
	qual    types.Qualifier
	// imp returns the name to refer to package path by, and whether the
	// file must import it; ok is false when the name is taken.
	imp func(path string) (name string, add, ok bool)

	tab   int
	names map[string]bool
	adds  []string // import paths the item adds
	fail  bool
}

func (a *pfArgs) placeholder() string {
	a.tab++
	return "${" + strconv.Itoa(a.tab) + ":}"
}

func (a *pfArgs) tabStop(n int) string { return "${" + strconv.Itoa(n) + ":}" }

func (a *pfArgs) use(path string) string {
	name, add, ok := a.imp(path)
	if !ok {
		a.fail = true
		return ""
	}
	if add {
		a.adds = append(a.adds, path)
	}
	return name
}

// kind is the kind of x's underlying type as gopls names it: "slice",
// "map", "pointer", "signature", "tuple" and so on.
func (a *pfArgs) kind() string {
	if _, ok := a.t.(*types.Tuple); ok {
		return "tuple"
	}
	switch a.t.Underlying().(type) {
	case *types.Slice:
		return "slice"
	case *types.Map:
		return "map"
	case *types.Chan:
		return "chan"
	case *types.Pointer:
		return "pointer"
	case *types.Signature:
		return "signature"
	case *types.Interface:
		return "interface"
	case *types.Array:
		return "array"
	case *types.Struct:
		return "struct"
	case *types.Basic:
		return "basic"
	}
	return ""
}

func (a *pfArgs) typeName(t types.Type) string {
	if t == nil || t == types.Typ[types.Invalid] {
		a.fail = true
		return ""
	}
	return types.TypeString(t, a.qual)
}

func (a *pfArgs) elem() types.Type {
	type hasElem interface{ Elem() types.Type }
	if e, ok := a.t.Underlying().(hasElem); ok {
		return e.Elem()
	}
	return nil
}

func (a *pfArgs) key() types.Type { return a.t.Underlying().(*types.Map).Key() }

func (a *pfArgs) tuple() []*types.Var {
	tu, _ := a.t.(*types.Tuple)
	var out []*types.Var
	for i := range tu.Len() {
		out = append(out, tu.At(i))
	}
	return out
}

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// varName names a new variable of type t: err for an error, def for a type
// without a name, else an abbreviation of the type name; a number makes it
// unique in the scope.
func (a *pfArgs) varName(t types.Type, def string) string {
	if t == nil {
		t = types.Typ[types.Invalid]
	}
	name := ""
	if !types.Identical(t, types.Typ[types.Invalid]) && types.Implements(t, errorType) {
		name = "err"
	} else {
		u := types.Unalias(t)
		if p, ok := u.(*types.Pointer); ok {
			u = types.Unalias(p.Elem())
		}
		if _, ok := u.(*types.Named); !ok {
			name = def
		}
	}
	if name == "" {
		name = abbreviateTypeName(types.TypeString(t, func(*types.Package) string { return "" }))
	}
	if dot := strings.LastIndex(name, "."); dot > -1 {
		name = name[dot+1:]
	}
	u := name
	for i := 2; ; i++ {
		if s, _ := a.scope.LookupParent(u, token.NoPos); s == nil && !a.names[u] {
			break
		}
		u = name + strconv.Itoa(i)
	}
	a.names[u] = true
	return u
}

func abbreviateTypeName(s string) string {
	in := false
	s = strings.TrimFunc(s, func(r rune) bool {
		if in {
			in = r != ']'
			return true
		}
		if r == '[' {
			in = true
		}
		return !unicode.IsLetter(r)
	})
	switch strings.ToLower(s) {
	case "context":
		return "ctx"
	case "error":
		return "err"
	case "tx":
		return "tx"
	case "responsewriter":
		return "w"
	}
	var b strings.Builder
	next := false
	for i, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			break
		}
		if i == 0 {
			b.WriteRune(unicode.ToLower(r))
		}
		if unicode.IsUpper(r) {
			if next {
				b.WriteRune(unicode.ToLower(r))
				next = false
			}
		} else {
			next = true
		}
	}
	return b.String()
}

// zero is the zero value of t as Go source.
func zero(t types.Type, q types.Qualifier) string {
	switch t := t.(type) {
	case *types.Basic:
		switch {
		case t.Info()&types.IsBoolean != 0:
			return "false"
		case t.Info()&types.IsNumeric != 0:
			return "0"
		case t.Info()&types.IsString != 0:
			return `""`
		}
		return "nil"
	case *types.Pointer, *types.Slice, *types.Chan, *types.Map, *types.Signature, *types.Interface:
		return "nil"
	case *types.Named, *types.Alias:
		switch t.Underlying().(type) {
		case *types.Struct, *types.Array:
			return types.TypeString(t, q) + "{}"
		}
		if n, ok := t.(*types.Named); ok {
			return zero(n.Underlying(), q)
		}
		return zero(types.Unalias(t), q)
	case *types.Array, *types.Struct:
		return types.TypeString(t, q) + "{}"
	case *types.TypeParam:
		return "*new(" + types.TypeString(t, q) + ")"
	}
	return "nil"
}

// returns is the result list of "return" after an error check: the error
// as tab stop err, the zero value for every other result.
func (a *pfArgs) returns(err func() string) string {
	var b strings.Builder
	for i, v := range a.results {
		if i > 0 {
			b.WriteString(", ")
		}
		if a.typeName(v.Type()) == "error" {
			b.WriteString(err())
		} else {
			b.WriteString(zero(v.Type(), a.qual))
		}
	}
	return b.String()
}

type pfRule struct {
	label, detail string
	body          func(a *pfArgs) string
}

func isKind(a *pfArgs, ks ...string) bool {
	k := a.kind()
	for _, x := range ks {
		if k == x {
			return true
		}
	}
	return false
}

var pfRules = []pfRule{
	{"sort", "sort.Slice()", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK {
			return ""
		}
		return a.use("sort") + ".Slice(" + a.x + ", func(" + a.varName(nil, "i") + ", " + a.varName(nil, "j") + " int) bool {\n\t$0\n})"
	}},
	{"last", "s[len(s)-1]", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.obj {
			return ""
		}
		return a.x + "[len(" + a.x + ")-1]"
	}},
	{"reverse", "reverse slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK {
			return ""
		}
		return a.use("slices") + ".Reverse(" + a.x + ")"
	}},
	{"range", "range over slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK {
			return ""
		}
		a.varName(nil, "i")
		i := a.placeholder()
		a.varName(a.elem(), "v")
		return "for " + i + ", " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"for", "range over slice by index", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK {
			return ""
		}
		a.varName(nil, "i")
		return "for " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"forr", "range over slice by index and value", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK {
			return ""
		}
		a.varName(nil, "i")
		i := a.placeholder()
		a.varName(a.elem(), "v")
		return "for " + i + ", " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"append", "append and re-assign slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK || !a.obj {
			return ""
		}
		return a.x + " = append(" + a.x + ", $0)"
	}},
	{"append", "append to slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || a.stmtOK {
			return ""
		}
		return "append(" + a.x + ", $0)"
	}},
	{"copy", "duplicate slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || !a.stmtOK || !a.obj {
			return ""
		}
		v := a.varName(nil, a.x+"Copy")
		return v + " := make([]" + a.typeName(a.elem()) + ", len(" + a.x + "))\ncopy(" + v + ", " + a.x + ")\n"
	}},
	{"range", "range over map", func(a *pfArgs) string {
		if !isKind(a, "map") || !a.stmtOK {
			return ""
		}
		a.varName(a.key(), "k")
		k := a.placeholder()
		a.varName(a.elem(), "v")
		return "for " + k + ", " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"for", "range over map by key", func(a *pfArgs) string {
		if !isKind(a, "map") || !a.stmtOK {
			return ""
		}
		a.varName(a.key(), "k")
		return "for " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"forr", "range over map by key and value", func(a *pfArgs) string {
		if !isKind(a, "map") || !a.stmtOK {
			return ""
		}
		a.varName(a.key(), "k")
		k := a.placeholder()
		a.varName(a.elem(), "v")
		return "for " + k + ", " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"clear", "clear map contents", func(a *pfArgs) string {
		if !isKind(a, "map") || !a.stmtOK {
			return ""
		}
		k := a.varName(a.key(), "k")
		return "for " + k + " := range " + a.x + " {\n\tdelete(" + a.x + ", " + k + ")\n}\n"
	}},
	{"keys", "create slice of keys", func(a *pfArgs) string {
		if !isKind(a, "map") || !a.stmtOK {
			return ""
		}
		ks := a.varName(nil, "keys")
		s := ks + " := make([]" + a.typeName(a.key()) + ", 0, len(" + a.x + "))\n"
		k := a.varName(a.key(), "k")
		return s + "for " + k + " := range " + a.x + " {\n\t" + ks + " = append(" + ks + ", " + k + ")\n}\n"
	}},
	{"range", "range over channel", func(a *pfArgs) string {
		if !isKind(a, "chan") || !a.stmtOK {
			return ""
		}
		a.varName(a.elem(), "e")
		return "for " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"for", "range over channel", func(a *pfArgs) string {
		if !isKind(a, "chan") || !a.stmtOK {
			return ""
		}
		a.varName(a.elem(), "e")
		return "for " + a.placeholder() + " := range " + a.x + " {\n\t$0\n}"
	}},
	{"var", "assign to variables", func(a *pfArgs) string {
		if !isKind(a, "tuple") || !a.stmtOK {
			return ""
		}
		var b strings.Builder
		for i, v := range a.tuple() {
			if i > 0 {
				b.WriteString(", ")
			}
			a.varName(v.Type(), v.Name())
			b.WriteString(a.placeholder())
		}
		return b.String() + " := " + a.x
	}},
	{"var", "assign to variable", func(a *pfArgs) string {
		if isKind(a, "tuple") || !a.stmtOK {
			return ""
		}
		a.varName(a.t, "")
		return a.placeholder() + " := " + a.x
	}},
	{"print", "print to stdout", func(a *pfArgs) string {
		if isKind(a, "tuple") || !a.stmtOK {
			return ""
		}
		return a.use("fmt") + ".Printf(\"" + strings.ReplaceAll(a.x, `"`, `\\"`) + ": %v\\n\", " + a.x + ")"
	}},
	{"print", "print to stdout", func(a *pfArgs) string {
		if !isKind(a, "tuple") || !a.stmtOK {
			return ""
		}
		return a.use("fmt") + ".Println(" + a.x + ")"
	}},
	{"split", "split string", func(a *pfArgs) string {
		if a.typeName(a.t) != "string" {
			return ""
		}
		return a.use("strings") + ".Split(" + a.x + ", \"$0\")"
	}},
	{"join", "join string slice", func(a *pfArgs) string {
		if !isKind(a, "slice") || a.typeName(a.elem()) != "string" {
			return ""
		}
		return a.use("strings") + ".Join(" + a.x + ", \"$0\")"
	}},
	{"ifnotnil", "if expr != nil", func(a *pfArgs) string {
		if !isKind(a, "pointer", "chan", "signature", "interface", "map", "slice") || !a.stmtOK {
			return ""
		}
		return "if " + a.x + " != nil {\n\t$0\n}"
	}},
	{"len", "len(s)", func(a *pfArgs) string {
		if !isKind(a, "slice", "map", "array", "chan") {
			return ""
		}
		return "len(" + a.x + ")"
	}},
	{"iferr", "check error and return", func(a *pfArgs) string {
		if !a.stmtOK || isKind(a, "tuple") || a.typeName(a.t) != "error" {
			return ""
		}
		name := "err"
		if a.isIdent {
			name = a.x
		}
		s := "if "
		if !a.isIdent {
			s += "err := " + a.x + "; "
		}
		return s + name + " != nil {\n\treturn " + a.returns(a.placeholder) + "\n}\n"
	}},
	{"iferr", "check error and return", func(a *pfArgs) string {
		tu := a.tuple()
		if !a.stmtOK || !isKind(a, "tuple") || len(tu) == 0 || a.typeName(tu[len(tu)-1].Type()) != "error" {
			return ""
		}
		var b strings.Builder
		for i, v := range tu {
			if i > 0 {
				b.WriteString(", ")
			}
			if a.typeName(v.Type()) == "error" && i+1 == len(tu) {
				b.WriteString("err")
			} else {
				b.WriteString("_")
			}
		}
		return "if " + b.String() + " := " + a.x + "; err != nil {\n\treturn " + a.returns(a.placeholder) + "\n}\n"
	}},
	{"variferr", "assign variables and check error", func(a *pfArgs) string {
		tu := a.tuple()
		if !a.stmtOK || !isKind(a, "tuple") || len(tu) == 0 || a.typeName(tu[len(tu)-1].Type()) != "error" {
			return ""
		}
		n := len(tu)
		var b strings.Builder
		for i, v := range tu {
			if i > 0 {
				b.WriteString(", ")
			}
			if a.typeName(v.Type()) == "error" && i+1 == n {
				b.WriteString(a.tabStop(n))
			} else {
				a.varName(v.Type(), v.Name())
				b.WriteString(a.placeholder())
			}
		}
		return b.String() + " := " + a.x + "\nif " + a.tabStop(n) + " != nil {\n\treturn " + a.returns(func() string { return a.tabStop(n + 1) }) + "\n}\n"
	}},
	{"variferr", "assign variables and check error", func(a *pfArgs) string {
		if !a.stmtOK || isKind(a, "tuple") || a.typeName(a.t) != "error" {
			return ""
		}
		a.varName(nil, "err")
		return a.tabStop(1) + " := " + a.x + "\nif " + a.tabStop(1) + " != nil {\n\treturn " + a.returns(func() string { return a.tabStop(2) }) + "\n}\n"
	}},
	{"tostring", "[]byte to string", func(a *pfArgs) string {
		if isKind(a, "tuple") || a.typeName(a.t) != "[]byte" {
			return ""
		}
		return "string(" + a.x + ")"
	}},
	{"tostring", "int to string", func(a *pfArgs) string {
		if isKind(a, "tuple") || a.typeName(a.t) != "int" {
			return ""
		}
		return a.use("strconv") + ".Itoa(" + a.x + ")"
	}},
	{"tobytes", "string to []byte", func(a *pfArgs) string {
		if isKind(a, "tuple") || a.typeName(a.t) != "string" {
			return ""
		}
		return "[]byte(" + a.x + ")"
	}},
}

// postfixItems returns the postfix completions of sel at the cursor off,
// in gopls's order: by score, then by label. nodes is the path to sel.
func (s *server) postfixItems(c *checked, af *ast.File, nodes []ast.Node, sel *ast.SelectorExpr, file string, text []byte, prefix string, repl lspRange, p token.Pos, qual types.Qualifier) []compItem {
	tv, ok := exprType(c, sel.X)
	if !ok || tv.IsType() || tv.Type == nil {
		return nil
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		if _, isPkg := c.info.Uses[id].(*types.PkgName); isPkg {
			return nil
		}
	}
	if tu, ok := tv.Type.(*types.Tuple); ok && tu.Len() == 0 {
		return nil
	}
	tf := c.fset.File(af.Pos())
	line := func(p token.Pos) int { return tf.PositionFor(p, false).Line }
	stmtOK := false
	for i, n := range nodes {
		if n == ast.Node(sel) && i < len(nodes)-1 {
			switch q := nodes[i+1].(type) {
			case *ast.ExprStmt:
				stmtOK = true
			case *ast.AssignStmt:
				stmtOK = line(p) < line(q.TokPos)
			}
			break
		}
	}
	var results []*types.Var
	if sig := enclosingSig(c, nodes); sig != nil {
		for i := range sig.Results().Len() {
			results = append(results, sig.Results().At(i))
		}
	}
	scope := c.pkg.Scope().Innermost(p)
	if scope == nil {
		return nil
	}
	afterDot := sel.Sel.Pos()
	if line(sel.Pos()) != line(afterDot) {
		if line(p) != line(sel.Pos()) {
			return nil
		}
		afterDot = p
	}
	xs := nodeText(c.fset, sel.X)
	_, isIdent := sel.X.(*ast.Ident)
	obj := exprObj(c, sel.X) != nil
	del := rangeIn(tf, text, sel.Pos(), afterDot)
	imported := map[string]string{} // import path -> name, "" for none
	for _, spec := range af.Imports {
		q, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if spec.Name == nil {
			imported[q] = pathName(q)
		} else if spec.Name.Name != "_" {
			imported[q] = spec.Name.Name
		}
	}
	imp := func(path string) (string, bool, bool) {
		if n, ok := imported[path]; ok {
			return n, false, true
		}
		name := pathName(path)
		if _, o := scope.LookupParent(name, token.NoPos); o != nil {
			return "", false, false
		}
		return name, true, true
	}
	type cand struct {
		it    compItem
		score int
	}
	var cs []cand
	for _, r := range pfRules {
		a := &pfArgs{x: xs, t: tv.Type, stmtOK: stmtOK, obj: obj, isIdent: isIdent, results: results, scope: scope, qual: qual, imp: imp, names: map[string]bool{}}
		body := r.body(a)
		if a.fail || strings.TrimSpace(body) == "" {
			continue
		}
		f := fuzzyScore(prefix, r.label)
		if f == 0 {
			continue
		}
		it := compItem{Label: r.label + "!", Kind: ckSnippet, Detail: r.detail, InsertTextFormat: 2}
		it.TextEdit = &struct {
			Range   lspRange `json:"range"`
			NewText string   `json:"newText"`
		}{repl, body}
		it.AdditionalTextEdits = []textEdit{{Range: del, NewText: ""}}
		for _, path := range a.adds {
			es := importEdits(file, text, path, "")
			if es == nil {
				it.AdditionalTextEdits = nil
				break
			}
			it.AdditionalTextEdits = append(it.AdditionalTextEdits, es...)
		}
		if it.AdditionalTextEdits == nil {
			continue
		}
		if len(a.adds) > 0 {
			it.LabelDetails = &labelDetails{Description: strings.Join(a.adds, ", ")}
		}
		cs = append(cs, cand{it, f})
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].score != cs[j].score {
			return cs[i].score > cs[j].score
		}
		return cs[i].it.Label < cs[j].it.Label
	})
	out := make([]compItem, len(cs))
	for i, x := range cs {
		out[i] = x.it
	}
	return out
}

// exprType type-checks x in the package of c.
func exprType(c *checked, x ast.Expr) (types.TypeAndValue, bool) {
	if tv, ok := c.info.Types[x]; ok && tv.Type != nil && tv.Type != types.Typ[types.Invalid] {
		return tv, true
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	if err := types.CheckExpr(c.fset, c.pkg, x.Pos(), x, info); err != nil {
		return types.TypeAndValue{}, false
	}
	tv, ok := info.Types[x]
	return tv, ok && tv.Type != nil
}

// exprObj is the variable or field that x names, or nil.
func exprObj(c *checked, x ast.Expr) types.Object {
	switch x := x.(type) {
	case *ast.Ident:
		if o, ok := c.info.Uses[x].(*types.Var); ok {
			return o
		}
		if o, ok := c.info.Defs[x].(*types.Var); ok {
			return o
		}
	case *ast.SelectorExpr:
		if s := c.info.Selections[x]; s != nil {
			if o, ok := s.Obj().(*types.Var); ok {
				return o
			}
		}
	}
	return nil
}

func nodeText(fset *token.FileSet, n ast.Node) string {
	var b bytes.Buffer
	if printer.Fprint(&b, fset, n) != nil {
		return ""
	}
	return b.String()
}
