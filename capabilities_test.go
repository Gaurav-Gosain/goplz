package goplz

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// notifications are the methods of the dispatch switch that need no
// capability: notifications and the session requests.
var notifications = map[string]bool{
	"initialize": true, "initialized": true, "shutdown": true, "exit": true,
	"$/cancelRequest": true, "$/setTrace": true,
	"workspace/didChangeConfiguration": true, "workspace/didChangeWatchedFiles": true,
	"textDocument/didOpen": true, "textDocument/didChange": true,
	"textDocument/didSave": true, "textDocument/didClose": true,
}

// capabilityFor is the server capability that tells an editor to send
// method.
func capabilityFor(method string) string {
	switch {
	case method == "textDocument/formatting":
		return "documentFormattingProvider"
	case method == "textDocument/rangeFormatting":
		return "documentRangeFormattingProvider"
	case method == "textDocument/prepareRename":
		return "renameProvider" // with prepareProvider, checked in TestPrepareRename
	case method == "textDocument/prepareCallHierarchy", strings.HasPrefix(method, "callHierarchy/"):
		return "callHierarchyProvider"
	case method == "textDocument/prepareTypeHierarchy", strings.HasPrefix(method, "typeHierarchy/"):
		return "typeHierarchyProvider"
	case strings.HasPrefix(method, "textDocument/semanticTokens/"):
		return "semanticTokensProvider"
	case method == "workspace/executeCommand":
		return "executeCommandProvider"
	case method == "workspace/symbol":
		return "workspaceSymbolProvider"
	}
	return strings.TrimPrefix(method, "textDocument/") + "Provider"
}

// dispatchMethods returns the case labels of the switch in server.go that
// handles "initialize": every method the server answers.
func dispatchMethods(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		var labels []string
		for _, st := range sw.Body.List {
			for _, e := range st.(*ast.CaseClause).List {
				if bl, ok := e.(*ast.BasicLit); ok && bl.Kind == token.STRING {
					s, _ := strconv.Unquote(bl.Value)
					labels = append(labels, s)
				}
			}
		}
		for _, l := range labels {
			if l == "initialize" {
				out = labels
				return false
			}
		}
		return true
	})
	if len(out) == 0 {
		t.Fatal("server.go: no switch handles initialize")
	}
	return out
}

// TestCapabilitiesListHandlers checks that the initialize reply lists a
// capability for every request the server handles. An editor sends only
// the requests that the capabilities list.
func TestCapabilitiesListHandlers(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n"})
	c := startServer(t, env)
	var res struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}}), &res); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range dispatchMethods(t) {
		if notifications[m] {
			continue
		}
		n++
		capName := capabilityFor(m)
		v, ok := res.Capabilities[capName]
		if !ok || string(v) == "false" || string(v) == "null" {
			t.Errorf("the server handles %s, but initialize does not list %s", m, capName)
		}
	}
	if n < 15 {
		t.Errorf("found %d requests in the dispatch switch: want at least 15", n)
	}
}
