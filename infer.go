// The expected type of the place being completed, and whether a candidate
// fits it, as gopls infers them (expectedCandidate and matchingCandidate in
// golang.org/x/tools/gopls/internal/golang/completion, BSD-3-Clause,
// Copyright The Go Authors). A candidate that fits ranks highScore times
// higher.

package goplz

import (
	"go/ast"
	"go/token"
	"go/types"
)

type typeMod int

const (
	modDeref typeMod = iota
	modRef
	modChanRead
	modInvoke
	modIndex
	modSlice
)

type objKind int

const (
	kindArray objKind = 1 << iota
	kindSlice
	kindChan
	kindMap
	kindString
	kindInt
	kindBool
	kindPtr
	kindInterface
	kindFloat
	kindComplex
	kindFunc
)

// inference is what the place of the cursor expects.
type inference struct {
	objType           types.Type
	variadic          bool // objType is the element of a variadic parameter
	convertibleTo     types.Type
	assignees         []types.Type
	variadicAssignees bool
	modifiers         []typeMod
	objKind           objKind
	penalized         []penalized
	objChain          []types.Object // x and its selections in x.sel: "a.b" in a.b.c
}

// penalized is a candidate that the place makes less likely: a case already
// in the switch, or the slice that append appends to.
type penalized struct {
	chain   []types.Object
	penalty float64
}

// inferExpected is gopls's expectedCandidate, without type parameters and
// built-in calls. nodes[0] is the identifier at p.
func inferExpected(c *checked, nodes []ast.Node, p token.Pos) inference {
	return inferAt(c, nodes, p, 0)
}

// inferAt is inferExpected for the place of nodes[start]: a call to a
// built-in or generic function asks for the inference of its parent.
func inferAt(c *checked, nodes []ast.Node, p token.Pos, start int) (inf inference) {
	inf.objType = compositeLitType(c, nodes[start:], p)
Nodes:
	for i := start; i < len(nodes); i++ {
		switch node := nodes[i].(type) {
		case *ast.BinaryExpr:
			e := node.X
			if p < node.OpPos {
				e = node.Y
			}
			if t := typeOf(c, e); t != nil {
				if node.Op != token.LAND && node.Op != token.LOR {
					inf.objType = t
				}
				break Nodes
			}
		case *ast.AssignStmt:
			if p > node.TokPos {
				j := exprAtPos(p, node.Rhs)
				if j >= len(node.Lhs) {
					j = len(node.Lhs) - 1
				}
				inf.objType = lhsType(c, node.Lhs[j])
				if len(node.Rhs) <= 1 {
					for _, l := range node.Lhs {
						inf.assignees = append(inf.assignees, lhsType(c, l))
					}
				} else {
					inf.assignees = append(inf.assignees, lhsType(c, node.Lhs[j]))
				}
			}
			return inf
		case *ast.ValueSpec:
			if node.Type != nil && p > node.Type.End() {
				inf.objType = typeOf(c, node.Type)
			}
			return inf
		case *ast.ReturnStmt:
			if sig := enclosingSig(c, nodes[i:]); sig != nil {
				if j := exprAtPos(p, node.Results); j < sig.Results().Len() {
					inf.objType = sig.Results().At(j).Type()
				}
			}
			return inf
		case *ast.SendStmt:
			if node.Value.Pos() <= p && p <= node.Value.End() {
				if ch, ok := typeOf(c, node.Chan).(*types.Chan); ok {
					inf.objType = ch.Elem()
				}
			}
			return inf
		case *ast.CallExpr:
			if node.Lparen < p && p <= node.Rparen {
				if tv, ok := c.info.Types[node.Fun]; ok && tv.IsType() {
					inf.convertibleTo = tv.Type
					break Nodes
				}
				if id, ok := node.Fun.(*ast.Ident); ok {
					if o := c.info.ObjectOf(id); o != nil && o.Parent() == types.Universe {
						return builtinArgType(c, o.Name(), node, inferAt(c, nodes, p, i+1), p)
					}
				}
				if sig := callSig(c, node, nodes, i, p); sig != nil {
					if !sig.Variadic() && exprAtPos(p, node.Args) >= sig.Params().Len() {
						return inf
					}
					inf = callParamType(inf, node, sig, p)
				}
				return inf
			}
		case *ast.CaseClause:
			for _, n := range nodes[i+1:] {
				sw, ok := n.(*ast.SwitchStmt)
				if !ok {
					continue
				}
				if sw.Tag == nil {
					break
				}
				if t := typeOf(c, sw.Tag); t != nil {
					inf.objType = t
					for _, cc := range sw.Body.List {
						for _, ce := range cc.(*ast.CaseClause).List {
							if ce.Pos() < p && p <= ce.End() {
								continue
							}
							if objs := objChain(c.info, ce); len(objs) > 0 {
								inf.penalized = append(inf.penalized, penalized{objs, 0.1})
							}
						}
					}
				}
				break
			}
			return inf
		case *ast.SliceExpr:
			if node.Lbrack < p && p <= node.Rbrack {
				inf.objType = types.Typ[types.UntypedInt]
			}
			return inf
		case *ast.IndexExpr:
			if node.Lbrack < p && p <= node.Rbrack {
				if xt := typeOf(c, node.X); xt != nil {
					switch t := xt.Underlying().(type) {
					case *types.Map:
						inf.objType = t.Key()
					case *types.Slice, *types.Array:
						inf.objType = types.Typ[types.UntypedInt]
					}
				}
			}
			return inf
		case *ast.RangeStmt:
			if node.X != nil && node.X.Pos() <= p && p <= node.X.End() {
				inf.objKind |= kindSlice | kindArray | kindMap | kindString
				if node.Value == nil && node.Key != nil {
					inf.objKind |= kindChan
				}
			}
			return inf
		case *ast.StarExpr:
			inf.modifiers = append(inf.modifiers, modDeref)
		case *ast.UnaryExpr:
			switch node.Op {
			case token.AND:
				inf.modifiers = append(inf.modifiers, modRef)
			case token.ARROW:
				inf.modifiers = append(inf.modifiers, modChanRead)
			}
		case *ast.DeferStmt, *ast.GoStmt:
			inf.objKind |= kindFunc
			return inf
		default:
			if breaksInference(node, p) {
				return inf
			}
		}
	}
	return inf
}

