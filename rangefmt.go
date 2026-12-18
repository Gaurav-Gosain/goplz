package goplz

import (
	"bytes"
	"go/format"
)

// rangeFormatting returns the gofmt edits of the document that lie inside
// rng: the file is formatted whole, and only the changed line spans whose
// old lines are all inside the lines of rng are kept. (A range that ends
// at column 0 does not include that line.) It is null for a file that does
// not parse. gopls 0.24 does not answer this request.
func (s *server) rangeFormatting(path string, rng lspRange) (any, error) {
	text, ok := s.source(path)
	if !ok {
		return nil, nil
	}
	out, err := format.Source(text)
	if err != nil {
		return nil, nil
	}
	first, end := rng.Start.Line, rng.End.Line+1
	if rng.End.Character == 0 && rng.End.Line > rng.Start.Line {
		end = rng.End.Line
	}
	es := []textEdit{}
	for _, h := range lineHunks(text, out) {
		if h.lo >= first && h.hi <= end {
			es = append(es, textEdit{Range: lspRange{lspPos{h.lo, 0}, lspPos{h.hi, 0}}, NewText: h.text})
		}
	}
	return es, nil
}

// hunk replaces old lines lo..hi (hi excluded) with text.
type hunk struct {
	lo, hi int
	text   string
}

// maxDiff bounds the edit distance lineHunks searches; past it the whole
// span between the common prefix and suffix is one hunk.
const maxDiff = 1000

// lineHunks returns the changed line spans from old to new by the Myers
// diff of their lines.
func lineHunks(old, new []byte) []hunk {
	a, b := bytes.SplitAfter(old, []byte("\n")), bytes.SplitAfter(new, []byte("\n"))
	n, m := len(a), len(b)
	eq := func(i, j int) bool { return bytes.Equal(a[i], b[j]) }
	// trace[d] holds v[k] for k in -d..d after step d (index k+d).
	var trace [][]int
	v := []int{0}
	var dEnd int
	found := false
	for d := 0; d <= min(n+m, maxDiff) && !found; d++ {
		next := make([]int, 2*d+1)
		for k := -d; k <= d; k += 2 {
			var x int
			get := func(k int) int { return v[k+d-1] } // v is the vector of step d-1
			switch {
			case d == 0:
				x = 0
			case k == -d || k != d && get(k-1) < get(k+1):
				x = get(k + 1)
			default:
				x = get(k-1) + 1
			}
			y := x - k
			for x < n && y < m && eq(x, y) {
				x, y = x+1, y+1
			}
			next[k+d] = x
			if x >= n && y >= m {
				found, dEnd = true, d
			}
		}
		trace = append(trace, next)
		v = next
	}
	if !found {
		if e := edits(old, new); len(e) > 0 {
			return []hunk{{e[0].Range.Start.Line, e[0].Range.End.Line, e[0].NewText}}
		}
		return nil
	}
	// Walk back from (n, m) and collect the line pairs that match.
	type pair struct{ x, y int }
	var snakes []pair // matched (x, y) in reverse order
	x, y := n, m
	for d := dEnd; d > 0; d-- {
		prev := trace[d-1] // index k+d-1
		k := x - y
		pk := k - 1
		if k == -d || k != d && prev[k-1+d-1] < prev[k+1+d-1] {
			pk = k + 1
		}
		px := prev[pk+d-1]
		py := px - pk
		for x > px && y > py {
			x, y = x-1, y-1
			snakes = append(snakes, pair{x, y})
		}
		x, y = px, py
	}
	for x > 0 && y > 0 {
		x, y = x-1, y-1
		snakes = append(snakes, pair{x, y})
	}
	// Matched pairs in order; the gaps between them are the hunks.
	var hs []hunk
	pa, pb := 0, 0
	emit := func(ea, eb int) {
		if ea > pa || eb > pb {
			var t bytes.Buffer
			for _, l := range b[pb:eb] {
				t.Write(l)
			}
			hs = append(hs, hunk{pa, ea, t.String()})
		}
	}
	for i := len(snakes) - 1; i >= 0; i-- {
		p := snakes[i]
		emit(p.x, p.y)
		pa, pb = p.x+1, p.y+1
	}
	emit(n, m)
	return hs
}
