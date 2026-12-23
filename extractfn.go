package goplz

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// This file ports the extract function and extract method refactorings of
// gopls 0.24 (internal/golang/extract.go). The lean type check keeps no
// expression types, so types come from types.CheckExpr on demand; the rest
// follows gopls step by step, so that names, signatures and edits are the
// same.

// extractFunctions returns the refactor.extract.function and
// refactor.extract.method actions for the statements the selection holds.
func (s *server) extractFunctions(uri, path string, rng lspRange, only []string) (out []codeAction) {
	wantFn, wantMethod := wants(only, "refactor.extract.function"), wants(only, "refactor.extract.method")
	if !wantFn && !wantMethod {
		return nil
	}
	r, ok := s.rewriteReqFor(uri, path, rng)
	if !ok {
		return nil
	}
	p, ok := selectStmts(&r)
	if !ok {
		return nil
	}
	defer func() {
		// A port of this size may meet code that gopls handles and this
		// does not: offer nothing then, as for code that it refuses.
		if recover() != nil {
			out = nil
		}
	}()
	if wantFn {
		if es, ok := extractFunctionMethod(&r, p, false); ok {
			out = append(out, r.action("Extract function", "refactor.extract.function", es))
		}
	}
	if wantMethod && p.fd.Recv != nil {
		if es, ok := extractFunctionMethod(&r, p, true); ok {
			out = append(out, r.action("Extract method", "refactor.extract.method", es))
		}
	}
	return out
}

// fnSel is a selection that extract function can take, as gopls's
// canExtractFunction finds it.
type fnSel struct {
	path                    []ast.Node // the file down to the node around the selection (a statement)
	first, last             ast.Node   // the first and the last node in the selection
	firstParent, lastParent ast.Node
	fd                      *ast.FuncDecl
}

// selectStmts is gopls's canExtractFunction: the node around the selection
// must be a statement in a function declaration. A selected block stands
// for its statements.
func selectStmts(r *rewriteReq) (*fnSel, bool) {
	if r.start == r.end {
		return nil, false
	}
	path := enclosingRange(r.af, r.start, r.end)
	if len(path) < 2 {
		return nil, false
	}
	enc := path[len(path)-1]
	p := &fnSel{path: path}
	stack := []ast.Node{path[len(path)-2]}
	ast.Inspect(enc, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if r.start <= n.Pos() && n.End() <= r.end {
			if p.first == nil {
				p.first, p.firstParent = n, stack[len(stack)-1]
			}
			if p.last == nil || n.End() > p.last.End() {
				p.last, p.lastParent = n, stack[len(stack)-1]
			}
		}
		stack = append(stack, n)
		return true
	})
	if p.first == nil {
		return nil, false
	}
	if _, ok := enc.(ast.Stmt); !ok {
		return nil, false
	}
	for _, n := range path {
		if d, ok := n.(*ast.FuncDecl); ok {
			p.fd = d
		}
	}
	if p.fd == nil {
		return nil, false
	}
	if b, ok := p.first.(*ast.BlockStmt); ok && p.first == p.last {
		if len(b.List) == 0 {
			return nil, false
		}
		p.first, p.last = b.List[0], b.List[len(b.List)-1]
		p.firstParent, p.lastParent = b, b
	}
	return p, true
}

// fnVar is gopls's variable: an object that the selection refers to.
type fnVar struct {
	obj                     types.Object
	free, assigned, defined bool
}

// retVar is gopls's returnVariable: a result that the extracted function
// adds for the return statements in the selection.
type retVar struct {
	name    *ast.Ident
	decl    *ast.Field
	zeroVal ast.Expr
}

