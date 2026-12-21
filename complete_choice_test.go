package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestUnimportedMembersChoice: the members of a package that the file does
// not import come from the package gopls would import, also when no package
// of the workspace imports it yet:
//   - a name in std and in the module: the import a file of the same
//     package already has; else the standard library;
//   - a package nothing imports: its exported members, no unexported ones.
func TestUnimportedMembersChoice(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bSrc = "package b\n\nfunc F() {\n\tlog.Fa\n}\n"
	const cSrc = "package c\n\nfunc G() {\n\tlog.Fa\n\tbytes.Fie\n\tutil.he\n\tutil.H\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.22\n",
		"log/log.go":   "package log\n\n// Fatalx is the module's own log function.\nfunc Fatalx(string) {}\n",
		"util/util.go": "package util\n\nfunc Help()   {}\nfunc helper() {}\n",
		"b/other.go":   "package b\n\nimport \"example.com/m/log\"\n\nfunc init() { log.Fatalx(\"x\") }\n",
		"b/b.go":       bSrc,
		"c/c.go":       cSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	open := func(rel, src string) string {
		f := filepath.Join(dir, rel)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
		return f
	}
	bFile, cFile := open("b/b.go", bSrc), open("c/c.go", cSrc)
	// complete asks until the answer has an item (the workspace graph loads
	// in the background), at most 20 s.
	complete := func(file, src, needle string) []compItem {
		var items []compItem
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			var cl struct{ Items []compItem }
			_ = json.Unmarshal(c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(file)}, "position": find(t, src, needle, 0, len(needle))}), &cl)
			if items = cl.Items; len(items) > 0 {
				break
			}
		}
		return items
	}
	imports := func(src string, it compItem) string { return apply(t, src, it.AdditionalTextEdits) }
	labels := func(items []compItem) []string {
		var l []string
		for _, it := range items {
			l = append(l, it.Label)
		}
		return l
	}

	// A file of package b imports the module's log: use it.
	items := complete(bFile, bSrc, "log.Fa")
	if len(items) == 0 || items[0].Label != "Fatalx" || !strings.Contains(imports(bSrc, items[0]), "import \"example.com/m/log\"") {
		t.Errorf("log.Fa in b (a sibling imports the module log): %v", labels(items))
	}

	// No file of package c imports a log: the standard library, as gopls.
	items = complete(cFile, cSrc, "log.Fa")
	if len(items) == 0 || items[0].Label != "Fatal" || !strings.Contains(imports(cSrc, items[0]), "import \"log\"") {
		t.Errorf("log.Fa in c (no sibling import): %v, want Fatal from \"log\"", labels(items))
	}
	for _, it := range items {
		if it.Label == "Fatalx" {
			t.Errorf("log.Fa in c offers Fatalx of the module log")
		}
	}

	// A standard package that no package of the workspace imports.
	items = complete(cFile, cSrc, "bytes.Fie")
	if len(items) == 0 || items[0].Label != "Fields" || !strings.Contains(imports(cSrc, items[0]), "import \"bytes\"") {
		t.Errorf("bytes.Fie: %v, want Fields from \"bytes\"", labels(items))
	}

	// A workspace package that nothing imports: exported members only.
	for _, needle := range []string{"util.he", "util.H"} {
		items = complete(cFile, cSrc, needle)
		if len(items) == 0 || items[0].Label != "Help" || !strings.Contains(imports(cSrc, items[0]), "import \"example.com/m/util\"") {
			t.Errorf("%s: %v, want Help from \"example.com/m/util\"", needle, labels(items))
		}
		for _, it := range items {
			if it.Label == "helper" {
				t.Errorf("%s offers the unexported helper", needle)
			}
		}
	}

	// A change to a file of that package shows in the next completion: the
	// members read from source are not kept past the change.
	if err := os.WriteFile(filepath.Join(dir, "util", "util.go"), []byte("package util\n\nfunc Help()   {}\nfunc Hello() {}\nfunc helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": pathURI(filepath.Join(dir, "util", "util.go")), "type": 2}}})
	found := false
	for end := time.Now().Add(10 * time.Second); !found && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		for _, it := range complete(cFile, cSrc, "util.H") {
			found = found || it.Label == "Hello"
		}
	}
	if !found {
		t.Errorf("util.H after adding Hello to util.go: Hello missing (stale members)")
	}
}
