package goplz

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// selRange is an LSP SelectionRange: a range and the range that encloses it.
type selRange struct {
	Range  lspRange  `json:"range"`
	Parent *selRange `json:"parent,omitempty"`
}

// selectionRanges answers textDocument/selectionRange as gopls 0.24 does:
// for each position, the syntax nodes that enclose it, innermost first, up
// to the file. It reads the syntax of one file. A file with syntax errors
// still answers from the partial syntax tree.
func (s *server) selectionRanges(path string, ps []lspPos) (any, error) {
	text, ok := s.source(path)
	if !ok || !strings.HasSuffix(path, ".go") {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, path, text, parser.ParseComments|parser.SkipObjectResolution|parser.AllErrors)
	if af == nil {
		return nil, nil
	}
	tf := fset.File(af.Pos())
	rng := func(a, b token.Pos) lspRange { return rangeIn(tf, text, a, b) }
	starts := lineStarts(text)
	lineOf := func(n int) []byte {
		end := len(text)
		if n+1 < len(starts) {
			end = starts[n+1] - 1
		}
		return text[starts[n]:end]
	}
	out := make([]selRange, len(ps))
	for i, p := range ps {
		// gopls rejects the whole request for a position outside the text.
		if p.Line < 0 || p.Line >= len(starts) || p.Character < 0 || p.Character > utf16Col(lineOf(p.Line), len(lineOf(p.Line))) {
			return nil, fmt.Errorf("position %d:%d is outside the file", p.Line, p.Character)
		}
		off := starts[p.Line] + byteCol(lineOf(p.Line), p.Character)
		pos := tf.Pos(min(off, tf.Size()))
		nodes, _ := enclosingPath(af, pos)
		// One slice per position; the Parent links point into it.
		chain := make([]selRange, len(nodes))
		for j, n := range nodes {
			chain[j].Range = rng(n.Pos(), n.End())
			if j > 0 {
				chain[j-1].Parent = &chain[j]
			}
		}
		if len(chain) > 0 {
			out[i] = chain[0]
		}
	}
	return out, nil
}

// enclosingPath is astutil.PathEnclosingInterval(af, pos, pos), in time
// that does not grow with the number of declarations: PathEnclosingInterval
// sorts every child of the file on each call. At the file level it decides
// from the children next to pos only (the package clause, the file doc and
// the declarations), so a file with the declarations around pos gives the
// same path; its file node is then replaced with af. walked is the number
// of top-level declarations the walk saw.
func enclosingPath(af *ast.File, pos token.Pos) (nodes []ast.Node, walked int) {
	n := len(af.Decls)
	i := sort.Search(n, func(i int) bool { return af.Decls[i].End() > pos })
	if n <= 3 {
		nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
		return nodes, n
	}
	window := &ast.File{Doc: af.Doc, Package: af.Package, Name: af.Name, Decls: af.Decls[max(i-1, 0):min(i+2, n)]}
	nodes, _ = astutil.PathEnclosingInterval(window, pos, pos)
	if len(nodes) > 0 && nodes[len(nodes)-1] == window {
		nodes[len(nodes)-1] = af
	}
	return nodes, len(window.Decls)
}