// extractFunctionMethod is gopls's extractFunctionMethod: the edit that
// replaces the enclosing function declaration with itself, the selection
// replaced by a call, followed by the new function (or method).
func extractFunctionMethod(r *rewriteReq, p *fnSel, isMethod bool) ([]textEdit, bool) {
	info := r.c.info
	fileScope := info.Scopes[r.af]
	if fileScope == nil {
		return nil, false
	}
	qual := fileQualifier(r.c, r.af)
	errType := types.Universe.Lookup("error").Type()
	enc := p.path[len(p.path)-1]
	start, end := p.first.Pos(), p.last.End()
	outer := p.fd
	// A selection that ends with the label of a labeled statement takes
	// the label and its colon, not the statement.
	if ls, ok := p.lastParent.(*ast.LabeledStmt); ok && ls.Label == p.last {
		end = ls.Colon + 1
	}

	// The return statements of the selection: whether one of them is a
	// sibling of the first statement (it surely runs), and whether all of
	// them are "if err != nil { return ..., err }".
	allReturnsFinalErr, hasReturn, hasNonNestedReturn := true, false, false
	stack := []ast.Node{p.path[len(p.path)-2]}
	ast.Inspect(enc, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		descend := true
		switch n := n.(type) {
		case *ast.FuncLit:
			descend = !(start < n.Pos() && n.End() < end)
		case *ast.ReturnStmt:
			descend = false
			if n.Pos() < start || n.End() > end {
				break
			}
			hasReturn = true
			parent := stack[len(stack)-1]
			if parent == p.firstParent {
				hasNonNestedReturn = true
			}
			if !allReturnsFinalErr {
				break
			}
			if len(n.Results) > 0 && len(stack) > 1 {
				if t := r.typeOf(n.Results[len(n.Results)-1]); t != nil && types.Identical(t, errType) {
					ifs, ok1 := stack[len(stack)-2].(*ast.IfStmt)
					body, ok2 := parent.(*ast.BlockStmt)
					if ok1 && ok2 && len(body.List) <= 1 {
						if c, ok := ifs.Cond.(*ast.BinaryExpr); ok {
							tx, ty := r.typeOf(c.X), r.typeOf(c.Y)
							isErr := tx != nil && types.Identical(tx, errType)
							isNil := ty != nil && types.Identical(ty, types.Typ[types.UntypedNil])
							if c.Op == token.NEQ && isErr && isNil {
								break
							}
						}
					}
				}
			}
			allReturnsFinalErr = false
		}
		if descend {
			stack = append(stack, n)
		}
		return descend
	})
	allReturnsFinalErr = hasReturn && allReturnsFinalErr

	variables, ok := collectFreeVars(info, r.af, fileScope, start, end, enc)
	if !ok {
		return nil, false
	}

	var (
		receiverUsed bool
		receiver     *ast.Field
		receiverName string
		receiverObj  types.Object
	)
	if isMethod {
		if outer.Recv == nil || len(outer.Recv.List) == 0 {
			return nil, false
		}
		receiver = outer.Recv.List[0]
		if len(receiver.Names) == 0 || receiver.Names[0] == nil {
			return nil, false
		}
		receiverName = receiver.Names[0].Name
		receiverObj = info.ObjectOf(receiver.Names[0])
	}

	var (
		params, returns         []ast.Expr
		paramTypes, returnTypes []*ast.Field
		uninitialized           []types.Object
	)
	seenVars := map[types.Object]ast.Expr{}
	seenUninitialized := map[types.Object]struct{}{}
	canRedefineCount := 0
	for _, v := range variables {
		if _, ok := seenVars[v.obj]; ok {
			continue
		}
		if v.obj.Name() == "_" {
			continue
		}
		typ := typeExpr(v.obj.Type(), qual)
		seenVars[v.obj] = typ
		identifier := ast.NewIdent(v.obj.Name())
		vscope := v.obj.Parent()
		if vscope == nil {
			continue
		}
		isUsed, firstUseAfter := objUsed(info, end, vscope.End(), v.obj)
		if v.assigned && isUsed && !varOverridden(info, firstUseAfter, v.obj, v.free, outer) {
			returnTypes = append(returnTypes, &ast.Field{Type: typ})
			returns = append(returns, identifier)
			if !v.free {
				uninitialized = append(uninitialized, v.obj)
			} else {
				startParent := p.firstParent
				if vscope.Pos() == startParent.Pos() ||
					startParent == ast.Node(outer.Body) && vscope == info.Scopes[outer.Type] {
					canRedefineCount++
				}
			}
		}
		if v.free && !v.defined {
			if isMethod && v.obj == receiverObj {
				receiverUsed = true
				continue
			}
			params = append(params, identifier)
			paramTypes = append(paramTypes, &ast.Field{Names: []*ast.Ident{identifier}, Type: typ})
		}
	}
	reorderParams(params, paramTypes)

	// The function literal around the selection gives the results of its
	// return statements; else the function declaration does.
	enclosing := outer.Type
	for _, n := range slices.Backward(p.path) {
		if fl, ok := n.(*ast.FuncLit); ok {
			enclosing = fl.Type
			break
		}
	}

	// The selection, parsed alone, in a file set of its own: the new
	// function is built from it and printed with it.
	fset := token.NewFileSet()
	so, eo := r.tf.Offset(start), r.tf.Offset(end)
	block, comments, err := parseStmts(fset, r.text[so:eo])
	if err != nil {
		return nil, false
	}

	selPath := enclosingRange(r.af, start, end)
	free := freeBranches(info, selPath, start, end)
	isErrHandlingReturnsCase := allReturnsFinalErr && len(free) == 0

	var retVars []*retVar
	var ifReturn *ast.IfStmt
	if hasReturn {
		if !hasNonNestedReturn {
			if !adjustReturnStatements(returnTypes, seenVars, block, qual, isErrHandlingReturnsCase) {
				return nil, false
			}
		}
		retVars, ifReturn, ok = generateReturnInfo(r, enclosing, fileScope, enc.Pos(), start, end, hasNonNestedReturn, isErrHandlingReturnsCase, qual)
		if !ok {
			return nil, false
		}
	}

	ctrlVar, _ := freshNameAt(fileScope, start, "ctrl", 0)
	if len(free) > 0 {
		zeroValExpr := &ast.BasicLit{Kind: token.INT, Value: "0"}
		var branchStmts []*ast.BranchStmt
		ast.PreorderStack(block, nil, func(n ast.Node, stack []ast.Node) bool {
			switch n := n.(type) {
			case *ast.ReturnStmt:
				n.Results = append(n.Results, zeroValExpr)
			case *ast.BranchStmt:
				if isFreeBranchStmt(append(stack, n), block) {
					branchStmts = append(branchStmts, n)
				}
			case *ast.FuncLit:
				return false
			}
			return true
		})
		var freeCtrlStmtReturns []ast.Expr
		for _, returnType := range returnTypes {
			var val ast.Expr
			for obj, typ := range seenVars {
				if typ == returnType.Type {
					val = zeroExpr(obj.Type(), qual)
					break
				}
			}
			if val == nil {
				return nil, false
			}
			freeCtrlStmtReturns = append(freeCtrlStmtReturns, val)
		}
		for _, rv := range retVars {
			freeCtrlStmtReturns = append(freeCtrlStmtReturns, rv.zeroVal)
		}
		for i, br := range branchStmts {
			replaceBranchStmtWithReturnStmt(block, br, &ast.ReturnStmt{
				Return:  br.Pos(),
				Results: append(slices.Clip(freeCtrlStmtReturns), &ast.BasicLit{Kind: token.INT, Value: strconv.Itoa(i + 1)}),
			})
		}
		retVars = append(retVars, &retVar{name: ast.NewIdent(ctrlVar), decl: &ast.Field{Type: ast.NewIdent("int")}, zeroVal: zeroValExpr})
	}

	hasReturnValues := len(returns)+len(retVars) > 0
	if hasReturnValues && !hasNonNestedReturn {
		results := slices.Clone(returns)
		for _, rv := range retVars {
			results = append(results, rv.zeroVal)
		}
		block.List = append(block.List, &ast.ReturnStmt{Results: results})
	}

	sym := token.ASSIGN
	canDefineCount := len(uninitialized) + canRedefineCount
	if len(uninitialized)+len(retVars) > 0 && canDefineCount == len(returns) {
		sym = token.DEFINE
	}
	funName := "newMethod"
	if !isMethod {
		funName, _ = freshNameAt(fileScope, start, "newFunction", 0)
	}
	lhs := slices.Clone(returns)
	for _, rv := range retVars {
		lhs = append(lhs, rv.name)
	}
	call := generateFuncCall(hasNonNestedReturn, hasReturnValues, params, lhs, funName, sym, receiverName)

	var declarations []ast.Stmt
	if canDefineCount != len(returns) {
		declarations = initializeVars(uninitialized, retVars, seenUninitialized, seenVars)
	}

	var declBuf, replaceBuf, newFuncBuf, ifBuf bytes.Buffer
	if err := format.Node(&declBuf, fset, declarations); err != nil {
		return nil, false
	}
	if err := format.Node(&replaceBuf, fset, call); err != nil {
		return nil, false
	}
	if ifReturn != nil {
		if isErrHandlingReturnsCase {
			if len(retVars) > 0 {
				fmt.Fprintf(&ifBuf, "if %s != nil ", retVars[len(retVars)-1].name.String())
				if err := format.Node(&ifBuf, fset, ifReturn.Body); err != nil {
					return nil, false
				}
			}
		} else if err := format.Node(&ifBuf, fset, ifReturn); err != nil {
			return nil, false
		}
	}

	results := slices.Clone(returnTypes)
	for _, rv := range retVars {
		results = append(results, rv.decl)
	}
	newFunc := &ast.FuncDecl{
		Name: ast.NewIdent(funName),
		Type: &ast.FuncType{Params: &ast.FieldList{List: paramTypes}, Results: &ast.FieldList{List: results}},
	}
	if isMethod {
		var names []*ast.Ident
		if receiverUsed {
			names = append(names, ast.NewIdent(receiverName))
		}
		rt, err := parser.ParseExpr(r.src(receiver.Type.Pos(), receiver.Type.End()))
		if err != nil {
			return nil, false
		}
		noPos(rt)
		newFunc.Recv = &ast.FieldList{List: []*ast.Field{{Names: names, Type: rt}}}
	}
	if err := format.Node(&newFuncBuf, fset, newFunc); err != nil {
		return nil, false
	}
	newFuncBuf.WriteByte(' ')
	if err := format.Node(&newFuncBuf, fset, &printer.CommentedNode{Node: block, Comments: comments}); err != nil {
		return nil, false
	}

	before := r.text[r.tf.Offset(outer.Pos()):so]
	after := r.text[eo:r.tf.Offset(outer.End())]
	newLineIndent := "\n" + r.indentation(start)
	var b strings.Builder
	b.Write(before)
	if declBuf.Len() > 0 {
		b.WriteString(strings.ReplaceAll(declBuf.String(), "\n", newLineIndent) + newLineIndent)
	}
	b.Write(replaceBuf.Bytes())
	if ifBuf.Len() > 0 {
		b.WriteString(newLineIndent + strings.ReplaceAll(ifBuf.String(), "\n", newLineIndent))
	}
	if len(free) > 0 {
		fmt.Fprintf(&b, "%[1]sswitch %[2]s {%[1]s", newLineIndent, ctrlVar)
		for i, br := range free {
			ls := r.tf.LineStart(r.tf.PositionFor(br.Pos(), false).Line)
			fmt.Fprintf(&b, "case %d:\n%s%s", i+1, r.src(ls, br.End()), newLineIndent)
		}
		b.WriteString("}")
	}
	b.Write(after)
	b.WriteString("\n\n")
	b.Write(newFuncBuf.Bytes())
	return []textEdit{r.edit(outer.Pos(), outer.End(), b.String())}, true
}

