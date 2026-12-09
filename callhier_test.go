package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestCallHierarchy(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nimport \"strings\"\n\ntype T struct{}\n\nfunc (T) M() string { return Leaf() }\n\nfunc Leaf() string { return strings.ToUpper(\"x\") }\n\nfunc Mid() string {\n\tvar t T\n\treturn Leaf() + t.M() + Leaf()\n}\n"
	const bSrc = "package b\n\nimport \"example.com/m/a\"\n\nfunc Top() { _ = a.Mid() + a.Leaf() }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
		"b/b.go": bSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})

	prepare := func(at lspPos) callItem {
		var items []callItem
		_ = json.Unmarshal(c.call("textDocument/prepareCallHierarchy", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": at}), &items)
		if len(items) != 1 {
			t.Fatalf("prepare: %+v", items)
		}
		return items[0]
	}
	// From a call site: the item is at the declaration.
	leaf := prepare(find(t, aSrc, "Leaf()", 0, 1))
	if leaf.Name != "Leaf" || leaf.Kind != skFunction || leaf.SelectionRange.Start != find(t, aSrc, "Leaf()", 1, 0) {
		t.Errorf("prepare Leaf: %+v", leaf)
	}

	var in []incomingCall
	_ = json.Unmarshal(c.call("callHierarchy/incomingCalls", map[string]any{"item": leaf}), &in)
	var got []string
	for _, ic := range in {
		got = append(got, fmt.Sprintf("%s %s %d", ic.From.Name, filepath.Base(uriPath(ic.From.URI)), len(ic.FromRanges)))
	}
	sort.Strings(got)
	if g := strings.Join(got, ", "); g != "M a.go 1, Mid a.go 2, Top b.go 1" {
		t.Errorf("incoming calls of Leaf: %s", g)
	}

	if leaf.Range.Start != find(t, aSrc, "func Leaf", 0, 0) || leaf.Range.End.Line != leaf.Range.Start.Line {
		t.Errorf("prepare Leaf: the range is not the declaration: %+v", leaf.Range)
	}

	mid := prepare(find(t, aSrc, "Mid()", 0, 0))
	if mid.Range.Start != find(t, aSrc, "func Mid", 0, 0) || mid.Range.End != (lspPos{13, 1}) || mid.SelectionRange.Start != find(t, aSrc, "Mid()", 0, 0) {
		t.Errorf("prepare Mid: %+v", mid)
	}
	var out []outgoingCall
	_ = json.Unmarshal(c.call("callHierarchy/outgoingCalls", map[string]any{"item": mid}), &out)
	got = nil
	for _, oc := range out {
		got = append(got, fmt.Sprintf("%s %d %d", oc.To.Name, oc.To.Kind, len(oc.FromRanges)))
	}
	if g := strings.Join(got, ", "); g != fmt.Sprintf("Leaf %d 2, M %d 1", skFunction, skMethod) {
		t.Errorf("outgoing calls of Mid: %s", g)
	}
	// Calls into another package resolve to the declaration there.
	var leafOut []outgoingCall
	_ = json.Unmarshal(c.call("callHierarchy/outgoingCalls", map[string]any{"item": leaf}), &leafOut)
	if len(leafOut) != 1 || leafOut[0].To.Name != "ToUpper" || !strings.HasSuffix(uriPath(leafOut[0].To.URI), "strings.go") {
		t.Errorf("outgoing calls of Leaf: %+v", leafOut)
	}

	// Outgoing calls of a function in a file that is not open.
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	var items []callItem
	_ = json.Unmarshal(c.call("textDocument/prepareCallHierarchy", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "Mid()", 0, 0)}), &items)
	if len(items) != 1 || uriPath(items[0].URI) != aFile {
		t.Fatalf("prepare a.Mid from b: %+v", items)
	}
	out = nil
	_ = json.Unmarshal(c.call("callHierarchy/outgoingCalls", map[string]any{"item": items[0]}), &out)
	got = nil
	for _, oc := range out {
		got = append(got, fmt.Sprintf("%s %d %d", oc.To.Name, oc.To.Kind, len(oc.FromRanges)))
	}
	if g := strings.Join(got, ", "); g != fmt.Sprintf("Leaf %d 2, M %d 1", skFunction, skMethod) {
		t.Errorf("outgoing calls of Mid, closed: %s", g)
	}
}

// Incoming calls of a standard library function are the calls in the
// workspace, as in gopls: the item's file lies outside the workspace.
func TestIncomingCallsOfStdFunction(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nimport \"strings\"\n\nfunc Leaf() string { return strings.ToUpper(\"x\") }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
	var items []callItem
	_ = json.Unmarshal(c.call("textDocument/prepareCallHierarchy", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, aSrc, "ToUpper", 0, 0)}), &items)
	if len(items) != 1 || items[0].Name != "ToUpper" {
		t.Fatalf("prepare ToUpper: %+v", items)
	}
	var in []incomingCall
	_ = json.Unmarshal(c.call("callHierarchy/incomingCalls", map[string]any{"item": items[0]}), &in)
	if len(in) != 1 || in[0].From.Name != "Leaf" || uriPath(in[0].From.URI) != aFile {
		t.Errorf("incoming calls of strings.ToUpper: %+v", in)
	}
}

// Every request gets a response, on a builtin and where nothing resolves:
// a client waits for each one.
func TestEveryRequestReplies(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\n// A comment.\nfunc F(s []int) []int {\n\treturn append(s, 1)\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
	td := map[string]any{"uri": pathURI(aFile)}
	methods := []string{"textDocument/hover", "textDocument/definition", "textDocument/typeDefinition",
		"textDocument/references", "textDocument/implementation", "textDocument/documentHighlight",
		"textDocument/prepareCallHierarchy", "textDocument/signatureHelp", "textDocument/completion",
		"textDocument/prepareRename"}
	for _, at := range []lspPos{find(t, aSrc, "append", 0, 0), find(t, aSrc, "comment", 0, 0), {0, 0}} {
		for _, m := range methods {
			params := map[string]any{"textDocument": td, "position": at}
			if m == "textDocument/references" {
				params["context"] = map[string]any{"includeDeclaration": true}
			}
			c.callErr(m, params) // fails the test after 2 minutes without a reply
		}
	}
	item := callItem{Name: "append", URI: pathURI(aFile), Range: lspRange{find(t, aSrc, "append", 0, 0), find(t, aSrc, "append", 0, 6)}}
	item.SelectionRange = item.Range
	for _, m := range []string{"callHierarchy/incomingCalls", "callHierarchy/outgoingCalls"} {
		c.callErr(m, map[string]any{"item": item})
	}
}
