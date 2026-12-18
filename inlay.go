package goplz

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// LSP inlay hint kinds.
const (
	ihType      = 1
	ihParameter = 2
)

type inlayHint struct {
	Position     lspPos     `json:"position"`
	Label        string     `json:"label"`
	Kind         int        `json:"kind,omitempty"`
	PaddingLeft  bool       `json:"paddingLeft,omitempty"`
	PaddingRight bool       `json:"paddingRight,omitempty"`
	TextEdits    []textEdit `json:"textEdits,omitempty"`
}

// The hint kinds, with the names of the gopls "hints" setting.
const (
	hintParameterNames = 1 << iota
	hintAssignVariableTypes
	hintRangeVariableTypes
	hintConstantValues
	hintCompositeLiteralTypes
	hintCompositeLiteralFields
	hintFunctionTypeParameters
	hintIgnoredError
)

var hintNames = map[string]int{
	"parameterNames": hintParameterNames, "assignVariableTypes": hintAssignVariableTypes,
	"rangeVariableTypes": hintRangeVariableTypes, "constantValues": hintConstantValues,
	"compositeLiteralTypes": hintCompositeLiteralTypes, "compositeLiteralFields": hintCompositeLiteralFields,
	"functionTypeParameters": hintFunctionTypeParameters, "ignoredError": hintIgnoredError,
}

// defaultHints are the kinds for a client that sends no "hints" setting.
// (gopls shows none by default; goplz keeps the kinds it always showed.)
const defaultHints = hintParameterNames | hintAssignVariableTypes | hintRangeVariableTypes

// hintSet reads the gopls "hints" setting: nil gives defaultHints.
func hintSet(m map[string]bool) int {
	if m == nil {
		return defaultHints
	}
	n := 0
	for k, on := range m {
		if on {
			n |= hintNames[k]
		}
	}
	return n
}

// hintLabel cuts a label as gopls does: 28 bytes and "...".
func hintLabel(s string) string {
	const max = 28
	if len(s) > max+len("...") {
		return s[:max] + "..."
	}
	return s
}