// lhsType is the type of the left side l of an assignment. The type check
// records none when the right side does not resolve yet, as while typing.
func lhsType(c *checked, l ast.Expr) types.Type {
	if id, ok := l.(*ast.Ident); ok {
		if id.Name == "_" {
			return nil
		}
		if o := c.info.ObjectOf(id); o != nil {
			return validType(o.Type())
		}
	}
	return typeOf(c, l)
}

func callParamType(inf inference, node *ast.CallExpr, sig *types.Signature, p token.Pos) inference {
	n := sig.Params().Len()
	if n == 0 {
		return inf
	}
	j := exprAtPos(p, node.Args)
	if len(node.Args) <= 1 && j == 0 {
		for v := range sig.Params().Variables() {
			inf.assignees = append(inf.assignees, v.Type())
		}
		inf.variadicAssignees = sig.Variadic()
	}
	if j >= n {
		inf.objType = sig.Params().At(n - 1).Type()
	} else {
		inf.objType = sig.Params().At(j).Type()
	}
	if sig.Variadic() && j >= n-1 && !node.Ellipsis.IsValid() {
		inf.objType = deslice(inf.objType)
		inf.variadic = j == n-1 && len(node.Args) <= n
	}
	if tp, ok := inf.objType.(*types.TypeParam); ok {
		inf.objType = tp.Constraint()
	}
	return inf
}

