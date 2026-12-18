package goplz

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
)

// foldRange is an LSP FoldingRange. Kind is "", "comment" or "imports".
type foldRange struct {
	StartLine      int    `json:"startLine"`
	StartCharacter int    `json:"startCharacter"`
	EndLine        int    `json:"endLine"`
	EndCharacter   int    `json:"endCharacter"`
	Kind           string `json:"kind,omitempty"`
}

// foldingRanges answers textDocument/foldingRange from the syntax of one
// file, with the rules of gopls 0.24 (golang/folding_range.go): comment
// groups that span lines, the inside of brackets, case bodies and raw
// strings. lineOnly is the client's lineFoldingOnly: a range then ends on
// the line before its closing bracket, and ranges inside one line drop.
// A file with a syntax error has no ranges, as in gopls.
func (s *server) foldingRanges(path string, lineOnly bool) (any, error) {
	text, ok := s.source(path)
	if !ok || !strings.HasSuffix(path, ".go") {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, path, text, parser.ParseComments|parser.SkipObjectResolution|parser.AllErrors)
	if err != nil || af == nil {
		return nil, nil
	}
	tf := fset.File(af.Pos())
	line := func(p token.Pos) int { return tf.PositionFor(p, false).Line }
	out := []foldRange{}
	add := func(kind string, a, b token.Pos) {
		p, q := tf.PositionFor(a, false), tf.PositionFor(b, false)
		r := rangeOf(text, p.Line-1, p.Column-1, q.Line-1, q.Column-1)
		out = append(out, foldRange{r.Start.Line, r.Start.Character, r.End.Line, r.End.Character, kind})
	}
	for _, g := range af.Comments {
		if line(g.Pos()) == line(g.End()) {
			continue
		}
		first := g.List[0]
		from := first.End()
		if line(first.Pos()) != line(first.End()) {
			// A /* */ comment over lines folds from the end of its first line.
			from = first.Pos() + token.Pos(strings.IndexByte(first.Text, '\n'))
		}
		add("comment", from, g.End())
	}
	// bracket is the fold between open and close: the whole inside, or in
	// line mode up to the end of the line before close.
	bracket := func(open, close token.Pos) (token.Pos, token.Pos) {
		if !open.IsValid() || !close.IsValid() || open+1 == close {
			return token.NoPos, token.NoPos
		}
		if !lineOnly {
			return open + 1, close
		}
		prevEnd := tf.LineStart(line(close)) - 1
		if prevEnd <= open {
			return token.NoPos, token.NoPos
		}
		return open + 1, prevEnd
	}
	ast.Inspect(af, func(n ast.Node) bool {
		var a, b token.Pos
		kind := ""
		switch n := n.(type) {
		case *ast.BlockStmt:
			a, b = bracket(n.Lbrace, n.Rbrace)
		case *ast.CaseClause:
			a, b = n.Colon+1, n.End()
		case *ast.CommClause:
			a, b = n.Colon+1, n.End()
		case *ast.CallExpr:
			a, b = bracket(n.Lparen, n.Rparen)
		case *ast.FieldList:
			a, b = bracket(n.Opening, n.Closing)
		case *ast.GenDecl:
			if n.Tok == token.IMPORT {
				kind = "imports"
			}
			a, b = bracket(n.Lparen, n.Rparen)
		case *ast.BasicLit:
			if v := n.Value; n.Kind == token.STRING && len(v) >= 2 && v[0] == '`' && v[len(v)-1] == '`' {
				a, b = n.Pos(), n.End()
			}
		case *ast.CompositeLit:
			a, b = bracket(n.Lbrace, n.Rbrace)
		default:
			return true
		}
		if !a.IsValid() || !b.IsValid() || a == b || lineOnly && line(a) == line(b) {
			return true
		}
		add(kind, a, b)
		return true
	})
	slices.SortStableFunc(out, func(x, y foldRange) int {
		return cmp.Or(cmp.Compare(x.StartLine, y.StartLine), cmp.Compare(x.StartCharacter, y.StartCharacter))
	})
	return out, nil
}