// collectFreeVars is gopls's collectFreeVars: the objects that the names in
// start..end of node refer to, whether each is free (declared outside the
// selection, not at file or package level), assigned in the selection, or
// defined there before any other use. It is false when the selection
// refers to a local type declared outside it.
func collectFreeVars(info *types.Info, file *ast.File, fileScope *types.Scope, start, end token.Pos, node ast.Node) ([]*fnVar, bool) {
	pkgScope := fileScope.Parent()
	id := func(n *ast.Ident) (types.Object, bool) {
		obj := info.Uses[n]
		if obj == nil {
			return info.Defs[n], false
		}
		if obj.Name() == "_" {
			return nil, false
		}
		if _, ok := obj.(*types.PkgName); ok {
			return nil, false
		}
		if !(file.FileStart <= obj.Pos() && obj.Pos() <= file.FileEnd) {
			return nil, false
		}
		scope := obj.Parent()
		if scope == nil || scope == fileScope || scope == pkgScope {
			return nil, false
		}
		if start <= obj.Pos() && obj.Pos() <= end {
			return obj, false
		}
		return obj, true
	}
	var sel func(n *ast.SelectorExpr) (types.Object, bool)
	sel = func(n *ast.SelectorExpr) (types.Object, bool) {
		switch x := ast.Unparen(n.X).(type) {
		case *ast.SelectorExpr:
			return sel(x)
		case *ast.Ident:
			return id(x)
		}
		return nil, false
	}
	seen := map[types.Object]*fnVar{}
	firstUseIn := map[types.Object]token.Pos{}
	var vars []types.Object
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if start <= n.Pos() && n.End() <= end {
			var obj types.Object
			var isFree, prune bool
			switch n := n.(type) {
			case *ast.BranchStmt:
				return false
			case *ast.Ident:
				obj, isFree = id(n)
			case *ast.SelectorExpr:
				obj, isFree = sel(n)
				prune = true
			}
			if obj != nil {
				seen[obj] = &fnVar{obj: obj, free: isFree}
				vars = append(vars, obj)
				if first, ok := firstUseIn[obj]; !ok || n.Pos() < first {
					firstUseIn[obj] = n.Pos()
				}
				if prune {
					return false
				}
			}
		}
		return n.Pos() <= end
	})
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if n.Pos() < start || n.End() > end {
			return n.Pos() <= end
		}
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, assignment := range n.Lhs {
				lhs, ok := assignment.(*ast.Ident)
				if !ok {
					continue
				}
				obj, _ := id(lhs)
				if obj == nil {
					continue
				}
				if _, ok := seen[obj]; !ok {
					continue
				}
				seen[obj].assigned = true
				if n.Tok != token.DEFINE {
					continue
				}
				if firstUseIn[obj] != lhs.Pos() {
					continue
				}
				for _, expr := range n.Rhs {
					if referencesObj(info, expr, obj) {
						continue
					}
					seen[obj].defined = true
					break
				}
			}
			return false
		case *ast.DeclStmt:
			gen, ok := n.Decl.(*ast.GenDecl)
			if !ok {
				return false
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					obj, _ := id(name)
					if obj == nil {
						continue
					}
					if _, ok := seen[obj]; ok {
						seen[obj].assigned = true
					}
				}
			}
			return false
		case *ast.IncDecStmt:
			ident, ok := n.X.(*ast.Ident)
			if !ok {
				return false
			}
			obj, _ := id(ident)
			if obj == nil {
				return false
			}
			if _, ok := seen[obj]; !ok {
				return false
			}
			seen[obj].assigned = true
		}
		return true
	})
	var variables []*fnVar
	for _, obj := range vars {
		v := seen[obj]
		var tn *types.TypeName
		switch t := v.obj.Type().(type) {
		case *types.Named:
			tn = t.Obj()
		case *types.Alias:
			tn = t.Obj()
		}
		if tn != nil && isLocalObj(tn) && !(start <= tn.Pos() && tn.Pos() <= end) {
			return nil, false
		}
		variables = append(variables, v)
	}
	return variables, true
}