// inlayHints returns the hints of the kinds the client turned on for the
// lines of rng, with the rules of gopls 0.24: parameter names at the
// arguments of calls, the types of the variables that :=, var and range
// declare, the values of constants, the implicit types and field names of
// composite literals, the inferred type arguments of generic calls, and
// "// ignore error" after a call statement that drops an error. It reads
// the type check of the open file only.
func (s *server) inlayHints(path string, rng lspRange) (any, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, err
	}
	af, text := c.files[path], c.text[path]
	out := []inlayHint{}
	if af == nil || text == nil {
		return out, nil
	}
	tf := c.fset.File(af.Pos())
	first, last := rng.Start.Line, rng.End.Line
	at := func(p token.Pos) lspPos {
		pp := tf.PositionFor(p, false)
		return lspPos{pp.Line - 1, utf16Col(lineAt(text, pp.Line-1), pp.Column-1)}
	}
	inRange := func(n ast.Node) bool {
		return tf.PositionFor(n.End(), false).Line-1 >= first && tf.PositionFor(n.Pos(), false).Line-1 <= last
	}
	inLines := func(p token.Pos) bool {
		l := tf.PositionFor(p, false).Line - 1
		return l >= first && l <= last
	}
	qual := fileQualifier(c, af)
	hints := int(s.hints.Load())
	// The lean check keeps no expression types: typeOf checks an expression
	// on demand. Checking a typed composite literal also types the literals
	// inside it whose type is elided.
	exprTypes := map[ast.Expr]types.TypeAndValue{}
	typeOf := func(e ast.Expr) types.Type {
		if tv, ok := exprTypes[e]; ok {
			return tv.Type
		}
		info := &types.Info{Types: exprTypes}
		if types.CheckExpr(c.fset, c.pkg, e.Pos(), e, info) != nil {
			return nil
		}
		return exprTypes[e].Type
	}
	typeHint := func(id *ast.Ident, kind int) {
		if id == nil || id.Name == "_" || hints&kind == 0 {
			return
		}
		v, ok := c.info.Defs[id].(*types.Var)
		if !ok || v.Type() == nil || v.Type() == types.Typ[types.Invalid] {
			return
		}
		if !inLines(id.Pos()) {
			return
		}
		out = append(out, inlayHint{Position: at(id.End()), Label: hintLabel(types.TypeString(v.Type(), qual)), Kind: ihType, PaddingLeft: true})
	}
	ast.Inspect(af, func(n ast.Node) bool {
		if n == nil || !inRange(n) {
			return false
		}
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, l := range n.Lhs {
					id, _ := l.(*ast.Ident)
					typeHint(id, hintAssignVariableTypes)
				}
			}
		case *ast.GenDecl:
			for _, sp := range n.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if n.Tok == token.VAR && vs.Type == nil {
					for _, id := range vs.Names {
						typeHint(id, hintAssignVariableTypes)
					}
				}
				if n.Tok == token.CONST && hints&hintConstantValues != 0 && inLines(vs.End()) {
					if l := constHint(c, vs); l != "" {
						out = append(out, inlayHint{Position: at(vs.End()), Label: hintLabel(l), PaddingLeft: true})
					}
				}
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				id, _ := n.Key.(*ast.Ident)
				typeHint(id, hintRangeVariableTypes)
				id, _ = n.Value.(*ast.Ident)
				typeHint(id, hintRangeVariableTypes)
			}
		case *ast.ExprStmt:
			if hints&hintIgnoredError != 0 && inLines(n.End()) && ignoresError(c, af, tf, n, typeOf) {
				out = append(out, inlayHint{Position: at(n.End()), Label: " // ignore error"})
			}
		case *ast.CompositeLit:
			if hints&(hintCompositeLiteralTypes|hintCompositeLiteralFields) != 0 && n.Type != nil {
				typeOf(n)
			}
			if hints&hintCompositeLiteralTypes != 0 && n.Type == nil && inLines(n.Lbrace) {
				if t := exprTypes[n].Type; t != nil {
					prefix := ""
					if p, ok := t.Underlying().(*types.Pointer); ok {
						t, prefix = p.Elem(), "&"
					}
					out = append(out, inlayHint{Position: at(n.Lbrace), Label: hintLabel(prefix + types.TypeString(t, qual)), Kind: ihType})
				}
			}
			if hints&hintCompositeLiteralFields != 0 {
				out = append(out, fieldHints(c, n, exprTypes[n].Type, at, inLines)...)
			}
		case *ast.CallExpr:
			if hints&hintFunctionTypeParameters != 0 {
				if h, ok := typeArgHint(c, n, qual); ok && inLines(h.pos) {
					out = append(out, inlayHint{Position: at(h.pos), Label: hintLabel(h.label), Kind: ihType})
				}
			}
			if hints&hintParameterNames == 0 {
				return true
			}
			sig := calleeSig(c, n.Fun)
			if sig == nil {
				return true
			}
			ps := sig.Params()
			for i, arg := range n.Args {
				if l := tf.PositionFor(arg.Pos(), false).Line - 1; l < first || l > last {
					continue
				}
				var name string
				switch {
				case i < ps.Len()-1 || i < ps.Len() && !sig.Variadic():
					name = ps.At(i).Name()
				case sig.Variadic() && ps.Len() > 0:
					if i > ps.Len()-1 {
						continue // one hint for the variadic arguments
					}
					name = ps.At(ps.Len() - 1).Name()
					if !n.Ellipsis.IsValid() {
						name += "..."
					}
				}
				if name == "" || name == "_" || sameName(arg, name) {
					continue
				}
				out = append(out, inlayHint{Position: at(arg.Pos()), Label: hintLabel(name + ":"), Kind: ihParameter, PaddingRight: true})
			}
		}
		return true
	})
	return out, nil
}