// builtinArgType is gopls's builtinArgType: the expected type of an
// argument of a built-in call, from its parent's inference.
func builtinArgType(c *checked, name string, call *ast.CallExpr, parent inference, p token.Pos) inference {
	j := exprAtPos(p, call.Args)
	inf := inference{modifiers: parent.modifiers}
	switch name {
	case "append":
		if j <= 0 {
			inf.objType = parent.objType
			if parent.variadic && inf.objType != nil {
				inf.objType = types.NewSlice(inf.objType)
			}
			break
		}
		if len(call.Args) > 0 {
			inf.objType = typeOf(c, call.Args[0])
		}
		if inf.objType == nil {
			inf.objType = parent.objType
		}
		if inf.objType == nil {
			break
		}
		if !call.Ellipsis.IsValid() {
			inf.objType = deslice(inf.objType)
			inf.variadic = j == 1 && len(call.Args) <= 2
		}
		if chain := objChain(c.info, call.Args[0]); len(chain) > 0 {
			inf.penalized = append(inf.penalized, penalized{chain, 0.9})
		}
	case "delete":
		if j > 0 && len(call.Args) > 0 {
			if mt, ok := typeOf(c, call.Args[0]).(*types.Map); ok {
				inf.objType = mt.Key()
			} else if t := typeOf(c, call.Args[0]); t != nil {
				if mt, ok := t.Underlying().(*types.Map); ok {
					inf.objType = mt.Key()
				}
			}
		}
	case "copy":
		var t1, t2 types.Type
		if len(call.Args) > 0 {
			t1 = typeOf(c, call.Args[0])
			if len(call.Args) > 1 {
				t2 = typeOf(c, call.Args[1])
			}
		}
		if j == 1 && t1 != nil {
			inf.objType = t1
		} else if j == 0 && t2 != nil {
			inf.objType = t2
		}
	case "new":
		if parent.objType != nil {
			if pt, ok := parent.objType.Underlying().(*types.Pointer); ok {
				inf.objType = pt.Elem()
			}
		}
	case "make":
		if j == 0 {
			inf.objType = parent.objType
		} else {
			inf.objType = types.Typ[types.UntypedInt]
		}
	}
	return inf
}

// callSig is the signature of the function that call calls. For a generic
// function whose results use its type parameters, the type arguments come
// from the call's explicit ones and from the type the parent place expects
// of the result, as gopls's reverse inference finds them; the parameters of
// type parameters left open stand for their constraints.
func callSig(c *checked, call *ast.CallExpr, nodes []ast.Node, i int, p token.Pos) *types.Signature {
	fun := call.Fun
	var targs []ast.Expr
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun, targs = f.X, []ast.Expr{f.Index}
	case *ast.IndexListExpr:
		fun, targs = f.X, f.Indices
	}
	sig, ok := typeOf(c, fun).(*types.Signature)
	if !ok {
		if s, ok := typeOf(c, call.Fun).(*types.Signature); ok {
			return s
		}
		return nil
	}
	tps := sig.TypeParams()
	if tps.Len() == 0 {
		return sig
	}
	binds := map[*types.TypeParam]types.Type{}
	for k, e := range targs {
		if k < tps.Len() {
			if t := typeOf(c, e); t != nil {
				binds[tps.At(k)] = t
			}
		}
	}
	if sig.Results().Len() == 1 && hasTypeParam(sig.Results().At(0).Type()) {
		if exp := inferAt(c, nodes, p, i+1).objType; exp != nil {
			unify(sig.Results().At(0).Type(), exp, binds)
		}
	}
	all := make([]types.Type, tps.Len())
	full := true
	for k := range tps.Len() {
		if all[k] = binds[tps.At(k)]; all[k] == nil {
			full = false
		}
	}
	if full {
		if inst, err := types.Instantiate(nil, sig, all, false); err == nil {
			if s, ok := inst.(*types.Signature); ok {
				return s
			}
		}
	}
	// Open type parameters: substitute the bound ones where a parameter is
	// a type parameter itself; callParamType takes the constraint of the rest.
	var ps []*types.Var
	for v := range sig.Params().Variables() {
		t := v.Type()
		if tp, ok := t.(*types.TypeParam); ok && binds[tp] != nil {
			t = binds[tp]
		}
		ps = append(ps, types.NewVar(v.Pos(), v.Pkg(), v.Name(), t))
	}
	return types.NewSignatureType(nil, nil, nil, types.NewTuple(ps...), sig.Results(), sig.Variadic())
}

func hasTypeParam(t types.Type) bool {
	switch t := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Pointer:
		return hasTypeParam(t.Elem())
	case *types.Slice:
		return hasTypeParam(t.Elem())
	case *types.Array:
		return hasTypeParam(t.Elem())
	case *types.Chan:
		return hasTypeParam(t.Elem())
	case *types.Map:
		return hasTypeParam(t.Key()) || hasTypeParam(t.Elem())
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			if hasTypeParam(a) {
				return true
			}
		}
	}
	return false
}