// isLocalObj is gopls's isLocal: obj is declared inside a function.
func isLocalObj(obj types.Object) bool {
	depth := 0
	for s := obj.Parent(); s != nil; s = s.Parent() {
		depth++
	}
	return depth >= 4
}

// referencesObj reports whether a name in expr refers to obj (gopls looks
// at the top-level names only, as here).
func referencesObj(info *types.Info, expr ast.Expr, obj types.Object) bool {
	has := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if info.Uses[id] == obj {
			has = true
		}
		return false
	})
	return has
}

// objUsed is the first use of obj in start..end.
func objUsed(info *types.Info, start, end token.Pos, obj types.Object) (bool, *ast.Ident) {
	var first *ast.Ident
	for id, use := range info.Uses {
		if use != obj || id.Pos() < start || id.End() > end {
			continue
		}
		if first == nil || id.Pos() < first.Pos() {
			first = id
		}
	}
	return first != nil, first
}

// varOverridden is gopls's varOverridden: whether the first use of obj
// after the selection redefines it (or, for a free variable, assigns it)
// without reading it.
func varOverridden(info *types.Info, firstUse *ast.Ident, obj types.Object, isFree bool, node ast.Node) bool {
	over := false
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		if !isFree && as.Tok == token.ASSIGN {
			return false
		}
		for _, l := range as.Lhs {
			id, ok := l.(*ast.Ident)
			if !ok || id != firstUse {
				continue
			}
			if use := info.Uses[id]; use == nil || use != obj {
				continue
			}
			for _, e := range as.Rhs {
				if referencesObj(info, e, obj) {
					return false
				}
			}
			over = true
			return false
		}
		return false
	})
	return over
}

