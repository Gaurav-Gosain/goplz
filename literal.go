// Literal candidates as gopls makes them: a composite literal (T{}), a
// make call or a function literal of the type that the place expects, and
// the signatures of the built-in functions. They follow gopls
// (golang.org/x/tools/gopls/internal/golang/completion, literal.go and
// builtin.go), BSD-3-Clause, Copyright The Go Authors.

package goplz

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// literalScore is the base score of a literal candidate: below the
// objects of the expected type, above the rest.
const literalScore = highScore / 2

// injectType adds literal candidates for the expected type t when no named
// type in scope stands for it, as "[]int{}" for []int.
func (l *lexer) injectType(t types.Type) {
	if t == nil {
		return
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); !ok || n.TypeParams().Len() > 0 {
		l.literal(t)
	}
}

// literal is gopls's literal: the literal candidates of literalType that fit
// the expected type and whose type name matches the prefix.
func (l *lexer) literal(literalType types.Type) {
	if !l.snip {
		return
	}
	exp := l.inf.objType
	if l.inf.variadic {
		if s, ok := literalType.(*types.Slice); ok && exp != nil && types.Identical(s.Elem(), exp) {
			return
		}
	}
	if exp != nil && isEmptyInterface(exp) {
		return
	}
	if isNamed(literalType) && exp != nil {
		e := exp
		if p, ok := e.(*types.Pointer); ok {
			e = p.Elem()
		}
		if !isNamed(e) {
			return
		}
	}
	cand := lexCand{obj: types.NewVar(token.NoPos, nil, "", literalType)}
	switch literalType.Underlying().(type) {
	case *types.Struct, *types.Array, *types.Slice, *types.Map:
		cand.addressable = true
	}
	if ok, _ := l.inf.matches(&cand, l.wantType); !ok || cand.converted {
		return
	}
	ref := cand.hasMod(modRef)
	typeName := types.TypeString(literalType, l.qual)
	if n, ok := types.Unalias(literalType).(*types.Named); ok && n.TypeParams().Len() > 0 && n.TypeArgs().Len() == 0 {
		return // gopls offers T[...]{}; goplz not yet
	}
	matchName := typeName
	switch t := literalType.(type) {
	case *types.Slice:
		matchName = types.TypeString(t.Elem(), l.qual)
	case *types.Array:
		matchName = types.TypeString(t.Elem(), l.qual)
	}
	if score := l.m.Score(matchName); score > 0 {
		name := typeName
		if ref {
			name = "&" + name
		}
		switch t := literalType.Underlying().(type) {
		case *types.Struct, *types.Array, *types.Slice, *types.Map:
			body := "{$0\\}"
			if st, ok := t.(*types.Struct); ok && !fieldsAccessible(st, l.pkg) {
				body = "{\\}"
			}
			l.items = append(l.items, lexItem{l.raw(name+"{}", ckVariable, "", name+body), float64(score) * literalScore})
		case *types.Signature:
			if exp != nil && types.IsInterface(exp) {
				l.items = append(l.items, lexItem{l.raw(name+"()", ckVariable, literalType.String(), name+"($0)"), float64(score) * literalScore})
			}
		case *types.Basic:
			if exp != nil && (types.IsInterface(exp) || types.Identical(exp, literalType)) && !isUntyped(literalType) {
				l.items = append(l.items, lexItem{l.raw(name+"()", ckVariable, literalType.String(), name+"($0)"), float64(score) * literalScore})
			}
		}
	}
	if score := l.m.Score("make." + matchName); !ref && score > 0 {
		switch literalType.Underlying().(type) {
		case *types.Slice:
			l.items = append(l.items, lexItem{l.raw("make("+typeName+", 0)", ckFunction, "", "make("+typeName+", ${1:})"), float64(score) * literalScore * 0.99})
		case *types.Map, *types.Chan:
			l.items = append(l.items, lexItem{l.raw("make("+typeName+")", ckFunction, "", "make("+typeName+")"), float64(score) * literalScore * 0.99})
		}
	}
	if score := l.m.Score("func"); !ref && score > 0 && (exp == nil || !types.IsInterface(exp)) {
		if sig, ok := literalType.Underlying().(*types.Signature); ok {
			if text, ok := l.functionLiteral(sig); ok {
				l.items = append(l.items, lexItem{l.raw("func(...) {}", ckVariable, "", text), float64(score) * literalScore})
			}
		}
	}
}