// unify binds the type parameters of the generic type g to the parts of
// the concrete type t at the same place.
func unify(g, t types.Type, binds map[*types.TypeParam]types.Type) {
	switch g := g.(type) {
	case *types.TypeParam:
		if binds[g] == nil {
			binds[g] = t
		}
	case *types.Pointer:
		if u, ok := t.Underlying().(*types.Pointer); ok {
			unify(g.Elem(), u.Elem(), binds)
		}
	case *types.Slice:
		if u, ok := t.Underlying().(*types.Slice); ok {
			unify(g.Elem(), u.Elem(), binds)
		}
	case *types.Array:
		if u, ok := t.Underlying().(*types.Array); ok {
			unify(g.Elem(), u.Elem(), binds)
		}
	case *types.Chan:
		if u, ok := t.Underlying().(*types.Chan); ok {
			unify(g.Elem(), u.Elem(), binds)
		}
	case *types.Map:
		if u, ok := t.Underlying().(*types.Map); ok {
			unify(g.Key(), u.Key(), binds)
			unify(g.Elem(), u.Elem(), binds)
		}
	case *types.Named:
		if n, ok := t.(*types.Named); ok && n.Origin() == g.Origin() && n.TypeArgs().Len() == g.TypeArgs().Len() {
			for k := range g.TypeArgs().Len() {
				unify(g.TypeArgs().At(k), n.TypeArgs().At(k), binds)
			}
		}
	}
}

// compositeLitType is the type a composite literal around p expects at p:
// the element, the map value or key, or the type of the field being set.
func compositeLitType(c *checked, nodes []ast.Node, p token.Pos) types.Type {
	for _, n := range nodes {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || !(cl.Lbrace < p && p <= cl.Rbrace) {
			continue
		}
		t := typeOf(c, cl)
		if t == nil && cl.Type != nil {
			t = typeOf(c, cl.Type)
		}
		if t == nil {
			return nil
		}
		if pt, ok := t.Underlying().(*types.Pointer); ok {
			t = pt.Elem()
		}
		var kv *ast.KeyValueExpr
		hasKeys := false
		for _, el := range cl.Elts {
			in := el.Pos() <= p && p <= el.End()
			if e, ok := el.(*ast.KeyValueExpr); ok {
				hasKeys = true
				if in {
					kv = e
					break
				}
			}
		}
		inKey := false
		if kv != nil {
			inKey = p <= kv.Colon
		} else if hasKeys {
			inKey = true
		}
		switch u := t.Underlying().(type) {
		case *types.Slice:
			if inKey {
				return types.Typ[types.UntypedInt]
			}
			return u.Elem()
		case *types.Array:
			if inKey {
				return types.Typ[types.UntypedInt]
			}
			return u.Elem()
		case *types.Map:
			if inKey || kv == nil {
				return u.Key()
			}
			return u.Elem()
		case *types.Struct:
			if inKey {
				return nil
			}
			if kv != nil {
				if key, ok := kv.Key.(*ast.Ident); ok {
					for f := range u.Fields() {
						if f.Name() == key.Name {
							return f.Type()
						}
					}
				}
				return nil
			}
			if j := exprAtPos(p, cl.Elts); j < u.NumFields() {
				return u.Field(j).Type()
			}
		}
		return nil
	}
	return nil
}

func breaksInference(n ast.Node, p token.Pos) bool {
	switch n := n.(type) {
	case *ast.CompositeLit:
		return n.Type == nil || !(n.Type.Pos() <= p && p <= n.Type.End())
	case *ast.CallExpr:
		return !(n.Fun.Pos() <= p && p <= n.Fun.End())
	case *ast.FuncLit, *ast.IndexExpr, *ast.SliceExpr:
		return true
	}
	return false
}

func exprAtPos(p token.Pos, args []ast.Expr) int {
	for i, e := range args {
		if e.Pos() <= p && p <= e.End() {
			return i
		}
	}
	return len(args)
}

func deslice(t types.Type) types.Type {
	if s, ok := t.Underlying().(*types.Slice); ok {
		return s.Elem()
	}
	return nil
}

// objChain is the objects of x.y.z, for a case already in a switch.
func objChain(info *types.Info, e ast.Expr) []types.Object {
	var objs []types.Object
	for e != nil {
		switch n := e.(type) {
		case *ast.Ident:
			o := info.ObjectOf(n)
			if o == nil {
				return nil
			}
			objs = append(objs, o)
			e = nil
		case *ast.SelectorExpr:
			o := info.ObjectOf(n.Sel)
			if o == nil {
				return nil
			}
			objs = append(objs, o)
			e = n.X
		default:
			return nil
		}
	}
	for i, j := 0, len(objs)-1; i < j; i, j = i+1, j-1 {
		objs[i], objs[j] = objs[j], objs[i]
	}
	return objs
}