// parseStmts parses src, a list of statements, as the body of a function.
func parseStmts(fset *token.FileSet, src []byte) (*ast.BlockStmt, []*ast.CommentGroup, error) {
	text := "package main\nfunc _() { " + string(src) + " }"
	f, err := parser.ParseFile(fset, "", text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, nil, err
	}
	if len(f.Decls) != 1 {
		return nil, nil, fmt.Errorf("got %d declarations, want 1", len(f.Decls))
	}
	d, ok := f.Decls[0].(*ast.FuncDecl)
	if !ok || d.Body == nil {
		return nil, nil, fmt.Errorf("no function body")
	}
	return d.Body, f.Comments, nil
}

// generateReturnInfo is gopls's generateReturnInfo: a result for each
// result of the enclosing function (named after it, or after its type), a
// bool that tells the caller to return, and the if statement that returns.
func generateReturnInfo(r *rewriteReq, enclosing *ast.FuncType, fileScope *types.Scope, at, start, end token.Pos, hasNonNestedReturns, isErrHandlingReturnsCase bool, qual types.Qualifier) ([]*retVar, *ast.IfStmt, bool) {
	var retVars []*retVar
	var cond *ast.Ident
	if enclosing.Results != nil {
		nameIdx := map[string]int{}
		for _, field := range enclosing.Results.List {
			typ := r.typeOf(field.Type)
			if typ == nil {
				return nil, nil, false
			}
			names := []string{""}
			if len(field.Names) > 0 {
				names = nil
				for _, n := range field.Names {
					names = append(names, n.Name)
				}
			}
			for _, name := range names {
				bestName := "result"
				if name != "" && name != "_" {
					bestName = name
				} else if n, ok := varNameForType(typ); ok {
					bestName = n
				}
				retName, idx := freshNameOutsideRange(fileScope, at, start, end, bestName, nameIdx[bestName])
				nameIdx[bestName] = idx
				z := zeroExpr(typ, qual)
				if z == nil {
					return nil, nil, false
				}
				retVars = append(retVars, &retVar{name: ast.NewIdent(retName), decl: &ast.Field{Type: typeExpr(typ, qual)}, zeroVal: z})
			}
		}
	}
	var ifReturn *ast.IfStmt
	if !hasNonNestedReturns {
		var results []ast.Expr
		for _, rv := range retVars {
			results = append(results, rv.name)
		}
		if !isErrHandlingReturnsCase {
			name, _ := freshNameOutsideRange(fileScope, at, start, end, "shouldReturn", 0)
			cond = &ast.Ident{Name: name}
			retVars = append(retVars, &retVar{name: cond, decl: &ast.Field{Type: ast.NewIdent("bool")}, zeroVal: ast.NewIdent("false")})
		}
		ifReturn = &ast.IfStmt{Cond: cond, Body: &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{Results: results}}}}
	}
	return retVars, ifReturn, true
}

