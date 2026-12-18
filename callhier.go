package goplz

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
)

type callItem struct {
	Name           string   `json:"name"`
	Kind           int      `json:"kind"`
	Detail         string   `json:"detail,omitempty"`
	URI            string   `json:"uri"`
	Range          lspRange `json:"range"`
	SelectionRange lspRange `json:"selectionRange"`
}

type incomingCall struct {
	From       callItem   `json:"from"`
	FromRanges []lspRange `json:"fromRanges"`
}

type outgoingCall struct {
	To         callItem   `json:"to"`
	FromRanges []lspRange `json:"fromRanges"`
}

// funcAt returns the function or method named at pos.
func (s *server) funcAt(path string, pos lspPos) (*checked, *types.Func, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil {
		return nil, nil, err
	}
	fn, _ := obj.(*types.Func)
	return c, fn, nil
}

// parsedFile is a file parsed with bodies, for the ranges of declarations.
type parsedFile struct {
	fset *token.FileSet
	af   *ast.File
	text []byte
}

// funcItem returns the item of fn at its declaration: Range covers the
// declaration, SelectionRange the name. files caches the parsed files of
// one request.
func (s *server) funcItem(c *checked, fn *types.Func, files map[string]*parsedFile) (callItem, bool) {
	p, ok := s.position(c, fn)
	if !ok {
		return callItem{}, false
	}
	loc, ok := s.locationOf(p, fn.Name())
	if !ok {
		return callItem{}, false
	}
	it := callItem{Name: fn.Name(), Kind: skFunction, URI: loc.URI, Range: loc.Range, SelectionRange: loc.Range}
	pf, seen := files[p.Filename]
	if !seen {
		if text, ok := s.source(p.Filename); ok {
			fset := token.NewFileSet()
			if af, _ := parser.ParseFile(fset, p.Filename, text, parser.SkipObjectResolution); af != nil {
				pf = &parsedFile{fset, af, text}
			}
		}
		files[p.Filename] = pf
	}
	if pf != nil {
		for _, d := range pf.af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn.Name() || pf.fset.PositionFor(fd.Name.Pos(), false).Line != p.Line {
				continue
			}
			a, z := pf.fset.PositionFor(fd.Pos(), false), pf.fset.PositionFor(fd.End(), false)
			it.Range = rangeOf(pf.text, a.Line-1, a.Column-1, z.Line-1, z.Column-1)
			break
		}
	}
	if fn.Pkg() != nil {
		it.Detail = fn.Pkg().Path()
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		it.Kind = skMethod
		t := sig.Recv().Type()
		if pt, ok := t.(*types.Pointer); ok {
			t = pt.Elem()
		}
		if n, ok := t.(*types.Named); ok {
			it.Detail += "." + n.Obj().Name()
		}
	}
	return it, true
}

func (s *server) prepareCallHierarchy(path string, pos lspPos) (any, error) {
	c, fn, err := s.funcAt(path, pos)
	if err != nil || fn == nil {
		return nil, err
	}
	it, ok := s.funcItem(c, fn, map[string]*parsedFile{})
	if !ok {
		return nil, nil
	}
	return []callItem{it}, nil
}

// incomingCalls returns the functions that refer to the item's function,
// from the references index, each with the ranges of its references.
func (s *server) incomingCalls(it callItem) (any, error) {
	path := realPath(uriPath(it.URI))
	res, err := s.references(path, it.SelectionRange.Start, false)
	locs, _ := res.([]location)
	if err != nil && len(locs) == 0 {
		return nil, err
	}
	out := []incomingCall{}
	byDecl := map[*ast.FuncDecl]int{}
	files := map[string]*ast.File{}
	fset := token.NewFileSet()
	for _, l := range locs {
		file := realPath(uriPath(l.URI))
		text, ok := s.source(file)
		if !ok {
			continue
		}
		af, seen := files[file]
		if !seen {
			af, _ = parser.ParseFile(fset, file, text, parser.SkipObjectResolution)
			files[file] = af
		}
		if af == nil {
			continue
		}
		tf := fset.File(af.Pos())
		off := offsetOf(text, l.Range.Start.Line, byteCol(lineAt(text, l.Range.Start.Line), l.Range.Start.Character))
		if off > tf.Size() {
			continue
		}
		p := tf.Pos(off)
		var fd *ast.FuncDecl
		for _, d := range af.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Pos() <= p && p < f.End() {
				fd = f
				break
			}
		}
		if fd == nil {
			continue // a package-level declaration
		}
		if i, ok := byDecl[fd]; ok {
			out[i].FromRanges = append(out[i].FromRanges, l.Range)
			continue
		}
		pos := func(q token.Pos) lspPos {
			pp := tf.PositionFor(q, false)
			return lspPos{pp.Line - 1, utf16Col(lineAt(text, pp.Line-1), pp.Column-1)}
		}
		from := callItem{Name: fd.Name.Name, Kind: skFunction, Detail: af.Name.Name, URI: l.URI,
			Range: lspRange{pos(fd.Pos()), pos(fd.End())}, SelectionRange: lspRange{pos(fd.Name.Pos()), pos(fd.Name.End())}}
		if fd.Recv != nil && len(fd.Recv.List) > 0 {
			from.Kind = skMethod
			from.Detail += "." + recvString(fd.Recv.List[0].Type)
		}
		byDecl[fd] = len(out)
		out = append(out, incomingCall{From: from, FromRanges: []lspRange{l.Range}})
	}
	return out, nil
}

// outgoingCalls returns the functions and methods that the body of the
// item's function calls, from the type check of its file.
func (s *server) outgoingCalls(it callItem) (any, error) {
	path := realPath(uriPath(it.URI))
	c, fn, err := s.funcAt(path, it.SelectionRange.Start)
	if err != nil || fn == nil {
		return nil, err
	}
	af, text := c.files[path], c.text[path]
	if af == nil || text == nil {
		return nil, nil
	}
	var body *ast.BlockStmt
	for _, d := range af.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Pos() == fn.Pos() {
			body = fd.Body
		}
	}
	out := []outgoingCall{}
	if body == nil {
		return out, nil
	}
	tf := c.fset.File(af.Pos())
	byFunc := map[*types.Func]int{}
	var order []*types.Func
	ranges := map[*types.Func][]lspRange{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var id *ast.Ident
		switch f := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			id = f
		case *ast.SelectorExpr:
			id = f.Sel
		case *ast.IndexExpr:
			if x, ok := f.X.(*ast.Ident); ok {
				id = x
			} else if se, ok := f.X.(*ast.SelectorExpr); ok {
				id = se.Sel
			}
		}
		if id == nil {
			return true
		}
		callee, ok := c.info.Uses[id].(*types.Func)
		if !ok {
			return true
		}
		callee = callee.Origin()
		if _, seen := byFunc[callee]; !seen {
			byFunc[callee] = len(order)
			order = append(order, callee)
		}
		pp := tf.PositionFor(id.Pos(), false)
		ranges[callee] = append(ranges[callee], rangeOf(text, pp.Line-1, pp.Column-1, pp.Line-1, pp.Column-1+len(id.Name)))
		return true
	})
	files := map[string]*parsedFile{}
	for _, callee := range order {
		to, ok := s.funcItem(c, callee, files)
		if !ok {
			continue
		}
		out = append(out, outgoingCall{To: to, FromRanges: slices.Clip(ranges[callee])})
	}
	return out, nil
}
