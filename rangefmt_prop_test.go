package goplz

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestLineHunksProp(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 3000; i++ {
		mk := func() string {
			var b strings.Builder
			for range r.IntN(12) {
				b.WriteString(string(rune('a' + r.IntN(4))))
				b.WriteString("\n")
			}
			if r.IntN(3) == 0 {
				b.WriteString("z")
			}
			return b.String()
		}
		a, b := mk(), mk()
		hs := lineHunks([]byte(a), []byte(b))
		lines := strings.SplitAfter(a, "\n")
		var out strings.Builder
		pos := 0
		for _, h := range hs {
			if h.lo < pos || h.hi < h.lo {
				t.Fatalf("bad hunk order %v for %q -> %q", hs, a, b)
			}
			out.WriteString(strings.Join(lines[pos:h.lo], ""))
			out.WriteString(h.text)
			pos = h.hi
		}
		out.WriteString(strings.Join(lines[pos:], ""))
		if out.String() != b {
			t.Fatalf("%q -> %q: hunks %v give %q", a, b, hs, out.String())
		}
		// The hunks change as few lines as the longest common subsequence allows.
		nonEmpty := func(s []string) []string {
			return slices.DeleteFunc(slices.Clone(s), func(l string) bool { return l == "" })
		}
		lines, bl := nonEmpty(lines), nonEmpty(strings.SplitAfter(b, "\n"))
		lcs := make([][]int, len(lines)+1)
		for i := range lcs {
			lcs[i] = make([]int, len(bl)+1)
		}
		for i := len(lines) - 1; i >= 0; i-- {
			for j := len(bl) - 1; j >= 0; j-- {
				if lines[i] == bl[j] {
					lcs[i][j] = lcs[i+1][j+1] + 1
				} else {
					lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
				}
			}
		}
		all := strings.SplitAfter(a, "\n")
		changed := 0
		for _, h := range hs {
			changed += len(nonEmpty(all[h.lo:h.hi])) + strings.Count(h.text, "\n")
			if h.text != "" && !strings.HasSuffix(h.text, "\n") {
				changed++
			}
		}
		if want := len(lines) + len(bl) - 2*lcs[0][0]; changed != want {
			t.Fatalf("%q -> %q: hunks %v change %d lines, want %d", a, b, hs, changed, want)
		}
	}
	// Past maxDiff the result is one hunk that still gives the new text.
	var big1, big2 strings.Builder
	for i := range 1500 {
		big1.WriteString(strings.Repeat("x", i%7+1) + "a\n")
		big2.WriteString(strings.Repeat("y", i%5+1) + "b\n")
	}
	if hs := lineHunks([]byte("k\n"+big1.String()+"k\n"), []byte("k\n"+big2.String()+"k\n")); len(hs) != 1 || hs[0].lo != 1 || hs[0].hi != 1501 || hs[0].text != big2.String() {
		t.Fatalf("fallback: got %d hunks", len(hs))
	}
}
