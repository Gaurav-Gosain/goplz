package golsp

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAnalyzers(t *testing.T) {
	env := testEnv(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"b/b.go": "package b\n\nfunc F() {}\n",
		"b/c.go": "package b\n\nimport \"fmt\"\n\nfunc G() { fmt.Printf(\"%d\\n\", \"s\") }\n",
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": "package b\n\nfunc F() {}\n"}})
	ds := c.waitDiags(filepath.Join(dir, "b", "c.go"), func(ds []map[string]any) bool { return len(ds) > 0 })
	if m, _ := ds[0]["message"].(string); !strings.Contains(m, "wrong type string") || ds[0]["source"] != "printf" || ds[0]["severity"].(float64) != 2 {
		t.Errorf("printf diagnostic: %v", ds)
	}
}