// functionLiteral is the snippet of a function literal of type sig, with
// names for unnamed parameters made from their types, as
// "func(i int) string {$0\}".
func (l *lexer) functionLiteral(sig *types.Signature) (string, bool) {
	var b strings.Builder
	b.WriteString("func(")
	n := sig.Params().Len()
	names := make([]string, n)
	count := map[string]int{}
	for i := range n {
		p := sig.Params().At(i)
		if _, ok := p.Type().(*types.TypeParam); ok {
			return "", false // gopls leaves a tab stop for the type; goplz not yet
		}
		name := p.Name()
		if name == "" {
			name = abbreviateType(types.TypeString(p.Type(), func(*types.Package) string { return "" }))
		}
		names[i] = name
		if name != "_" {
			count[name]++
		}
	}
	for k, v := range count {
		if v >= 2 {
			count[k] = 1
		} else {
			delete(count, k)
		}
	}
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		p, name := sig.Params().At(i), names[i]
		if k, ok := count[name]; ok {
			count[name]++
			name += strconv.Itoa(k)
		}
		b.WriteString(name)
		if i == n-1 || !types.Identical(p.Type(), sig.Params().At(i+1).Type()) {
			ts := types.TypeString(p.Type(), l.qual)
			if sig.Variadic() && i == n-1 {
				ts = strings.Replace(ts, "[]", "...", 1)
			}
			b.WriteString(" " + snippetText(ts))
		}
	}
	b.WriteString(")")
	res := sig.Results()
	if res.Len() > 0 {
		b.WriteString(" ")
	}
	parens := res.Len() > 1 || res.Len() == 1 && res.At(0).Name() != ""
	if parens {
		b.WriteString("(")
	}
	for i := range res.Len() {
		r := res.At(i)
		if _, ok := r.Type().(*types.TypeParam); ok {
			return "", false
		}
		if i > 0 {
			b.WriteString(", ")
		}
		if r.Name() != "" {
			b.WriteString(r.Name() + " ")
		}
		b.WriteString(snippetText(types.TypeString(r.Type(), l.qual)))
	}
	if parens {
		b.WriteString(")")
	}
	b.WriteString(" {$0\\}")
	return b.String(), true
}

// snippetText escapes the characters a snippet gives a meaning: $, } and \.
func snippetText(s string) string {
	return strings.NewReplacer("\\", "\\\\", "$", "\\$", "}", "\\}").Replace(s)
}

func isNamed(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.Named)
	return ok
}

// fieldsAccessible reports whether a literal of st may set a field from pkg.
func fieldsAccessible(st *types.Struct, pkg *types.Package) bool {
	for f := range st.Fields() {
		if f.Exported() || f.Pkg() == pkg {
			return true
		}
	}
	return false
}

// conventionalAcronyms are the names gopls gives values of these types.
var conventionalAcronyms = map[string]string{
	"context":        "ctx",
	"error":          "err",
	"tx":             "tx",
	"responsewriter": "w",
}

// abbreviateType makes a parameter name from a type name, as gopls does:
// "int" becomes "i", "fooBar" becomes "fb" and "[]string" becomes "s".
func abbreviateType(s string) string {
	inBracket := false
	s = strings.TrimFunc(s, func(r rune) bool {
		if inBracket {
			inBracket = r != ']'
			return true
		}
		if r == '[' {
			inBracket = true
		}
		return !unicode.IsLetter(r)
	})
	if a, ok := conventionalAcronyms[strings.ToLower(s)]; ok {
		return a
	}
	var b strings.Builder
	useNext := true
	for i, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if r == '.' || r == '_' {
				useNext = true
				continue
			}
			break
		}
		if i == 0 || useNext || unicode.IsUpper(r) {
			b.WriteRune(unicode.ToLower(r))
		}
		useNext = false
	}
	return b.String()
}

// builtinSigs maps GOROOT to the signatures of the built-in functions in
// its src/builtin/builtin.go, as gopls shows them: "func(v any)".
var builtinSigs sync.Map

// typeClasses names the type classes of builtin.go by their usual type, as
// gopls does.
var typeClasses = strings.NewReplacer("ComplexType", "complex128", "FloatType", "float64", "IntegerType", "int")

func builtinDetail(goroot, name string) string {
	if goroot == "" {
		return ""
	}
	v, ok := builtinSigs.Load(goroot)
	if !ok {
		m := map[string]string{}
		fset := token.NewFileSet()
		if af, err := parser.ParseFile(fset, filepath.Join(goroot, "src", "builtin", "builtin.go"), nil, 0); err == nil {
			for _, d := range af.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil {
					continue
				}
				ft := *fd.Type
				ft.TypeParams = nil
				var buf bytes.Buffer
				if printer.Fprint(&buf, fset, &ft) == nil {
					m[fd.Name.Name] = typeClasses.Replace(buf.String())
				}
			}
		}
		v, _ = builtinSigs.LoadOrStore(goroot, m)
	}
	return v.(map[string]string)[name]
}
