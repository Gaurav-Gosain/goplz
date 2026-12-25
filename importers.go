package goplz

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// importerQuiet is how long a session waits without an edit before
	// checking closed importers.
	importerQuiet = 30 * time.Second
	// maxDirectImporters bounds the closed direct importers checked per run.
	maxDirectImporters = 10
	// maxFarImporters bounds the closed transitive importers checked after a
	// save.
	maxFarImporters = 20
)

// recvBaseName returns the base type identifier name of a method receiver,
// unwrapping pointers and generic type parameters, or "".
func recvBaseName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	e := recv.List[0].Type
	if st, ok := e.(*ast.StarExpr); ok {
		e = st.X
	}
	switch x := e.(type) {
	case *ast.IndexExpr:
		e = x.X
	case *ast.IndexListExpr:
		e = x.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func inFuncBody(tf *token.File, af *ast.File, off int) bool {
	if tf == nil {
		return false
	}
	for _, d := range af.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil || !fd.Body.Lbrace.IsValid() || !fd.Body.Rbrace.IsValid() {
			continue
		}
		if off >= tf.Offset(fd.Body.Lbrace) && off <= tf.Offset(fd.Body.Rbrace) {
			return true
		}
	}
	return false
}

func sliceTokens(tf *token.File, text []byte, from, to token.Pos) string {
	if tf == nil || !from.IsValid() || !to.IsValid() {
		return ""
	}
	a, b := tf.Offset(from), tf.Offset(to)
	if a < 0 || b > len(text) || a > b {
		return ""
	}
	h := sha256.New()
	hashTokens(h, text[a:b])
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func defaultImportName(impPath string) string {
	base := path.Base(impPath)
	if isMajorVersion(base) {
		dir := path.Dir(impPath)
		if dir != "." && dir != "/" {
			base = path.Base(dir)
		}
	}
	return base
}

func isMajorVersion(s string) bool {
	if len(s) < 2 || s[0] != 'v' || s[1] < '2' || s[1] > '9' {
		return false
	}
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func constBlockHasDeps(d *ast.GenDecl) bool {
	if d.Tok != token.CONST {
		return false
	}
	for _, sp := range d.Specs {
		vs, ok := sp.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) == 0 {
			return true
		}
		for _, v := range vs.Values {
			found := false
			ast.Inspect(v, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "iota" {
					found = true
					return false
				}
				return !found
			})
			if found {
				return true
			}
		}
	}
	return false
}