// calleeSig returns the signature of the function a call names: a function,
// a method or a variable of function type; nil for conversions, builtins
// and calls of other expressions.
func calleeSig(c *checked, fun ast.Expr) *types.Signature {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.IndexExpr:
		return calleeSig(c, f.X)
	case *ast.IndexListExpr:
		return calleeSig(c, f.X)
	default:
		return nil
	}
	var t types.Type
	switch o := c.info.Uses[id].(type) {
	case *types.Func:
		t = o.Type()
		if inst, ok := c.info.Instances[id]; ok {
			t = inst.Type
		}
	case *types.Var:
		t = o.Type()
	default:
		return nil
	}
	sig, _ := t.Underlying().(*types.Signature)
	return sig
}

// sameName reports whether the argument already says the parameter name.
func sameName(arg ast.Expr, name string) bool {
	switch a := ast.Unparen(arg).(type) {
	case *ast.Ident:
		return strings.EqualFold(a.Name, name)
	case *ast.SelectorExpr:
		return strings.EqualFold(a.Sel.Name, name)
	case *ast.UnaryExpr:
		return sameName(a.X, name)
	}
	return false
}

// constHint is the label of a const spec, as gopls writes it: "= " and the
// values, when a value is missing or one is not a literal (a bool value
// computed from other constants does not count).
func constHint(c *checked, vs *ast.ValueSpec) string {
	show := len(vs.Values) == 0
	check := len(vs.Names) == len(vs.Values)
	var vals []string
	for i, id := range vs.Names {
		k, ok := c.info.ObjectOf(id).(*types.Const)
		if !ok || k.Val().Kind() == constant.Unknown {
			continue
		}
		if check {
			switch vs.Values[i].(type) {
			case *ast.BadExpr:
				continue
			case *ast.BasicLit:
			default:
				if k.Val().Kind() != constant.Bool {
					show = true
				}
			}
		}
		vals = append(vals, fmt.Sprintf("%v", k.Val()))
	}
	if !show || len(vals) == 0 {
		return ""
	}
	return "= " + strings.Join(vals, ", ")
}

// fieldHints names the fields of a struct literal, as gopls does: "Name:"
// before each unkeyed element, and the embedded fields that a key selects
// through ("Inner.") before a keyed one. Each hint carries the edits that
// add the names to every element, since Go does not allow a mix.
func fieldHints(c *checked, n *ast.CompositeLit, t types.Type, at func(token.Pos) lspPos, inLines func(token.Pos) bool) []inlayHint {
	if t == nil {
		return nil
	}
	st, ok := derefStruct(t)
	if !ok {
		return nil
	}
	var hs []inlayHint
	var edits []textEdit
	for i, e := range n.Elts {
		label, pad := "", false
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				var pkg *types.Package
				if o := c.info.Uses[id]; o != nil {
					pkg = o.Pkg()
				}
				obj, index, _ := types.LookupFieldOrMethod(st, true, pkg, id.Name)
				if _, ok := obj.(*types.Var); ok && len(index) > 1 {
					var b strings.Builder
					var cur types.Type = st
					for _, j := range index[:len(index)-1] {
						s, ok := derefStruct(cur)
						if !ok {
							break
						}
						f := s.Field(j)
						b.WriteString(f.Name())
						b.WriteByte('.')
						cur = f.Type()
					}
					label = b.String()
				}
			}
		} else if i < st.NumFields() {
			label, pad = st.Field(i).Name()+":", true
		}
		if label == "" {
			continue
		}
		p := at(e.Pos())
		edits = append(edits, textEdit{Range: lspRange{p, p}, NewText: label})
		if inLines(e.Pos()) {
			hs = append(hs, inlayHint{Position: p, Label: hintLabel(label), Kind: ihParameter, PaddingRight: pad})
		}
	}
	for i := range hs {
		hs[i].TextEdits = edits
	}
	return hs
}

// derefStruct returns the struct type of t or of what t points to.
func derefStruct(t types.Type) (*types.Struct, bool) {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	s, ok := t.Underlying().(*types.Struct)
	return s, ok
}

type typeArgPos struct {
	pos   token.Pos
	label string
}

