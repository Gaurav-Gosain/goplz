package goplz

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Every manifest write has an owner: a go statement that calls save
// directly outlives the daemon and the tests' cache directory (a test
// failed with "directory not empty" when its cache went away under a
// write). Writes in the background go through saveLater.
func TestNoUntrackedSaves(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			g, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			if sel, ok := g.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "save" {
				t.Errorf("%s: go ...save() has no owner; call saveLater", fset.Position(g.Pos()))
			}
			return true
		})
	}
}
