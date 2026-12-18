package goplz

import (
	"fmt"
	"go/parser"
	"go/token"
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
	rng := func(a, b token.Pos) lspRange {
		p, q := tf.PositionFor(a, false), tf.PositionFor(b, false)
		return rangeOf(text, p.Line-1, p.Column-1, q.Line-1, q.Column-1)
	}
	out := make([]selRange, len(ps))
	for i, p := range ps {
		// gopls rejects the whole request for a position outside the text.
		if p.Line < 0 || p.Line > strings.Count(string(text), "\n") || p.Character < 0 || p.Character > utf16Col(lineAt(text, p.Line), len(lineAt(text, p.Line))) {
			return nil, fmt.Errorf("position %d:%d is outside the file", p.Line, p.Character)
		}
		off := offsetOf(text, p.Line, byteCol(lineAt(text, p.Line), p.Character))
		pos := tf.Pos(min(off, tf.Size()))
		nodes, _ := astutil.PathEnclosingInterval(af, pos, pos)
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