// pkgExportedAPI hashes the exported API of meta from src: exported types,
// functions, methods, variables, constants, any unexported declarations and
// imports reachable from them, and iota-dependent preceding const specs.
// Function bodies, comments, formatting, test files, and unreachable
// unexported declarations do not change the hash.
func pkgExportedAPI(meta *pkgMeta, src sourceFunc) string {
	if meta == nil {
		return ""
	}
	var goFiles []string
	for _, f := range meta.Files {
		if !strings.HasSuffix(f, "_test.go") {
			goFiles = append(goFiles, f)
		}
	}
	slices.Sort(goFiles)

	type apiFile struct {
		aliases      map[string]string
		defaultNames map[string]string
		unnamed      []string
		dot          []string
		pkgRefs      map[string]bool
		used         bool
	}
	type apiDecl struct {
		key     string
		fileIdx int
		nodes   []ast.Node
		seen    bool
	}
	type apiConstBlock struct {
		id      int
		specs   []*apiDecl
		ordered bool
	}
	type blockRef struct {
		b   *apiConstBlock
		idx int
	}

	var items []string
	var pkgName string
	files := make([]*apiFile, len(goFiles))
	byName := map[string][]*apiDecl{}
	methodsByRecv := map[string][]*apiDecl{}
	specBlock := map[*apiDecl]blockRef{}
	var seedNames []string
	var exportedMethods []struct {
		item *apiDecl
		recv string
	}
	nextBlock := 0

	for fileIdx, f := range goFiles {
		fi := &apiFile{
			aliases:      map[string]string{},
			defaultNames: map[string]string{},
			pkgRefs:      map[string]bool{},
		}
		files[fileIdx] = fi
		text, ok := src(f)
		if !ok {
			items = append(items, "missing:"+f)
			continue
		}
		fset := token.NewFileSet()
		af, parseErr := parser.ParseFile(fset, f, text, parser.SkipObjectResolution)
		if af == nil {
			items = append(items, "raw:"+f+":"+digest(text))
			continue
		}
		if pkgName == "" && af.Name != nil {
			pkgName = af.Name.Name
		}
		tf := fset.File(af.Pos())
		if parseErr != nil {
			outside := false
			if el, ok := parseErr.(scanner.ErrorList); ok {
				for _, e := range el {
					if !inFuncBody(tf, af, e.Pos.Offset) {
						outside = true
						break
					}
				}
			} else {
				outside = true
			}
			if outside {
				items = append(items, "err:"+f+":"+declHash(f, text))
				continue
			}
		}
		for _, is := range af.Imports {
			impPath, err := strconv.Unquote(is.Path.Value)
			if err != nil {
				continue
			}
			if mapped, ok := meta.ImportMap[impPath]; ok {
				impPath = mapped
			}
			if is.Name != nil {
				switch is.Name.Name {
				case "_":
					continue
				case ".":
					fi.dot = append(fi.dot, impPath)
				default:
					fi.aliases[is.Name.Name] = impPath
				}
				continue
			}
			fi.unnamed = append(fi.unnamed, impPath)
			if def := defaultImportName(impPath); def != "" {
				fi.defaultNames[def] = impPath
			}
		}
		for _, decl := range af.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				end := d.End()
				if d.Body != nil && d.Body.Lbrace.IsValid() {
					end = d.Body.Lbrace
				}
				tok := sliceTokens(tf, text, d.Pos(), end)
				if d.Recv == nil {
					if d.Name.Name == "init" || d.Name.Name == "_" {
						continue
					}
					item := &apiDecl{
						key:     "func:" + d.Name.Name + ":" + tok,
						fileIdx: fileIdx,
						nodes:   []ast.Node{d.Type},
					}
					byName[d.Name.Name] = append(byName[d.Name.Name], item)
					if d.Name.IsExported() {
						seedNames = append(seedNames, d.Name.Name)
					}
				} else {
					rn := recvBaseName(d.Recv)
					item := &apiDecl{
						key:     "method:" + rn + "." + d.Name.Name + ":" + tok,
						fileIdx: fileIdx,
						nodes:   []ast.Node{d.Recv, d.Type},
					}
					methodsByRecv[rn] = append(methodsByRecv[rn], item)
					if d.Name.IsExported() {
						exportedMethods = append(exportedMethods, struct {
							item *apiDecl
							recv string
						}{item, rn})
					}
				}
			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					for _, sp := range d.Specs {
						ts, ok := sp.(*ast.TypeSpec)
						if !ok || ts.Name.Name == "_" {
							continue
						}
						tok := sliceTokens(tf, text, ts.Pos(), ts.End())
						item := &apiDecl{
							key:     "type:" + ts.Name.Name + ":" + tok,
							fileIdx: fileIdx,
							nodes:   []ast.Node{ts.TypeParams, ts.Type},
						}
						byName[ts.Name.Name] = append(byName[ts.Name.Name], item)
						if ts.Name.IsExported() {
							seedNames = append(seedNames, ts.Name.Name)
						}
					}
				case token.VAR, token.CONST:
					ordered := constBlockHasDeps(d)
					var cb *apiConstBlock
					if ordered {
						cb = &apiConstBlock{id: nextBlock, ordered: true}
						nextBlock++
					}
					for idx, sp := range d.Specs {
						vs, ok := sp.(*ast.ValueSpec)
						if !ok || len(vs.Names) == 0 {
							continue
						}
						allBlank := true
						for _, id := range vs.Names {
							if id.Name != "_" {
								allBlank = false
								break
							}
						}
						if allBlank && !ordered {
							continue
						}
						tok := sliceTokens(tf, text, vs.Pos(), vs.End())
						var key string
						if ordered {
							key = fmt.Sprintf("constb:%d:%06d:%s", cb.id, idx, tok)
						} else {
							key = d.Tok.String() + ":" + vs.Names[0].Name + ":" + tok
						}
						nodes := make([]ast.Node, 0, 1+len(vs.Values))
						if vs.Type != nil {
							nodes = append(nodes, vs.Type)
						}
						for _, v := range vs.Values {
							nodes = append(nodes, v)
						}
						item := &apiDecl{key: key, fileIdx: fileIdx, nodes: nodes}
						if ordered {
							cb.specs = append(cb.specs, item)
							specBlock[item] = blockRef{b: cb, idx: len(cb.specs) - 1}
						}
						for _, id := range vs.Names {
							if id.Name != "_" {
								byName[id.Name] = append(byName[id.Name], item)
							}
							if id.IsExported() {
								seedNames = append(seedNames, id.Name)
							}
						}
					}
				}
			}
		}
	}

	var work []*apiDecl
	var mark func(d *apiDecl)
	mark = func(d *apiDecl) {
		if d.seen {
			return
		}
		d.seen = true
		files[d.fileIdx].used = true
		work = append(work, d)
		if sb, ok := specBlock[d]; ok && sb.b.ordered {
			for i := range sb.idx {
				mark(sb.b.specs[i])
			}
		}
	}
	seenNames := map[string]bool{}
	markName := func(name string) {
		if name == "" || seenNames[name] {
			return
		}
		seenNames[name] = true
		for _, d := range byName[name] {
			mark(d)
		}
		for _, m := range methodsByRecv[name] {
			mark(m)
		}
	}

	for _, n := range seedNames {
		markName(n)
	}
	for _, em := range exportedMethods {
		mark(em.item)
		markName(em.recv)
	}

	for head := 0; head < len(work); head++ {
		cur := work[head]
		fi := files[cur.fileIdx]
		var walk func(n ast.Node)
		walk = func(n ast.Node) {
			if n == nil {
				return
			}
			ast.Inspect(n, func(sub ast.Node) bool {
				switch x := sub.(type) {
				case *ast.SelectorExpr:
					if id, ok := x.X.(*ast.Ident); ok {
						if len(byName[id.Name]) > 0 {
							markName(id.Name)
						} else {
							fi.pkgRefs[id.Name] = true
						}
					} else {
						walk(x.X)
					}
					return false
				case *ast.Ident:
					if len(byName[x.Name]) > 0 {
						markName(x.Name)
					}
				}
				return true
			})
		}
		for _, node := range cur.nodes {
			walk(node)
		}
	}

	items = append(items, "pkg:"+pkgName)
	for _, d := range work {
		items = append(items, d.key)
	}
	for _, fi := range files {
		if !fi.used {
			continue
		}
		for _, p := range fi.dot {
			items = append(items, "dot:"+p)
		}
		unresolved := false
		for ref := range fi.pkgRefs {
			if p, ok := fi.aliases[ref]; ok {
				items = append(items, "imp:"+ref+"="+p)
			} else if p, ok := fi.defaultNames[ref]; ok {
				items = append(items, "imp:"+ref+"="+p)
			} else {
				unresolved = true
			}
		}
		if unresolved {
			for _, p := range fi.unnamed {
				items = append(items, "uimp:"+p)
			}
		}
	}

	slices.Sort(items)
	items = slices.Compact(items)
	h := sha256.New()
	for _, it := range items {
		h.Write([]byte(it))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
