package goplz

import "testing"

// Comments and layout outside function bodies are not declarations: a
// comment typed at the end of a file must not re-check importers.
func TestDeclHashIgnoresComments(t *testing.T) {
	base := "package a\n\n// F is f.\nfunc F(x int) int { return x }\n"
	same := []string{
		base + "// edit 0\n",
		"package a\n\n// F is f, changed.\nfunc F(x int) int { return x + 1 }\n",
		"package a\n\n\n// F is f.\nfunc F(x int) int {\n\treturn x\n}\n",
	}
	differ := []string{
		"package a\n\n// F is f.\nfunc F(x, y int) int { return x }\n",
		base + "var V = 1\n",
	}
	h := declHash("a.go", []byte(base))
	for _, s := range same {
		if declHash("a.go", []byte(s)) != h {
			t.Errorf("declHash changed for %q", s)
		}
	}
	for _, s := range differ {
		if declHash("a.go", []byte(s)) == h {
			t.Errorf("declHash did not change for %q", s)
		}
	}
}