// matches is gopls's matchingCandidate for a candidate that is not a type
// name: whether cand fits the inference. It may lower cand.score, and
// invoked reports a call of cand (a method call ranks 0.9 lower).
func (inf *inference) matches(cand *lexCand, wantType bool) (ok, invoked bool) {
	obj := cand.obj
	if isTypeNameObj(obj) || wantType || obj.Type() == nil {
		return false, false
	}
	if inf.candTypeMatches(cand) {
		_, isFunc := obj.(*types.Func)
		return true, cand.hasMod(modInvoke) || (isFunc && inf.objKind == kindFunc)
	}
	if sig, ok := obj.Type().Underlying().(*types.Signature); ok {
		if inf.assigneesMatch(cand, sig) {
			return true, true
		}
	}
	_, isFunc := obj.(*types.Func)
	return false, isFunc
}

func (inf *inference) candTypeMatches(cand *lexCand) bool {
	var exp []types.Type
	if inf.objType != nil {
		exp = append(exp, inf.objType)
		if inf.variadic {
			exp = append(exp, types.NewSlice(inf.objType))
		}
	}
	match := func(t types.Type, addressable bool) bool {
		t = inf.applyModifiers(t, addressable)
		if t == nil {
			return false
		}
		if inf.convertibleTo != nil && convertibleTo(t, inf.convertibleTo) {
			return true
		}
		for _, e := range exp {
			if isEmptyInterface(e) {
				continue
			}
			if !typeMatches(e, t) {
				if considerConversion(t, e, cand.path) {
					cand.converted = true
					cand.score *= 0.5
					return true
				}
				continue
			}
			if isUntyped(t) && !types.Identical(t, e) && cand.obj.Parent() != types.Universe {
				if len(cand.path) > 0 && isPkgNameObj(cand.path[0]) {
					cand.score *= 0.5
				} else {
					cand.score *= 0.75
				}
			}
			return true
		}
		if inf.objType == nil || isEmptyInterface(inf.objType) {
			if len(inf.modifiers) > 0 {
				return true
			}
			if inf.objKind > 0 && inf.objKind&candKind(t) > 0 {
				return true
			}
		}
		return false
	}
	// gopls's anyCandType: the type of cand and the types derived from it,
	// as a call, an index, a dereference or an address, three steps deep.
	var search func(t types.Type, addressable bool, mods []typeMod) bool
	search = func(t types.Type, addressable bool, mods []typeMod) bool {
		if match(t, addressable) {
			cand.mods = append(append([]typeMod(nil), mods...), cand.mods...)
			return true
		}
		if len(mods) == 3 {
			return false
		}
		return derivable(t, addressable, func(t types.Type, addressable bool, m typeMod) bool {
			return search(t, addressable, append(mods, m))
		})
	}
	return search(cand.obj.Type(), cand.addressable, make([]typeMod, 0, 3))
}

func (c *lexCand) hasMod(m typeMod) bool {
	for _, x := range c.mods {
		if x == m {
			return true
		}
	}
	return false
}

func derivable(t types.Type, addressable bool, f func(types.Type, bool, typeMod) bool) bool {
	switch u := t.Underlying().(type) {
	case *types.Signature:
		if u.Results().Len() == 1 && f(u.Results().At(0).Type(), false, modInvoke) {
			return true
		}
	case *types.Array:
		if f(u.Elem(), true, modIndex) || f(types.NewSlice(u.Elem()), false, modSlice) {
			return true
		}
	case *types.Pointer:
		if f(u.Elem(), false, modDeref) {
			return true
		}
	case *types.Slice:
		if f(u.Elem(), true, modIndex) {
			return true
		}
	case *types.Map:
		if f(u.Elem(), false, modIndex) {
			return true
		}
	case *types.Chan:
		if f(u.Elem(), false, modChanRead) {
			return true
		}
	}
	return addressable && f(types.NewPointer(t), false, modRef)
}

func (inf *inference) applyModifiers(t types.Type, addressable bool) types.Type {
	for _, m := range inf.modifiers {
		switch m {
		case modDeref:
			p, ok := t.Underlying().(*types.Pointer)
			if !ok {
				return nil
			}
			t = p.Elem()
		case modRef:
			if !addressable {
				return nil
			}
			t = types.NewPointer(t)
		case modChanRead:
			ch, ok := t.(*types.Chan)
			if !ok {
				return nil
			}
			t = ch.Elem()
		}
	}
	return t
}