// typeArgHint is the hint of the inferred type arguments of a generic call:
// "[int, string]" after the name, or ", string" after the explicit ones.
func typeArgHint(c *checked, call *ast.CallExpr, qual types.Qualifier) (typeArgPos, bool) {
	name := func(e ast.Expr) *ast.Ident {
		switch e := e.(type) {
		case *ast.Ident:
			return e
		case *ast.SelectorExpr:
			return e.Sel
		}
		return nil
	}
	var id *ast.Ident
	var pos token.Pos
	explicit := 0
	switch f := call.Fun.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		if id = name(f); id != nil {
			pos = id.End()
		}
	case *ast.IndexExpr:
		id, pos, explicit = name(f.X), f.Index.End(), 1
	case *ast.IndexListExpr:
		id, explicit = name(f.X), len(f.Indices)
		if explicit > 0 {
			pos = f.Indices[explicit-1].End()
		}
	}
	if id == nil {
		return typeArgPos{}, false
	}
	inst := c.info.Instances[id]
	if inst.TypeArgs == nil {
		return typeArgPos{}, false
	}
	var args []string
	for i := explicit; i < inst.TypeArgs.Len(); i++ {
		args = append(args, types.TypeString(inst.TypeArgs.At(i), qual))
	}
	if len(args) == 0 {
		return typeArgPos{}, false
	}
	if explicit == 0 {
		return typeArgPos{pos, "[" + strings.Join(args, ", ") + "]"}, true
	}
	return typeArgPos{pos, ", " + strings.Join(args, ", ")}, true
}

// ignoresError reports whether a call statement drops an error result that
// gopls flags: not a print to fmt, bytes.Buffer, strings.Builder,
// io.WriteString or maphash.Hash, and no "ignore error", "discard error",
// "can't fail" or "cannot fail" comment on the line where it ends.
func ignoresError(c *checked, af *ast.File, tf *token.File, st *ast.ExprStmt, typeOf func(ast.Expr) types.Type) bool {
	call, ok := st.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	t := typeOf(call)
	if t == nil {
		return false
	}
	if res, ok := t.(*types.Tuple); ok && res.Len() > 1 {
		t = res.At(res.Len() - 1).Type()
	}
	if !types.Identical(t, types.Universe.Lookup("error").Type()) {
		return false
	}
	var callee *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		callee = f
	case *ast.SelectorExpr:
		callee = f.Sel
	}
	// (typeutil.Callee needs info.Types, which the lean check does not keep.)
	if fn, ok := c.info.Uses[callee].(*types.Func); ok && callee != nil && fn.Pkg() != nil {
		recv := ""
		if r := fn.Signature().Recv(); r != nil {
			rt := r.Type()
			if p, ok := rt.(*types.Pointer); ok {
				rt = p.Elem()
			}
			if n, ok := rt.(*types.Named); ok {
				recv = n.Obj().Name()
			}
		}
		switch fn.Pkg().Path() + " " + recv + " " + fn.Name() {
		case "fmt  Print", "fmt  Printf", "fmt  Println", "fmt  Fprint", "fmt  Fprintf", "fmt  Fprintln",
			"bytes Buffer Write", "bytes Buffer WriteByte", "bytes Buffer WriteRune", "bytes Buffer WriteString",
			"strings Builder Write", "strings Builder WriteByte", "strings Builder WriteRune", "strings Builder WriteString",
			"io  WriteString",
			"hash/maphash Hash Write", "hash/maphash Hash WriteByte", "hash/maphash Hash WriteString":
			return false
		}
	}
	line := func(p token.Pos) int { return tf.PositionFor(p, false).Line }
	i, _ := slices.BinarySearchFunc(af.Comments, st.End(), func(g *ast.CommentGroup, p token.Pos) int { return cmp.Compare(g.Pos(), p) })
	if i < len(af.Comments) && line(af.Comments[i].Pos()) == line(st.End()) {
		text := af.Comments[i].Text()
		for _, s := range []string{"ignore error", "discard error", "can't fail", "cannot fail"} {
			if strings.Contains(text, s) {
				return false
			}
		}
	}
	return true
}
