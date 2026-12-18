package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"strings"
)

// prepareRename answers textDocument/prepareRename: the range of the name
// under the cursor and the name itself, or null when rename cannot start
// there. It refuses what gopls 0.24 refuses (checkRenamable: builtins and nil,
// which have no package, unsafe, "_", an embedded field away from its declaration) and what
// goplz's rename does not do yet: import names and package names. In a
// doc comment, the declared name under the cursor counts, as in gopls. Like gopls, it reports no error, so editors show nothing.
func (s *server) prepareRename(path string, pos lspPos) (any, error) {
	c, id, obj, err := s.objectAt(path, pos)
	if err != nil {
		return nil, nil
	}
	if id == nil {
		id, obj = docIdentAt(c, path, pos)
	}
	if id == nil || obj == nil {
		return nil, nil
	}
	switch o := obj.(type) {
	case *types.PkgName:
		return nil, nil
	case *types.Var:
		if o.Embedded() && id.Pos() != o.Pos() {
			return nil, nil
		}
	}
	if obj.Pkg() == nil || obj.Pkg().Path() == "unsafe" || obj.Name() == "_" {
		return nil, nil
	}
	p, q := c.fset.PositionFor(id.Pos(), false), c.fset.PositionFor(id.End(), false)
	text := c.text[path]
	return map[string]any{
		"range":       rangeOf(text, p.Line-1, p.Column-1, q.Line-1, q.Column-1),
		"placeholder": obj.Name(),
	}, nil
}

// docIdentAt returns the name that a doc comment at pos documents, when the
// cursor is on that name inside the comment: in "// Outer has Inner." above
// type Outer, the cursor on "Outer" gives the declaration of Outer. It
// follows gopls 0.24 (docCommentPosToIdent): the doc of a func, field,
// GenDecl or Type/ValueSpec, or the comment on the line above a :=.
func docIdentAt(c *checked, path string, pos lspPos) (*ast.Ident, types.Object) {
	af, text := c.files[path], c.text[path]
	if af == nil || text == nil {
		return nil, nil
	}
	tf := c.fset.File(af.Pos())
	off := offsetOf(text, pos.Line, byteCol(lineAt(text, pos.Line), pos.Character))
	if tf == nil || off > tf.Size() {
		return nil, nil
	}
	p := tf.Pos(off)
	line := func(x token.Pos) int { return tf.PositionFor(x, false).Line }
	// doc is the doc comment of the innermost declaration on the stack.
	doc := func(stack []ast.Node, id *ast.Ident) *ast.CommentGroup {
		for i := len(stack) - 1; i >= 0; i-- {
			switch d := stack[i].(type) {
			case *ast.FuncDecl:
				return d.Doc
			case *ast.Field:
				return d.Doc
			case *ast.GenDecl:
				return d.Doc
			case *ast.TypeSpec:
				if d.Doc != nil {
					return d.Doc
				}
			case *ast.ValueSpec:
				if d.Doc != nil {
					return d.Doc
				}
			case *ast.AssignStmt:
				if d.Tok != token.DEFINE {
					return nil
				}
				for _, g := range af.Comments {
					if g.Pos() <= id.Pos() && line(g.End())+1 == line(id.Pos()) {
						return g
					}
				}
				return nil
			}
		}
		return nil
	}
	var stack []ast.Node
	var hit *ast.Ident
	ast.Inspect(af, func(n ast.Node) bool {
		if hit != nil {
			return false
		}
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok || id.Pos() < p || c.info.Defs[id] == nil {
			return true
		}
		g := doc(stack[:len(stack)-1], id)
		if g == nil || p < g.Pos() || p >= g.End() {
			return true
		}
		word := regexp.MustCompile(`\b` + regexp.QuoteMeta(id.Name) + `\b`)
		for _, cm := range g.List {
			if p < cm.Pos() || p >= cm.End() || isDirective(cm.Text) {
				continue
			}
			for _, m := range word.FindAllStringIndex(cm.Text, -1) {
				if cm.Pos()+token.Pos(m[0]) <= p && p <= cm.Pos()+token.Pos(m[1]) {
					hit = id
					return false
				}
			}
		}
		return true
	})
	if hit == nil {
		return nil, nil
	}
	return hit, c.info.Defs[hit]
}

// isDirective reports whether a comment is a directive: "//line " or
// "//[a-z0-9]+:[a-z0-9]", as go/ast decides.
func isDirective(c string) bool {
	c, ok := strings.CutPrefix(c, "//")
	if !ok || c == "" {
		return false
	}
	if strings.HasPrefix(c, "line ") {
		return true
	}
	colon := strings.Index(c, ":")
	if colon <= 0 || colon+1 >= len(c) {
		return false
	}
	for i := 0; i <= colon+1; i++ {
		if i == colon {
			continue
		}
		if b := c[i]; !('a' <= b && b <= 'z' || '0' <= b && b <= '9') {
			return false
		}
	}
	return true
}
