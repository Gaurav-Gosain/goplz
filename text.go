package goplz

import (
	"bytes"
	"go/token"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"
)

// lineAt returns line n (0-based) of text without its newline, or nil.
func lineAt(text []byte, n int) []byte {
	for i := 0; i < n; i++ {
		j := bytes.IndexByte(text, '\n')
		if j < 0 {
			return nil
		}
		text = text[j+1:]
	}
	if j := bytes.IndexByte(text, '\n'); j >= 0 {
		text = text[:j]
	}
	return text
}

// utf16Col converts a byte column of a line to UTF-16 code units.
func utf16Col(line []byte, col int) int {
	if col > len(line) {
		col = len(line)
	}
	n := 0
	for i := 0; i < col; {
		r, size := utf8.DecodeRune(line[i:])
		i += size
		n += len(utf16.Encode([]rune{r}))
	}
	return n
}

// byteCol converts a UTF-16 column of a line to a byte column.
func byteCol(line []byte, col int) int {
	n := 0
	i := 0
	for i < len(line) && n < col {
		r, size := utf8.DecodeRune(line[i:])
		i += size
		n += len(utf16.Encode([]rune{r}))
	}
	return i
}

// offsetOf returns the byte offset of a 0-based line and byte column.
func offsetOf(text []byte, line, col int) int {
	off := 0
	for i := 0; i < line; i++ {
		j := bytes.IndexByte(text[off:], '\n')
		if j < 0 {
			return len(text)
		}
		off += j + 1
	}
	return min(off+col, len(text))
}

type lspPos struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPos `json:"start"`
	End   lspPos `json:"end"`
}

type location struct {
	URI   string   `json:"uri"`
	Range lspRange `json:"range"`
}

// posIn converts p of tf, whose source is text, to an LSP position. It
// reads the line of p only, so a request that converts a position per node
// stays linear in the size of the file (lineAt scans from the file start).
func posIn(tf *token.File, text []byte, p token.Pos) lspPos {
	pos, _ := posInScan(tf, text, p)
	return pos
}

// posInScan is posIn, and the number of bytes of text it read: the length
// of the line of p at most.
func posInScan(tf *token.File, text []byte, p token.Pos) (lspPos, int) {
	pp := tf.PositionFor(p, false)
	off := min(tf.Offset(p), len(text))
	start := min(max(off-(pp.Column-1), 0), off)
	line := text[start:]
	if j := bytes.IndexByte(line, '\n'); j >= 0 {
		line = line[:j]
	}
	return lspPos{pp.Line - 1, utf16Col(line, off-start)}, len(line)
}

// rangeIn converts the positions a and b of tf to an LSP range (posIn).
func rangeIn(tf *token.File, text []byte, a, b token.Pos) lspRange {
	return lspRange{posIn(tf, text, a), posIn(tf, text, b)}
}

// lineStarts returns the offset of the start of each line of text.
func lineStarts(text []byte) []int {
	starts := []int{0}
	for i, c := range text {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// rangeOf converts byte positions to an LSP range on text.
func rangeOf(text []byte, line, col, endLine, endCol int) lspRange {
	return lspRange{
		Start: lspPos{line, utf16Col(lineAt(text, line), col)},
		End:   lspPos{endLine, utf16Col(lineAt(text, endLine), endCol)},
	}
}

func uriPath(uri string) string {
	if !strings.HasPrefix(uri, "file://") {
		return ""
	}
	u, err := url.Parse(uri)
	if err != nil {
		return strings.TrimPrefix(uri, "file://")
	}
	return filepath.Clean(u.Path)
}

func pathURI(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(clientPath(path))}).String()
}

// The go command names files by their resolved paths, while an editor may
// name them through a symlinked directory (on macOS, /var is /private/var).
// The server works on resolved paths: realPath resolves the directory of
// each path the client sends and records the pair, and clientPath maps a
// resolved path back to the form the client used.
var (
	realDirs   sync.Map // directory as the client names it -> resolved directory
	clientDirs sync.Map // resolved directory -> directory as the client names it
	anyAlias   atomic.Bool
)

// realPath returns path with its directory resolved. A path whose directory
// does not exist stays as it is.
func realPath(path string) string {
	dir, base := filepath.Dir(path), filepath.Base(path)
	if v, ok := realDirs.Load(dir); ok {
		return filepath.Join(v.(string), base)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return path
	}
	realDirs.Store(dir, real)
	if real != dir {
		// Record the pair and its parents up to the link itself, so files
		// of other packages map back too. A root is never recorded: /private
		// is not /.
		for c, r := dir, real; c != r && filepath.Dir(c) != c && filepath.Dir(r) != r; c, r = filepath.Dir(c), filepath.Dir(r) {
			clientDirs.Store(r, c)
			if filepath.Base(c) != filepath.Base(r) {
				break
			}
		}
		anyAlias.Store(true)
	}
	return filepath.Join(real, base)
}

// realDir returns dir resolved, or dir when it does not exist.
func realDir(dir string) string {
	p := realPath(filepath.Join(dir, "x"))
	return filepath.Dir(p)
}

// clientPath maps a resolved path back to the form the client used.
func clientPath(path string) string {
	if !anyAlias.Load() {
		return path
	}
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		if v, ok := clientDirs.Load(d); ok {
			rel, err := filepath.Rel(d, path)
			if err != nil {
				return path
			}
			return filepath.Join(v.(string), rel)
		}
		if d == filepath.Dir(d) {
			return path
		}
	}
}