func (inf *inference) assigneesMatch(cand *lexCand, sig *types.Signature) bool {
	if len(inf.assignees) == 0 || sig.Results().Len() == 1 {
		return false
	}
	if inf.variadicAssignees && len(inf.assignees) == 1 && isEmptyInterface(deslice(inf.assignees[0])) {
		return false
	}
	var could bool
	if inf.variadicAssignees {
		could = sig.Results().Len() >= len(inf.assignees)-1
	} else {
		could = sig.Results().Len() == len(inf.assignees)
	}
	if !could {
		cand.score /= 2
		return false
	}
	all := false
	for i := range sig.Results().Len() {
		var a types.Type
		if inf.variadicAssignees && i >= len(inf.assignees)-1 {
			a = inf.assignees[len(inf.assignees)-1]
			if e := deslice(a); e != nil {
				a = e
			}
		} else {
			a = inf.assignees[i]
		}
		if a == nil || a == types.Typ[types.Invalid] {
			continue
		}
		if all = typeMatches(a, sig.Results().At(i).Type()); !all {
			break
		}
	}
	return all
}

// penalty lowers a candidate that the place makes less likely: 0.1 for a
// case already in the switch, 0.9 for the slice that append appends to.
func (inf *inference) penalty(cand *lexCand) float64 {
	full := append(append(inf.objChain[:len(inf.objChain):len(inf.objChain)], cand.path...), cand.obj)
	for _, pz := range inf.penalized {
		chain := pz.chain
		if len(chain) != len(full) {
			continue
		}
		same := true
		for i, o := range full {
			if chain[i] != o {
				same = false
				break
			}
		}
		if same {
			return pz.penalty
		}
	}
	return 0
}

func typeMatches(exp, cand types.Type) bool {
	if cb, ok := cand.Underlying().(*types.Basic); ok {
		if eb, ok := exp.Underlying().(*types.Basic); ok {
			a, b := cb.Info(), eb.Info()
			if a&types.IsUntyped == 0 || (b&types.IsInteger > 0 && b&types.IsUntyped > 0) {
				a, b = b, a
			}
			if a&types.IsUntyped > 0 {
				switch {
				case a&types.IsInteger > 0 && b&types.IsFloat > 0:
					return true
				case a&types.IsConstType == b&types.IsConstType:
					return true
				}
			}
		}
	}
	return types.AssignableTo(cand, exp)
}

func considerConversion(from, to types.Type, path []types.Object) bool {
	if len(path) > 0 && isPkgNameObj(path[0]) {
		return false
	}
	if _, ok := from.(*types.TypeParam); ok {
		return false
	}
	if !convertibleTo(from, to) {
		return false
	}
	return !(isBasicInfo(from, types.IsInteger) && isBasicInfo(to, types.IsString))
}

func convertibleTo(from, to types.Type) bool {
	if fb, ok := from.Underlying().(*types.Basic); ok {
		if tb, ok := to.Underlying().(*types.Basic); ok {
			if fb.Info()&types.IsUntyped > 0 {
				return fb.Info()&types.IsConstType == tb.Info()&types.IsConstType
			}
		}
	}
	return types.ConvertibleTo(from, to)
}

func isBasicInfo(t types.Type, k types.BasicInfo) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&k > 0
}

func isUntyped(t types.Type) bool { return isBasicInfo(t, types.IsUntyped) }

func isEmptyInterface(t types.Type) bool {
	if t == nil {
		return false
	}
	i, ok := t.Underlying().(*types.Interface)
	return ok && i.Empty()
}

func candKind(t types.Type) objKind {
	switch u := t.Underlying().(type) {
	case *types.Array:
		return kindArray
	case *types.Slice:
		return kindSlice
	case *types.Chan:
		return kindChan
	case *types.Map:
		return kindMap
	case *types.Pointer:
		if _, ok := u.Elem().Underlying().(*types.Array); ok {
			return kindPtr | kindArray
		}
		return kindPtr
	case *types.Interface:
		return kindInterface
	case *types.Signature:
		return kindFunc
	case *types.Basic:
		switch info := u.Info(); {
		case info&types.IsString > 0:
			return kindString
		case info&types.IsInteger > 0:
			return kindInt
		case info&types.IsFloat > 0:
			return kindFloat
		case info&types.IsComplex > 0:
			return kindComplex
		case info&types.IsBoolean > 0:
			return kindBool
		}
	}
	return 0
}