// varNameForType is gopls's varNameForType: the conventional name of a
// variable of type t, or the abbreviation of the name of its type.
func varNameForType(t types.Type) (string, bool) {
	var tn *types.TypeName
	switch t := t.(type) {
	case *types.Alias:
		tn = t.Obj()
	case *types.Named:
		tn = t.Obj()
	case *types.TypeParam:
		tn = t.Obj()
	case *types.Basic:
		tn, _ = types.Universe.Lookup(t.Name()).(*types.TypeName)
	}
	if tn == nil {
		return "", false
	}
	pkg := ""
	if tn.Pkg() != nil {
		pkg = tn.Pkg().Name()
	}
	switch pkg + "." + tn.Name() {
	case ".error":
		return "err", true
	case "context.Context":
		return "ctx", true
	case "sql.Tx":
		return "tx", true
	case "http.ResponseWriter":
		return "rw", true
	}
	return abbreviateVarName(tn.Name()), true
}

// abbreviateVarName is gopls's AbbreviateVarName: the lower-case first
// letter of each camelCase word of s.
func abbreviateVarName(s string) string {
	var b strings.Builder
	useNextUpper := false
	for i, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			break
		}
		if i == 0 {
			b.WriteRune(unicode.ToLower(r))
		}
		if unicode.IsUpper(r) {
			if useNextUpper {
				b.WriteRune(unicode.ToLower(r))
				useNextUpper = false
			}
		} else {
			useNextUpper = true
		}
	}
	return b.String()
}

