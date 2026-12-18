package goplz

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/printer"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

// hoverSig renders the declaration of obj as gopls does: types from their
// source declaration, builtins from builtin.go, constants with their
// value, fields with their tag and methods with their receiver.
func (s *server) hoverSig(c *checked, obj types.Object, qual types.Qualifier) string {
	switch o := obj.(type) {
	case *types.PkgName:
		return "package " + o.Imported().Name() + " (" + strconnQuote(o.Imported().Path()) + ")"
	case *types.Builtin:
		if n := s.declNode(c, obj); n != nil {
			if fd, ok := n.(*ast.FuncDecl); ok {
				return s.printNode(c, obj, &ast.FuncDecl{Name: fd.Name, Type: fd.Type})
			}
		}
	case *types.TypeName:
		if ts, ok := s.declNode(c, obj).(*ast.TypeSpec); ok {
			cp := *ts
			cp.Doc, cp.Comment = nil, nil
			if out := s.printNode(c, obj, &cp); out != "" {
				out = "type " + out
				if o.IsAlias() {
					// The declaration of the aliased type follows, as in gopls.
					if n, ok := types.Unalias(o.Type()).(*types.Named); ok && n.Obj() != obj {
						out += "\n\n" + s.hoverSig(c, n.Obj(), qual)
					}
				}
				return out
			}
		}
	case *types.Const:
		str := types.ObjectString(obj, qual)
		if o.Val().Kind() != constant.Unknown {
			v := o.Val().ExactString()
			if o.Val().Kind() == constant.Float {
				v = o.Val().String()
			}
			if len(v) > 100 {
				v = v[:100] + "..."
			}
			str += " = " + v
		}
		return str
	case *types.Var:
		if o.IsField() {
			if f, ok := s.declNode(c, obj).(*ast.Field); ok && f.Tag != nil {
				return types.ObjectString(obj, qual) + " " + f.Tag.Value
			}
		}
	case *types.Func:
		sig, _ := o.Type().(*types.Signature)
		if sig != nil && sig.Recv() != nil {
			if _, iface := sig.Recv().Type().Underlying().(*types.Interface); !iface {
				recv := types.TypeString(sig.Recv().Type(), qual)
				if n := sig.Recv().Name(); n != "" && n != "_" {
					recv = n + " " + recv
				}
				plain := types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
				return "func (" + recv + ") " + o.Name() + strings.TrimPrefix(types.TypeString(plain, qual), "func")
			}
		}
	}
	return types.ObjectString(obj, qual)
}

// hoverInst is hoverSig for the identifier id: an instance of a generic
// function shows its instantiated signature and then the generic one.
func (s *server) hoverInst(c *checked, id *ast.Ident, obj types.Object, qual types.Qualifier) string {
	fn, ok := obj.(*types.Func)
	if !ok || id == nil {
		return s.hoverSig(c, obj, qual)
	}
	inst, ok := c.info.Instances[id]
	if !ok {
		return s.hoverSig(c, obj, qual)
	}
	isig, ok := inst.Type.(*types.Signature)
	gsig, ok2 := fn.Origin().Type().(*types.Signature)
	if !ok || !ok2 || isig.Recv() != nil {
		return s.hoverSig(c, obj, qual)
	}
	name := fn.Name()
	if q := qual(fn.Pkg()); q != "" {
		name = q + "." + name
	}
	return "func " + name + strings.TrimPrefix(types.TypeString(isig, qual), "func") + " // " + types.TypeString(gsig, qual)
}

// declNode returns the syntax that declares obj: a FuncDecl, TypeSpec,
// ValueSpec name or Field.
func (s *server) declNode(c *checked, obj types.Object) ast.Node {
	p, ok := s.position(c, obj)
	if !ok {
		return nil
	}
	af, fset := s.declFile(c, obj, p)
	if af == nil {
		return nil
	}
	at := func(n *ast.Ident) bool {
		q := fset.PositionFor(n.Pos(), false)
		return q.Line == p.Line && q.Column == p.Column
	}
	var found ast.Node
	ast.Inspect(af, func(n ast.Node) bool {
		if found != nil {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncDecl:
			if at(n.Name) {
				found = n
			}
		case *ast.TypeSpec:
			if at(n.Name) {
				found = n
			}
		case *ast.ValueSpec:
			for _, id := range n.Names {
				if at(id) {
					found = n
				}
			}
		case *ast.Field:
			for _, id := range n.Names {
				if at(id) {
					found = n
				}
			}
		}
		return true
	})
	return found
}

func (s *server) declFile(c *checked, obj types.Object, p token.Position) (*ast.File, *token.FileSet) {
	if obj.Pkg() == c.pkg && obj.Pkg() != nil && c.files[p.Filename] != nil {
		return c.files[p.Filename], c.fset
	}
	return s.parseDecls(p.Filename), s.pfset
}

// printNode prints n, with the comments inside it, from the file that
// declares obj.
func (s *server) printNode(c *checked, obj types.Object, n ast.Node) string {
	p, ok := s.position(c, obj)
	if !ok {
		return ""
	}
	af, fset := s.declFile(c, obj, p)
	var b bytes.Buffer
	var node any = n
	if af != nil {
		// Comments inside n: those the file keeps, and the doc and line
		// comments of fields, which stay attached when the file's comment
		// list is dropped.
		seen := map[*ast.CommentGroup]bool{}
		var cs []*ast.CommentGroup
		addc := func(g *ast.CommentGroup) {
			if g != nil && !seen[g] && g.Pos() >= n.Pos() && g.End() <= n.End() {
				seen[g] = true
				cs = append(cs, g)
			}
		}
		for _, g := range af.Comments {
			addc(g)
		}
		ast.Inspect(n, func(x ast.Node) bool {
			if f, ok := x.(*ast.Field); ok {
				addc(f.Doc)
				addc(f.Comment)
			}
			return true
		})
		sort.Slice(cs, func(i, j int) bool { return cs[i].Pos() < cs[j].Pos() })
		node = &printer.CommentedNode{Node: n, Comments: cs}
	}
	cfg := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	if err := cfg.Fprint(&b, fset, node); err != nil {
		return ""
	}
	return b.String()
}
