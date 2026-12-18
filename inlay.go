package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

// LSP inlay hint kinds.
const (
	ihType      = 1
	ihParameter = 2
)

type inlayHint struct {
	Position     lspPos `json:"position"`
	Label        string `json:"label"`
	Kind         int    `json:"kind"`
	PaddingLeft  bool   `json:"paddingLeft,omitempty"`
	PaddingRight bool   `json:"paddingRight,omitempty"`
}

// inlayHints returns, for the lines of rng, the parameter names at the
// arguments of calls and the types of the variables that := and range
// declare. It reads the type check of the open file only.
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
	qual := fileQualifier(c, af)
	typeHint := func(id *ast.Ident) {
		if id == nil || id.Name == "_" {
			return
		}
		v, ok := c.info.Defs[id].(*types.Var)
		if !ok || v.Type() == nil || v.Type() == types.Typ[types.Invalid] {
			return
		}
		if l := tf.PositionFor(id.Pos(), false).Line - 1; l < first || l > last {
			return
		}
		out = append(out, inlayHint{Position: at(id.End()), Label: types.TypeString(v.Type(), qual), Kind: ihType, PaddingLeft: true})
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
					typeHint(id)
				}
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				id, _ := n.Key.(*ast.Ident)
				typeHint(id)
				id, _ = n.Value.(*ast.Ident)
				typeHint(id)
			}
		case *ast.CallExpr:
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
				out = append(out, inlayHint{Position: at(arg.Pos()), Label: name + ":", Kind: ihParameter, PaddingRight: true})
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