// adjustReturnStatements adds the zero values of the results of the new
// function before the results of each return statement in block, and true
// after them unless every return is an error return.
func adjustReturnStatements(returnTypes []*ast.Field, seenVars map[types.Object]ast.Expr, block *ast.BlockStmt, qual types.Qualifier, isErrHandlingReturnsCase bool) bool {
	var zeroVals []ast.Expr
	for _, rt := range returnTypes {
		var val ast.Expr
		for obj, typ := range seenVars {
			if typ == rt.Type {
				val = zeroExpr(obj.Type(), qual)
				break
			}
		}
		if val == nil {
			return false
		}
		zeroVals = append(zeroVals, val)
	}
	var shouldReturnCond []ast.Expr
	if !isErrHandlingReturnsCase {
		shouldReturnCond = append(shouldReturnCond, ast.NewIdent("true"))
	}
	ast.Inspect(block, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if n, ok := n.(*ast.ReturnStmt); ok {
			n.Results = slices.Concat(zeroVals, n.Results, shouldReturnCond)
			return false
		}
		return true
	})
	return true
}

// generateFuncCall is the call of the new function: alone, assigned to the
// results, or returned.
func generateFuncCall(hasNonNestedReturn, hasReturnVals bool, params, returns []ast.Expr, name string, tok token.Token, selector string) ast.Node {
	var fun ast.Expr = ast.NewIdent(name)
	if selector != "" {
		fun = &ast.SelectorExpr{X: ast.NewIdent(selector), Sel: ast.NewIdent(name)}
	}
	call := &ast.CallExpr{Fun: fun, Args: params}
	if !hasReturnVals {
		return call
	}
	if hasNonNestedReturn {
		return &ast.ReturnStmt{Results: []ast.Expr{call}}
	}
	return &ast.AssignStmt{Lhs: returns, Tok: tok, Rhs: []ast.Expr{call}}
}

// initializeVars declares the results that the call assigns and that are
// not declared before it.
func initializeVars(uninitialized []types.Object, retVars []*retVar, seenUninitialized map[types.Object]struct{}, seenVars map[types.Object]ast.Expr) []ast.Stmt {
	var decls []ast.Stmt
	decl := func(name *ast.Ident, typ ast.Expr) {
		decls = append(decls, &ast.DeclStmt{Decl: &ast.GenDecl{Tok: token.VAR, Specs: []ast.Spec{&ast.ValueSpec{Names: []*ast.Ident{name}, Type: typ}}}})
	}
	for _, obj := range uninitialized {
		if _, ok := seenUninitialized[obj]; ok {
			continue
		}
		seenUninitialized[obj] = struct{}{}
		decl(ast.NewIdent(obj.Name()), seenVars[obj])
	}
	for _, rv := range retVars {
		decl(rv.name, rv.decl.Type)
	}
	return decls
}

// reorderParams moves a *testing.T, *testing.B or context.Context
// parameter to the front, as gopls does.
func reorderParams(params []ast.Expr, paramTypes []*ast.Field) {
	for _, s := range [][2]string{{"testing", "T"}, {"testing", "B"}, {"context", "Context"}} {
		for i, t := range paramTypes {
			if isSelector(t.Type, s[0], s[1]) {
				p, f := params[i], paramTypes[i]
				copy(params[1:], params[:i])
				copy(paramTypes[1:], paramTypes[:i])
				params[0], paramTypes[0] = p, f
				break
			}
		}
	}
}

// isSelector reports whether e is x.sel or *x.sel.
func isSelector(e ast.Expr, x, sel string) bool {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.MUL {
		e = u.X
	}
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	se, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := se.X.(*ast.Ident)
	return ok && id.Name == x && se.Sel.Name == sel
}

// replaceBranchStmtWithReturnStmt puts ret in the place of br in block.
func replaceBranchStmtWithReturnStmt(block ast.Node, br *ast.BranchStmt, ret *ast.ReturnStmt) {
	ast.Inspect(block, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BlockStmt:
			for i, s := range n.List {
				if s == br {
					n.List[i] = ret
					return false
				}
			}
		case *ast.CaseClause:
			for i, s := range n.Body {
				if s.Pos() == br.Pos() {
					n.Body[i] = ret
					return false
				}
			}
		}
		return true
	})
}

// freeBranches is gopls's freeBranches: the branch statements under the
// last node of path whose target is outside start..end.
func freeBranches(info *types.Info, path []ast.Node, start, end token.Pos) (free []*ast.BranchStmt) {
	if len(path) == 0 {
		return nil
	}
	stack := slices.Clone(path[:len(path)-1])
	ast.Inspect(path[len(path)-1], func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if br, ok := n.(*ast.BranchStmt); ok && !(br.End() < start || br.Pos() > end) {
			if freeBranch(info, br, stack, start, end) {
				free = append(free, br)
			}
		}
		stack = append(stack, n)
		return true
	})
	return free
}

