package goplz

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strings"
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
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}
