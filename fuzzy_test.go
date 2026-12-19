package goplz

import (
	"strings"
	"testing"
	"unicode"
)

// fuzzyScoreRef is fuzzyScore as it was, on runes and strings: the new one
// must give the same scores.
func fuzzyScoreRef(query, name string) int {
	if query == "" {
		return 1
	}
	q, n := []rune(query), []rune(name)
	score, qi, run := 0, 0, 0
	for i := 0; i < len(n) && qi < len(q); i++ {
		if unicode.ToLower(n[i]) == unicode.ToLower(q[qi]) {
			s := 1 + run
			if n[i] == q[qi] {
				s++
			}
			if i == 0 || !unicode.IsLetter(n[i-1]) || unicode.IsUpper(n[i]) && !unicode.IsUpper(n[i-1]) {
				s += 2
			}
			score += s
			qi++
			run++
		} else {
			run = 0
		}
	}
	if qi < len(q) {
		return 0
	}
	if strings.EqualFold(query, name) {
		score += 100
	} else if strings.HasPrefix(strings.ToLower(name), strings.ToLower(query)) {
		score += 20
	}
	return score
}

func TestFuzzyScoreMatchesReference(t *testing.T) {
	names := []string{"", "a", "A", "NewReader", "newReader", "readerNew", "HTTPServer", "httpserver",
		"app.NewModel", "x_y_z", "Ǆemo", "ǆemo", "Straße", "STRASSE", "Kelvin", "Kelvin", "ÉcoleÉ",
		"bad\xffname", "\xff", "ΣΑΣ", "σας", "renderPane", "RenderPaneBorder", "r", "pane.render"}
	queries := []string{"", "a", "nr", "NR", "newreader", "NewReader", "http", "HTTPS", "app.new", "xyz",
		"ǅ", "strasse", "straße", "kelvin", "é", "\xff", "σ", "Σας", "rp", "rpb", "pane.r", "zz"}
	for _, q := range queries {
		fq := newFuzzyQuery(q)
		for _, n := range names {
			want := fuzzyScoreRef(q, n)
			if got := fq.score([]byte(n)); got != want {
				t.Errorf("score(%q, %q) = %d, want %d", q, n, got, want)
			}
			if got := fuzzyScore(q, n); got != want {
				t.Errorf("fuzzyScore(%q, %q) = %d, want %d", q, n, got, want)
			}
		}
	}
}

// Scoring a name allocates nothing: workspace/symbol scores every symbol
// of the workspace for each query.
func TestFuzzyScoreAllocs(t *testing.T) {
	q := newFuzzyQuery("newread")
	names := [][]byte{[]byte("NewReader"), []byte("newreader"), []byte("Other"), []byte("bufio.NewReaderSize")}
	n := testing.AllocsPerRun(100, func() {
		for _, b := range names {
			q.score(b)
		}
	})
	if n != 0 {
		t.Fatalf("score allocates %v times per run", n)
	}
}
