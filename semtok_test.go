package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// decodeTokens renders semantic token data as "line:col len type/mods".
func decodeTokens(data []uint32) []string {
	var out []string
	line, col := 0, 0
	for i := 0; i+4 < len(data); i += 5 {
		if data[i] > 0 {
			line, col = line+int(data[i]), int(data[i+1])
		} else {
			col += int(data[i+1])
		}
		var mods []string
		for b, m := range semMods {
			if data[i+4]&(1<<b) != 0 {
				mods = append(mods, m)
			}
		}
		s := fmt.Sprintf("%d:%d %d %s", line, col, data[i+2], semTypes[data[i+3]])
		if len(mods) > 0 {
			s += "/" + strings.Join(mods, "+")
		}
		out = append(out, s)
	}
	return out
}

func TestSemanticTokens(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package b\n\nimport \"fmt\"\n\n/* a\nb */\ntype T[P any] struct{ F int }\n\nfunc (t T[P]) M(x P) string {\n\tconst k = 1\n\tfmt.Println(t.F, x, k, nil, len(\"é\"))\n\ts := \"😀é\"; _ = s + \"x\" // é\n\treturn \"\"\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"b/b.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	var res struct{ Data []uint32 }
	_ = json.Unmarshal(c.call("textDocument/semanticTokens/full", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}}), &res)
	got := strings.Join(decodeTokens(res.Data), "\n")
	for _, want := range []string{
		"0:0 7 keyword", "0:8 1 namespace", "2:7 5 string",
		"4:0 4 comment", "5:0 4 comment",
		"6:5 1 type/declaration", "6:7 1 typeParameter/declaration", "6:9 3 type/defaultLibrary", "6:22 1 property/declaration",
		"8:6 1 parameter/declaration", "8:10 1 typeParameter/declaration", "8:14 1 method/declaration", "8:16 1 parameter/declaration", "8:18 1 typeParameter", "8:21 6 type/defaultLibrary",
		"9:7 1 variable/declaration+readonly", "9:11 1 number",
		"10:1 3 namespace", "10:5 7 function", "10:13 1 parameter", "10:15 1 property", "10:18 1 parameter", "10:21 1 variable/readonly",
		"10:24 3 variable/readonly+defaultLibrary", "10:29 3 function/defaultLibrary", "10:33 3 string",
		"11:1 1 variable/declaration", "11:6 5 string", "11:17 1 variable", "11:21 3 string", "11:25 4 comment",
	} {
		if !strings.Contains("\n"+got+"\n", "\n"+want+"\n") {
			t.Errorf("no token %q in\n%s", want, got)
		}
	}
	// A range: only its lines, relative to the start of the file.
	_ = json.Unmarshal(c.call("textDocument/semanticTokens/range", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "range": lspRange{lspPos{9, 0}, lspPos{9, 20}}}), &res)
	if got := strings.Join(decodeTokens(res.Data), ", "); got != "9:1 5 keyword, 9:7 1 variable/declaration+readonly, 9:11 1 number" {
		t.Errorf("range: %s", got)
	}
}
