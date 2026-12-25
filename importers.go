package goplz

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/types"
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

// exportedAPIHash hashes the exported API of a type-checked package: its
// exported objects, constant values, full value and pointer method sets,
// and all fields, tags, embedded types, and underlying types reachable from
// them. It returns "" when pkg is nil or contains any invalid type.
func exportedAPIHash(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	h := sha256.New()
	w := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	pkgPath := func(p *types.Package) string {
		if p == nil {
			return ""
		}
		return p.Path()
	}
	invalid := false
	seen := map[*types.Named]int{}
	var writeType func(t types.Type)
	writeTypeParams := func(tps *types.TypeParamList) {
		if tps == nil || tps.Len() == 0 {
			return
		}
		w("TP[")
		for i := range tps.Len() {
			tp := tps.At(i)
			w(strconv.Itoa(tp.Index()))
			writeType(tp.Constraint())
		}
		w("]")
	}
	writeTypeArgs := func(tas *types.TypeList) {
		if tas == nil || tas.Len() == 0 {
			return
		}
		w("TA[")
		for i := range tas.Len() {
			writeType(tas.At(i))
		}
		w("]")
	}
	writeTuple := func(tu *types.Tuple) {
		if tu == nil {
			w("()")
			return
		}
		w("(")
		for i := range tu.Len() {
			writeType(tu.At(i).Type())
		}
		w(")")
	}
	writeMethodSet := func(ms *types.MethodSet) {
		w("MS[")
		for i := range ms.Len() {
			sel := ms.At(i)
			obj := sel.Obj()
			w(obj.Name())
			if !obj.Exported() {
				w(pkgPath(obj.Pkg()))
			}
			if sel.Indirect() {
				w("*")
			}
			for _, idx := range sel.Index() {
				w(strconv.Itoa(idx))
			}
			writeType(sel.Type())
		}
		w("]")
	}
	writeType = func(t types.Type) {
		if t == nil {
			invalid = true
			return
		}
		switch t := t.(type) {
		case *types.Basic:
			if t.Kind() == types.Invalid {
				invalid = true
				return
			}
			w("B:" + t.Name())
		case *types.Alias:
			obj := t.Obj()
			w("A:" + pkgPath(obj.Pkg()) + "." + obj.Name())
			writeTypeParams(t.TypeParams())
			writeTypeArgs(t.TypeArgs())
			writeType(t.Rhs())
		case *types.Named:
			obj := t.Obj()
			if obj.Pkg() != pkg {
				w("E:" + pkgPath(obj.Pkg()) + "." + obj.Name())
				writeTypeArgs(t.TypeArgs())
				return
			}
			orig := t.Origin()
			if id, ok := seen[orig]; ok {
				w("R:" + strconv.Itoa(id))
				writeTypeArgs(t.TypeArgs())
				return
			}
			id := len(seen)
			seen[orig] = id
			w("N:" + strconv.Itoa(id) + ":" + obj.Name())
			writeTypeParams(orig.TypeParams())
			writeTypeArgs(t.TypeArgs())
			writeType(orig.Underlying())
			var ms []*types.Func
			for i := range orig.NumMethods() {
				ms = append(ms, orig.Method(i))
			}
			slices.SortFunc(ms, func(a, b *types.Func) int { return strings.Compare(a.Name(), b.Name()) })
			w("DM[")
			for _, m := range ms {
				w(m.Name())
				if sig, ok := m.Type().(*types.Signature); ok && sig.Recv() != nil {
					if _, ptr := sig.Recv().Type().(*types.Pointer); ptr {
						w("*")
					}
				}
				writeType(m.Type())
			}
			w("]")
			writeMethodSet(types.NewMethodSet(orig))
			writeMethodSet(types.NewMethodSet(types.NewPointer(orig)))
		case *types.Struct:
			w("S{")
			for i := range t.NumFields() {
				f := t.Field(i)
				w(f.Name())
				if f.Embedded() {
					w("emb")
				}
				if !f.Exported() {
					w(pkgPath(f.Pkg()))
				}
				w("tag:" + t.Tag(i))
				writeType(f.Type())
			}
			w("}")
		case *types.Interface:
			w("I{")
			if t.IsComparable() {
				w("cmp")
			}
			for i := range t.NumMethods() {
				m := t.Method(i)
				w(m.Name())
				if !m.Exported() {
					w(pkgPath(m.Pkg()))
				}
				writeType(m.Type())
			}
			for i := range t.NumEmbeddeds() {
				writeType(t.EmbeddedType(i))
			}
			w("}")
		case *types.Union:
			w("U[")
			for i := range t.Len() {
				term := t.Term(i)
				if term.Tilde() {
					w("~")
				}
				writeType(term.Type())
			}
			w("]")
		case *types.Signature:
			w("Sig")
			if t.Variadic() {
				w("...")
			}
			writeTypeParams(t.TypeParams())
			writeTuple(t.Params())
			writeTuple(t.Results())
		case *types.Pointer:
			w("*")
			writeType(t.Elem())
		case *types.Slice:
			w("[]")
			writeType(t.Elem())
		case *types.Array:
			w("[" + strconv.FormatInt(t.Len(), 10) + "]")
			writeType(t.Elem())
		case *types.Map:
			w("map[")
			writeType(t.Key())
			w("]")
			writeType(t.Elem())
		case *types.Chan:
			w("chan:" + strconv.Itoa(int(t.Dir())))
			writeType(t.Elem())
		case *types.TypeParam:
			w("TP:" + strconv.Itoa(t.Index()))
		default:
			w(types.TypeString(t, pkgPath))
		}
	}

	w("pkg:" + pkg.Name())
	sc := pkg.Scope()
	for _, name := range sc.Names() {
		if !ast.IsExported(name) {
			continue
		}
		switch obj := sc.Lookup(name).(type) {
		case *types.Const:
			w("const:" + name)
			writeType(obj.Type())
			if v := obj.Val(); v != nil {
				w("val:" + v.ExactString())
			} else {
				invalid = true
			}
		case *types.Var:
			w("var:" + name)
			writeType(obj.Type())
		case *types.Func:
			w("func:" + name)
			writeType(obj.Type())
		case *types.TypeName:
			w("type:" + name)
			if obj.IsAlias() {
				w("alias")
			}
			writeType(obj.Type())
		}
	}
	if invalid {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