// freeBranch reports whether the target of br (with ancestors stack) is
// outside start..end.
func freeBranch(info *types.Info, br *ast.BranchStmt, stack []ast.Node, start, end token.Pos) bool {
	var label *types.Label
	if br.Label != nil {
		label, _ = info.Uses[br.Label].(*types.Label)
	}
	if label != nil && !(start <= label.Pos() && label.Pos() <= end) {
		return true
	}
	if br.Tok != token.BREAK && br.Tok != token.CONTINUE {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		switch stack[i].(type) {
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		default:
			continue
		}
		if i > 0 {
			if l, ok := stack[i-1].(*ast.LabeledStmt); ok && label != nil && l.Label.Name == label.Name() {
				continue
			}
		}
		switch n := stack[i].(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return n.Pos() < start
		case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			if br.Tok == token.BREAK {
				return n.Pos() < start
			}
		}
	}
	return false
}

// isFreeBranchStmt is gopls's isFreeBranchStmt for the parsed selection,
// which has no type information: the target of the branch statement at the
// end of stack is not in stack (break, continue) or in block (goto).
func isFreeBranchStmt(stack []ast.Node, block *ast.BlockStmt) bool {
	br, ok := stack[len(stack)-1].(*ast.BranchStmt)
	if !ok {
		return true
	}
	labeled := br.Label != nil
	switch br.Tok {
	case token.GOTO:
		if labeled {
			for _, s := range block.List {
				if l, ok := s.(*ast.LabeledStmt); ok && l.Label != nil && l.Label.Name == br.Label.Name {
					return false
				}
			}
			return true
		}
	case token.BREAK, token.CONTINUE:
		for i := len(stack) - 2; i >= 0; i-- {
			n := stack[i]
			if labeled {
				if l, ok := n.(*ast.LabeledStmt); !(ok && l.Label.Name == br.Label.Name) {
					continue
				}
			}
			switch n.(type) {
			case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				return false
			}
		}
	}
	return true
}

// freshNameAt is gopls's freshName: prefix, or prefix with a number, not in
// scope at pos.
func freshNameAt(fileScope *types.Scope, pos token.Pos, prefix string, idx int) (string, int) {
	scope := fileScope.Innermost(pos)
	return freshName(idx, prefix, func(name string) bool {
		obj, _ := scope.LookupParent(name, pos)
		return obj != nil
	})
}

// freshNameOutsideRange is gopls's freshNameOutsideRange: as freshNameAt,
// but names declared in start..end do not count.
func freshNameOutsideRange(fileScope *types.Scope, pos, start, end token.Pos, prefix string, idx int) (string, int) {
	scope := fileScope.Innermost(pos)
	return freshName(idx, prefix, func(name string) bool {
		for scope != nil {
			obj, declScope := scope.LookupParent(name, pos)
			if obj == nil {
				return false
			}
			if !(start <= obj.Pos() && obj.Pos() < end) {
				return true
			}
			scope = declScope.Parent()
		}
		return false
	})
}

// typeExpr is the syntax of t (gopls's typesinternal.TypeExpr), with no
// positions.
func typeExpr(t types.Type, qual types.Qualifier) ast.Expr {
	s := types.TypeString(t, qual)
	e, err := parser.ParseExpr(s)
	if err != nil {
		return ast.NewIdent(s)
	}
	noPos(e)
	return e
}

// zeroExpr is the syntax of the zero value of t (gopls's
// typesinternal.ZeroExpr), with no positions.
func zeroExpr(t types.Type, qual types.Qualifier) ast.Expr {
	e, err := parser.ParseExpr(zero(t, qual))
	if err != nil {
		return nil
	}
	noPos(e)
	return e
}

// noPos clears every position in n, as in syntax that gopls builds.
func noPos(n ast.Node) {
	posType := reflect.TypeFor[token.Pos]()
	ast.Inspect(n, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		v := reflect.ValueOf(n)
		if v.Kind() != reflect.Pointer || v.IsNil() {
			return true
		}
		v = v.Elem()
		if v.Kind() != reflect.Struct {
			return true
		}
		for i := range v.NumField() {
			if f := v.Field(i); f.Type() == posType && f.CanSet() {
				f.SetInt(0)
			}
		}
		return true
	})
}
