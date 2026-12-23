package goplz

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// docLink is an LSP DocumentLink.
type docLink struct {
	Range  lspRange `json:"range"`
	Target string   `json:"target"`
}

// documentLinks answers textDocument/documentLink from the syntax of one
// file and its go.mod, in the order of gopls 0.24: import paths, then URLs
// and issue references in string literals, then in comments. Import paths
// link to pkg.go.dev, with module@version for a module that the go.mod
// requires; GOPRIVATE paths have no link.
//
// Two differences from gopls, on purpose: a URL needs a scheme or "www."
// (gopls also links bare domains such as example.com, with a matcher that
// costs memory in a shared daemon), and each issue reference such as
// golang/go#123 links to its own issue (gopls links every reference in a
// string or comment to the first one).
func (s *server) documentLinks(path string) (any, error) {
	text, ok := s.source(path)
	if !ok || !strings.HasSuffix(path, ".go") {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, path, text, parser.ParseComments|parser.SkipObjectResolution|parser.AllErrors)
	if af == nil {
		return nil, nil
	}
	tf := fset.File(af.Pos())
	out := []docLink{}
	add := func(target string, a, b int) {
		out = append(out, docLink{rangeIn(tf, text, tf.Pos(a), tf.Pos(b)), target})
	}
	if len(af.Imports) > 0 {
		gowork := ""
		for _, kv := range s.cfg.Env {
			if v, ok := strings.CutPrefix(kv, "GOWORK="); ok {
				gowork = v
			}
		}
		mods := modulesOf(filepath.Dir(path), gowork)
		if s.goprivate == nil {
			// A go env that stops with the session is not kept.
			if v, err := goEnvCtx(s.goCtx(false), s.cfg.Env, "GOPRIVATE"); err == nil {
				s.goprivate = &v
			}
		}
		goprivate := ""
		if s.goprivate != nil {
			goprivate = *s.goprivate
		}
		for _, imp := range af.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil || p == "" || module.MatchPrefixPatterns(goprivate, p) {
				continue
			}
			a, b := tf.Offset(imp.Path.Pos()), tf.Offset(imp.Path.End())
			add("https://pkg.go.dev/"+mods.urlPath(p), a+1, b-1)
		}
	}
	var lits []*ast.BasicLit
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				lits = append(lits, n)
			}
		}
		return true
	})
	for _, l := range lits {
		textLinks(l.Value, tf.Offset(l.Pos()), add)
	}
	for _, g := range af.Comments {
		for _, c := range g.List {
			textLinks(c.Text, tf.Offset(c.Pos()), add)
		}
	}
	return out, nil
}

// textLinks reports the http and https URLs and the issue references in
// src, which starts at byte offset base of the file.
func textLinks(src string, base int, add func(target string, a, b int)) {
	for i := 0; i < len(src); {
		a, b := nextURL(src, i)
		if a < 0 {
			break
		}
		i = b
		u, err := url.Parse(src[a:b])
		if err != nil {
			if u, err = url.Parse("//" + src[a:b]); err != nil {
				continue
			}
		}
		if u.Scheme == "" {
			u.Scheme = "https"
		}
		if u.Scheme == "http" || u.Scheme == "https" {
			add(u.String(), base+a, base+b)
		}
	}
	for _, m := range issueRegexp().FindAllStringSubmatchIndex(src, -1) {
		add(fmt.Sprintf("https://github.com/%s/%s/issues/%s", src[m[2]:m[3]], src[m[4]:m[5]], src[m[6]:m[7]]), base+m[0], base+m[1])
	}
}

var issueRegexp = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(\w+)/([\w-]+)#([0-9]+)`) })

