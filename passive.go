package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// typeDefinition returns the declaration of the named type of the object
// at pos (through pointers, slices, maps, channels and arrays).
func (s *server) typeDefinition(path string, pos lspPos) (any, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return nil, err
	}
	t := obj.Type()
	if _, ok := obj.(*types.TypeName); ok {
		t = types.Unalias(t)
	}
	var named interface{ Obj() *types.TypeName }
	for i := 0; i < 8 && named == nil; i++ {
		switch u := types.Unalias(t).(type) {
		case *types.Named:
			named = u
		case *types.TypeParam:
			named = u
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		case *types.Chan:
			t = u.Elem()
		case *types.Map:
			t = u.Elem()
		case *types.Signature:
			if u.Results().Len() == 1 {
				t = u.Results().At(0).Type()
			} else {
				return nil, nil
			}
		default:
			return nil, nil
		}
	}
	if named == nil {
		return nil, nil
	}
	tn := named.Obj()
	p, ok := s.position(c, tn)
	if !ok {
		return nil, nil
	}
	loc, ok := s.locationOf(p, tn.Name())
	if !ok {
		return nil, nil
	}
	return []location{loc}, nil
}

type highlight struct {
	Range lspRange `json:"range"`
	Kind  int      `json:"kind"` // 1 text, 2 read, 3 write
}

// documentHighlight returns the uses of the object at pos in its file.
func (s *server) documentHighlight(path string, pos lspPos) (any, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return []highlight{}, err
	}
	af := c.files[path]
	text := c.text[path]
	writes := map[*ast.Ident]bool{}
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				if id, ok := l.(*ast.Ident); ok {
					writes[id] = true
				}
			}
		case *ast.IncDecStmt:
			if id, ok := n.X.(*ast.Ident); ok {
				writes[id] = true
			}
		}
		return true
	})
	out := []highlight{}
	add := func(id *ast.Ident, kind int) {
		p := c.fset.PositionFor(id.Pos(), false)
		if p.Filename != path {
			return
		}
		out = append(out, highlight{Range: rangeOf(text, p.Line-1, p.Column-1, p.Line-1, p.Column-1+len(id.Name)), Kind: kind})
	}
	for id, o := range c.info.Defs {
		if o == obj {
			add(id, 3)
		}
	}
	for id, o := range c.info.Uses {
		if o == obj {
			k := 2
			if writes[id] {
				k = 3
			}
			add(id, k)
		}
	}
	return out, nil
}

type sigInfo struct {
	Label         string      `json:"label"`
	Documentation string      `json:"documentation,omitempty"`
	Parameters    []paramInfo `json:"parameters"`
}

type paramInfo struct {
	Label [2]int `json:"label"` // UTF-16 offsets into the signature label
}

// calleeName reports whether fun is a name: f, x.f, or f[T].
func calleeName(fun ast.Expr) bool {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return f.Sel != nil
	case *ast.IndexExpr, *ast.IndexListExpr:
		return true
	}
	return false
}

// signatureHelp describes the call that encloses pos, or the call whose
// callee name pos is on.
func (s *server) signatureHelp(path string, pos lspPos) (any, error) {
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
	nodes, _ := astutil.PathEnclosingInterval(af, p, p)
	var call *ast.CallExpr
	for _, n := range nodes {
		if ce, ok := n.(*ast.CallExpr); ok && ce.Lparen < p && (p <= ce.Rparen || !ce.Rparen.IsValid()) {
			call = ce
			break
		}
		if ce, ok := n.(*ast.CallExpr); ok && calleeName(ce.Fun) && ce.Fun.Pos() <= p && p <= ce.Fun.End() {
			call = ce // the cursor is on the name of the callee, as gopls allows
			break
		}
		if _, ok := n.(*ast.FuncLit); ok {
			break // the cursor is inside a function literal: not an argument
		}
	}
	if call == nil {
		return nil, nil
	}
	sig, name, obj := s.calleeSig(c, call)
	if sig == nil {
		return nil, nil
	}
	qual := func(q *types.Package) string {
		if q == c.pkg {
			return ""
		}
		return q.Name()
	}
	var b strings.Builder
	b.WriteString(name + "(")
	var params []paramInfo
	for i := range sig.Params().Len() {
		if i > 0 {
			b.WriteString(", ")
		}
		v := sig.Params().At(i)
		start := utf16Len(b.String())
		t := types.TypeString(v.Type(), qual)
		if sig.Variadic() && i == sig.Params().Len()-1 {
			t = "..." + strings.TrimPrefix(t, "[]")
		}
		if v.Name() != "" {
			b.WriteString(v.Name() + " ")
		}
		b.WriteString(t)
		params = append(params, paramInfo{Label: [2]int{start, utf16Len(b.String())}})
	}
	b.WriteString(")")
	if r := sig.Results(); r.Len() > 0 {
		rs := types.TypeString(r, qual)
		if r.Len() == 1 && r.At(0).Name() == "" {
			rs = strings.TrimSuffix(strings.TrimPrefix(rs, "("), ")")
		}
		b.WriteString(" " + rs)
	}
	active := 0
	for i, a := range call.Args {
		if p > a.End() {
			active = i + 1
		}
	}
	if n := sig.Params().Len(); active >= n && n > 0 {
		if sig.Variadic() {
			active = n - 1
		}
	}
	si := sigInfo{Label: b.String(), Parameters: params}
	if obj != nil {
		if dp, ok := s.position(c, obj); ok {
			si.Documentation = strings.TrimSpace(s.docOf(c, obj, dp))
		}
	}
	return map[string]any{"signatures": []sigInfo{si}, "activeSignature": 0, "activeParameter": active}, nil
}

// calleeSig returns the signature of the function a call calls, its name
// and its object.
func (s *server) calleeSig(c *checked, call *ast.CallExpr) (*types.Signature, string, types.Object) {
	var id *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.IndexExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			id = x
		} else if se, ok := f.X.(*ast.SelectorExpr); ok {
			id = se.Sel
		}
	}
	if id != nil {
		obj := c.info.Uses[id]
		if inst, ok := c.info.Instances[id]; ok {
			if sig, ok := inst.Type.(*types.Signature); ok {
				return sig, id.Name, obj
			}
		}
		switch o := obj.(type) {
		case *types.Func:
			return o.Type().(*types.Signature), id.Name, o
		case *types.Var:
			if sig, ok := o.Type().Underlying().(*types.Signature); ok {
				return sig, id.Name, o
			}
		case *types.Builtin:
			return nil, "", nil
		}
	}
	// Any other expression of function type: check it.
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if err := types.CheckExpr(c.fset, c.pkg, call.Fun.Pos(), call.Fun, info); err == nil {
		if tv, ok := info.Types[call.Fun]; ok && tv.Type != nil {
			if sig, ok := tv.Type.Underlying().(*types.Signature); ok {
				return sig, "func", nil
			}
		}
	}
	return nil, "", nil
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

var _ = token.NoPos
