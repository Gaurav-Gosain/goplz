package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// TestDocumentLinks compares the document links of one file with the reply
// of gopls 0.24 in the same module: import paths to pkg.go.dev, with
// module@version for a required module, without a version for a directory
// replace, and none for a GOPRIVATE path; then URLs and issue references
// in strings and comments. Three links differ from gopls on purpose: the
// bare domains example.com on line 1 and mywww.example.com on line 26 have
// no link, and gopls/x#7 on line 24
// links to its own issue, where gopls repeats golang/go#99.
func TestDocumentLinks(t *testing.T) {
	env := append(testEnv(t), "GOPRIVATE=example.com/priv")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "// Package l links. See https://go.dev/doc/effective_go#names and http://example.com/a_b?x=1&y=2.\n// Also www.example.org/path, (https://pkg.go.dev/fmt), example.com, and golang/go#1234.\n// A trailing dot: https://go.dev/blog. Quoted \"https://q.example/x\".\n// mailto:someone and ftp://files.example/x are not linked.\npackage l\n\nimport (\n\t\"fmt\"\n\tx \"golang.org/x/mod/module\"\n\t\"example.com/l/sub\"\n\t\"golang.org/x/mod/semver\"\n\t\"example.com/priv/q\"\n\t\"example.com/dir/pkg\"\n)\n\nvar _ = sub.X\nvar _ = x.Version{}\nvar _ = semver.Max\nvar _ = q.Q\nvar _ = pkg.Z\n\nconst U = \"see https://example.net/é/path for more\"\nconst R = \x60raw https://raw.example/a)b) end\x60\n\nfunc F() { fmt.Println(\"golang/go#99 and gopls/x#7\") }\n\nconst W = \"https://en.wikipedia.org/wiki/Go_(language), mywww.example.com and www.x.org.\"\n"
	dir := writeTree(t, map[string]string{
		"l/go.mod":       "module example.com/l\n\ngo 1.22\n\nrequire (\n\tgolang.org/x/mod v0.42.0\n\texample.com/dir v1.0.0\n\texample.com/priv v1.0.0\n)\n\nreplace example.com/dir => ../dir\n\nreplace example.com/priv => ../priv\n",
		"l/l.go":         src,
		"l/sub/sub.go":   "package sub\n\nvar X int\n",
		"dir/go.mod":     "module example.com/dir\n\ngo 1.22\n",
		"dir/pkg/pkg.go": "package pkg\n\nvar Z int\n",
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(filepath.Join(dir, "l")), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "l", "l.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	var ls []docLink
	if err := json.Unmarshal(c.call("textDocument/documentLink", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}}), &ls); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"7:2-7:5 https://pkg.go.dev/fmt",
		"8:4-8:27 https://pkg.go.dev/golang.org/x/mod@v0.42.0/module",
		"9:2-9:19 https://pkg.go.dev/example.com/l/sub",
		"10:2-10:25 https://pkg.go.dev/golang.org/x/mod@v0.42.0/semver",
		"12:2-12:21 https://pkg.go.dev/example.com/dir/pkg",
		"21:15-21:41 https://example.net/%C3%A9/path",
		"22:15-22:36 https://raw.example/a",
		"24:24-24:36 https://github.com/golang/go/issues/99",
		"24:41-24:50 https://github.com/gopls/x/issues/7",
		"26:11-26:54 https://en.wikipedia.org/wiki/Go_(language)",
		"26:78-26:87 https://www.x.org",
		"0:24-0:61 https://go.dev/doc/effective_go#names",
		"0:66-0:96 http://example.com/a_b?x=1&y=2",
		"1:8-1:28 https://www.example.org/path",
		"1:31-1:53 https://pkg.go.dev/fmt",
		"1:73-1:87 https://github.com/golang/go/issues/1234",
		"2:19-2:38 https://go.dev/blog",
		"2:48-2:67 https://q.example/x",
	}
	var got []string
	for _, l := range ls {
		got = append(got, fmt.Sprintf("%d:%d-%d:%d %s", l.Range.Start.Line, l.Range.Start.Character, l.Range.End.Line, l.Range.End.Character, l.Target))
	}
	for i := range max(len(got), len(want)) {
		g, w := "", ""
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("link %d: got %q, want %q", i, g, w)
		}
	}
}

// TestDocumentLinksWorkspace checks import links in a go.work workspace: a
// module of the workspace has no version in its link, even when the go.mod
// requires it with one, because the workspace module replaces every
// version (go help work). gopls cannot load this layout offline, so the
// expected links follow that rule; the other link keeps its version.
func TestDocumentLinksWorkspace(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nimport (\n\t\"example.com/w/p\"\n\t\"golang.org/x/mod/semver\"\n)\n\nvar _ = p.P\nvar _ = semver.Max\n"
	dir := writeTree(t, map[string]string{
		"go.work":  "go 1.22\n\nuse (\n\t./a\n\t./w\n)\n",
		"a/go.mod": "module example.com/a\n\ngo 1.22\n\nrequire (\n\texample.com/w v1.0.0\n\tgolang.org/x/mod v0.42.0\n)\n",
		"a/a.go":   src,
		"w/go.mod": "module example.com/w\n\ngo 1.22\n",
		"w/p/p.go": "package p\n\nvar P int\n",
	})
	c := startServer(t, append(env, "GOWORK="+filepath.Join(dir, "go.work")))
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "a", "a.go")
	var ls []docLink
	if err := json.Unmarshal(c.call("textDocument/documentLink", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}}), &ls); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range ls {
		got = append(got, l.Target)
	}
	want := []string{"https://pkg.go.dev/example.com/w/p", "https://pkg.go.dev/golang.org/x/mod@v0.42.0/semver"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("links:\n got %v\nwant %v", got, want)
	}
}
