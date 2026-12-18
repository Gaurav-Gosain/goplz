package goplz

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"go/types"
)

// The semantic token legend. The indexes of semTypes and the bits of
// semMods are what the data array encodes.
var (
	semTypes = []string{"namespace", "type", "typeParameter", "parameter", "variable", "property", "function", "method", "keyword", "comment", "string", "number", "label"}
	semMods  = []string{"declaration", "readonly", "defaultLibrary"}
)

const (
	stNamespace = iota
	stType
	stTypeParameter
	stParameter
	stVariable
	stProperty
	stFunction
	stMethod
	stKeyword
	stComment
	stString
	stNumber
	stLabel
)

const (
	smDeclaration = 1 << iota
	smReadonly
	smDefaultLibrary
)

// semanticTokens returns the tokens of the lines first to last (last < 0:
// the whole file), encoded as the protocol's relative integers. Names are
// classified by the type check of the open file; keywords, comments,
// strings and numbers come from the scanner.
func (s *server) semanticTokens(path string, first, last int) (any, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, err
	}
	af, text := c.files[path], c.text[path]
	data := []uint32{}
	if af == nil || text == nil {
		return map[string]any{"data": data}, nil
	}
	tf := c.fset.File(af.Pos())
	idents := map[int]*ast.Ident{}
	params := map[types.Object]bool{}
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			idents[tf.Offset(n.Pos())] = n
		case *ast.FuncType:
			for _, l := range []*ast.FieldList{n.Params, n.Results} {
				if l == nil {
					continue
				}
				for _, f := range l.List {
					for _, id := range f.Names {
						if o := c.info.Defs[id]; o != nil {
							params[o] = true
						}
					}
				}
			}
		case *ast.FuncDecl:
			if n.Recv != nil {
				for _, f := range n.Recv.List {
					for _, id := range f.Names {
						if o := c.info.Defs[id]; o != nil {
							params[o] = true
						}
					}
				}
			}
		}
		return true
	})
	pkgClause := tf.Offset(af.Name.Pos())
	var prevLine, prevCol int
	emit := func(line, col, n, typ, mods int) {
		if line < first || last >= 0 && line > last || n <= 0 {
			return
		}
		ls := lineAt(text, line)
		ucol, ulen := utf16Col(ls, col), utf16Col(ls, col+n)-utf16Col(ls, col)
		dl, dc := line-prevLine, ucol
		if dl == 0 {
			dc = ucol - prevCol
		}
		data = append(data, uint32(dl), uint32(dc), uint32(ulen), uint32(typ), uint32(mods))
		prevLine, prevCol = line, ucol
	}
	// emitSpan emits a token that may cross lines, one token per line.
	emitSpan := func(off, n, typ int) {
		line := tf.PositionFor(tf.Pos(off), false).Line - 1
		col := off - tf.Offset(tf.LineStart(line+1))
		for n > 0 {
			ls := lineAt(text, line)
			k := min(n, len(ls)-col)
			emit(line, col, k, typ, 0)
			n -= k + 1 // and the newline
			line, col = line+1, 0
		}
	}
	var sc scanner.Scanner
	sfset := token.NewFileSet()
	sf := sfset.AddFile(path, -1, len(text))
	sc.Init(sf, text, func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		off := sf.Offset(pos)
		line := sf.PositionFor(pos, false).Line - 1
		if last >= 0 && line > last {
			break
		}
		col := off - sf.Offset(sf.LineStart(line+1))
		switch {
		case tok == token.COMMENT:
			emitSpan(off, len(lit), stComment)
		case tok == token.STRING || tok == token.CHAR:
			emitSpan(off, len(lit), stString)
		case tok == token.INT || tok == token.FLOAT || tok == token.IMAG:
			emit(line, col, len(lit), stNumber, 0)
		case tok.IsKeyword():
			emit(line, col, len(tok.String()), stKeyword, 0)
		case tok == token.IDENT:
			if off == pkgClause {
				emit(line, col, len(lit), stNamespace, 0)
				continue
			}
			id := idents[off]
			if id == nil {
				continue
			}
			obj, def := c.info.Defs[id], true
			if obj == nil {
				obj, def = c.info.Uses[id], false
			}
			if obj == nil {
				if o, ok := c.info.Implicits[id]; ok {
					obj = o
				}
			}
			typ, mods, ok := semClass(obj, params)
			if !ok {
				continue
			}
			if def {
				mods |= smDeclaration
			}
			emit(line, col, len(lit), typ, mods)
		}
	}
	return map[string]any{"data": data}, nil
}

// semClass classifies an object as a token type and modifiers.
func semClass(obj types.Object, params map[types.Object]bool) (int, int, bool) {
	universe := 0
	if obj != nil && obj.Pkg() == nil {
		universe = smDefaultLibrary
	}
	switch o := obj.(type) {
	case *types.PkgName:
		return stNamespace, 0, true
	case *types.TypeName:
		if _, ok := o.Type().(*types.TypeParam); ok {
			return stTypeParameter, 0, true
		}
		return stType, universe, true
	case *types.Var:
		switch {
		case o.IsField():
			return stProperty, 0, true
		case params[o]:
			return stParameter, 0, true
		}
		return stVariable, 0, true
	case *types.Const:
		return stVariable, smReadonly | universe, true
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return stMethod, 0, true
		}
		return stFunction, 0, true
	case *types.Builtin:
		return stFunction, smDefaultLibrary, true
	case *types.Label:
		return stLabel, 0, true
	case *types.Nil:
		return stVariable, smReadonly | smDefaultLibrary, true
	}
	return 0, 0, false
}