// nextURL finds the first URL in src at or after i: a scheme and "://", or
// "www." at the start of a word, then every character up to a space, a
// quote, an angle bracket or a closing bracket that the URL did not open.
// Trailing punctuation such as the period that ends a sentence is not part
// of the URL. It returns -1, -1 when there is none.
func nextURL(src string, i int) (int, int) {
	for ; i < len(src); i++ {
		a := -1
		switch {
		case strings.HasPrefix(src[i:], "://"):
			j := i
			for j > 0 && isSchemeByte(src[j-1]) {
				j--
			}
			for j < i && !isLetter(src[j]) {
				j++ // a scheme starts with a letter
			}
			if j < i {
				a = j
			}
		case strings.HasPrefix(src[i:], "www.") && (i == 0 || !isSchemeByte(src[i-1]) && src[i-1] != '/' && src[i-1] != '@'):
			a = i
		}
		if a < 0 {
			continue
		}
		b, depth := i, 0
	scan:
		for ; b < len(src); b++ {
			switch c := src[b]; c {
			case ' ', '\t', '\n', '\r', '"', '\'', '`', '<', '>':
				break scan
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				if depth == 0 {
					break scan
				}
				depth--
			}
		}
		for b > i && strings.IndexByte(".,:;!?*", src[b-1]) >= 0 {
			b--
		}
		if src[i:b] == "://" || b <= i+4 {
			continue
		}
		return a, b
	}
	return -1, -1
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

func isSchemeByte(c byte) bool {
	return isLetter(c) || '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'
}

// modSet is what the nearest go.mod and go.work say about module paths:
// the modules of the workspace (no version) and the version of each
// required module after the replace directives.
type modSet struct {
	paths    []string // module paths, longest match wins
	resolved []string // "path@version", or "" for a module without one
}

// modulesOf reads the go.mod and go.work that apply to dir. gowork is the
// GOWORK of the client: "" to search the parent directories, "off" for
// none. Both files are small; it reads them per request and keeps nothing.
func modulesOf(dir, gowork string) modSet {
	var ms modSet
	gomod := ""
	for d := dir; ; d = filepath.Dir(d) {
		if gomod == "" {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				gomod = filepath.Join(d, "go.mod")
			}
		}
		if gowork == "" {
			if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil {
				gowork = filepath.Join(d, "go.work")
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	main := func(f string) {
		if b, err := os.ReadFile(f); err == nil {
			if p := modfile.ModulePath(b); p != "" {
				ms.paths, ms.resolved = append(ms.paths, p), append(ms.resolved, "")
			}
		}
	}
	if gowork != "" && gowork != "off" {
		if b, err := os.ReadFile(gowork); err == nil {
			if wf, err := modfile.ParseWork(gowork, b, nil); err == nil {
				for _, u := range wf.Use {
					main(filepath.Join(filepath.Dir(gowork), u.Path, "go.mod"))
				}
			}
		}
	}
	if gomod == "" {
		return ms
	}
	b, err := os.ReadFile(gomod)
	if err != nil {
		return ms
	}
	mf, err := modfile.Parse(gomod, b, nil)
	if err != nil || mf.Module == nil {
		return ms
	}
	ms.paths, ms.resolved = append(ms.paths, mf.Module.Mod.Path), append(ms.resolved, "")
	for _, r := range mf.Require {
		v := r.Mod
		for _, rep := range mf.Replace {
			if rep.Old.Path == v.Path && (rep.Old.Version == "" || rep.Old.Version == v.Version) {
				v = rep.New
				if rep.Old.Version != "" {
					break // an exact match wins over a path-only one
				}
			}
		}
		res := ""
		if v.Version != "" && !modfile.IsDirectoryPath(v.Path) {
			res = v.String()
		}
		ms.paths, ms.resolved = append(ms.paths, r.Mod.Path), append(ms.resolved, res)
	}
	return ms
}

// urlPath is the pkg.go.dev path of the package p: p with its module path
// replaced by module@version when the module has a version.
func (ms modSet) urlPath(p string) string {
	best := -1
	for i, m := range ms.paths {
		if (p == m || strings.HasPrefix(p, m+"/")) && (best < 0 || len(m) > len(ms.paths[best])) {
			best = i
		}
	}
	if best < 0 || ms.resolved[best] == "" {
		return p
	}
	return ms.resolved[best] + p[len(ms.paths[best]):]
}
