package goplz

import (
	"fmt"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"sort"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/appends"
	"golang.org/x/tools/go/analysis/passes/assign"
	"golang.org/x/tools/go/analysis/passes/atomic"
	"golang.org/x/tools/go/analysis/passes/bools"
	"golang.org/x/tools/go/analysis/passes/buildtag"
	"golang.org/x/tools/go/analysis/passes/cgocall"
	"golang.org/x/tools/go/analysis/passes/composite"
	"golang.org/x/tools/go/analysis/passes/copylock"
	"golang.org/x/tools/go/analysis/passes/deepequalerrors"
	"golang.org/x/tools/go/analysis/passes/defers"
	"golang.org/x/tools/go/analysis/passes/directive"
	"golang.org/x/tools/go/analysis/passes/errorsas"
	"golang.org/x/tools/go/analysis/passes/hostport"
	"golang.org/x/tools/go/analysis/passes/httpresponse"
	"golang.org/x/tools/go/analysis/passes/ifaceassert"
	"golang.org/x/tools/go/analysis/passes/loopclosure"
	"golang.org/x/tools/go/analysis/passes/lostcancel"
	"golang.org/x/tools/go/analysis/passes/nilfunc"
	"golang.org/x/tools/go/analysis/passes/nilness"
	"golang.org/x/tools/go/analysis/passes/printf"
	"golang.org/x/tools/go/analysis/passes/shift"
	"golang.org/x/tools/go/analysis/passes/sigchanyzer"
	"golang.org/x/tools/go/analysis/passes/slog"
	"golang.org/x/tools/go/analysis/passes/stdmethods"
	"golang.org/x/tools/go/analysis/passes/stdversion"
	"golang.org/x/tools/go/analysis/passes/stringintconv"
	"golang.org/x/tools/go/analysis/passes/structtag"
	"golang.org/x/tools/go/analysis/passes/testinggoroutine"
	"golang.org/x/tools/go/analysis/passes/tests"
	"golang.org/x/tools/go/analysis/passes/timeformat"
	"golang.org/x/tools/go/analysis/passes/unmarshal"
	"golang.org/x/tools/go/analysis/passes/unreachable"
	"golang.org/x/tools/go/analysis/passes/unsafeptr"
	"golang.org/x/tools/go/analysis/passes/unusedresult"
	"golang.org/x/tools/go/analysis/passes/unusedwrite"
	"golang.org/x/tools/go/analysis/passes/waitgroup"
)

// analyzers are the analyzers the check worker runs: the go vet suite and
// the other analyzers gopls runs by default that need no facts from other
// packages to be useful.
var analyzers = []*analysis.Analyzer{
	appends.Analyzer, assign.Analyzer, atomic.Analyzer, bools.Analyzer,
	buildtag.Analyzer, cgocall.Analyzer, composite.Analyzer, copylock.Analyzer,
	deepequalerrors.Analyzer, defers.Analyzer, directive.Analyzer,
	errorsas.Analyzer, hostport.Analyzer, httpresponse.Analyzer,
	ifaceassert.Analyzer, loopclosure.Analyzer, lostcancel.Analyzer,
	nilfunc.Analyzer, nilness.Analyzer, printf.Analyzer, shift.Analyzer,
	sigchanyzer.Analyzer, slog.Analyzer, stdmethods.Analyzer,
	stdversion.Analyzer, stringintconv.Analyzer, structtag.Analyzer,
	testinggoroutine.Analyzer, tests.Analyzer, timeformat.Analyzer,
	unmarshal.Analyzer, unreachable.Analyzer, unsafeptr.Analyzer,
	unusedresult.Analyzer, unusedwrite.Analyzer, waitgroup.Analyzer,
}

// factStore holds the facts that analyzers export about the objects and the
// package of one package. Facts of imported packages are not known: an
// analyzer that needs them sees none and reports less.
type factStore struct {
	obj map[types.Object]map[reflect.Type]analysis.Fact
	pkg map[reflect.Type]analysis.Fact
}

// analyze runs the analyzers over a package checked with full info and
// returns their diagnostics, with suggested fixes.
func analyze(c *checked) []diag {
	if c.pkg == nil || c.info.Types == nil {
		return nil
	}
	results := map[*analysis.Analyzer]any{}
	facts := map[*analysis.Analyzer]*factStore{}
	readFile := os.ReadFile
	if c.readFile != nil {
		readFile = c.readFile
	}
	var out []diag
	var run func(a *analysis.Analyzer) any
	running := map[*analysis.Analyzer]bool{}
	run = func(a *analysis.Analyzer) (res any) {
		if r, ok := results[a]; ok {
			return r
		}
		if running[a] {
			return nil
		}
		running[a] = true
		defer func() {
			if e := recover(); e != nil {
				res = nil // an analyzer that panics reports nothing
				c.analysisFailed = true
			}
			results[a] = res
		}()
		if f := onAnalyzerRun.Load(); f != nil {
			(*f)(a.Name) // may panic (tests): a failed analyzer
		}
		resultOf := map[*analysis.Analyzer]any{}
		for _, req := range a.Requires {
			r := run(req)
			if r == nil && req.ResultType != nil {
				return nil
			}
			resultOf[req] = r
		}
		fs := &factStore{obj: map[types.Object]map[reflect.Type]analysis.Fact{}, pkg: map[reflect.Type]analysis.Fact{}}
		facts[a] = fs
		pass := &analysis.Pass{
			Analyzer:   a,
			Fset:       c.fset,
			Files:      c.list,
			Pkg:        c.pkg,
			TypesInfo:  c.info,
			TypesSizes: c.sizes,
			ResultOf:   resultOf,
			ReadFile:   readFile,
			Report: func(d analysis.Diagnostic) {
				if a.Name == "" {
					return
				}
				out = append(out, toDiag(c, a.Name, d))
			},
			ImportObjectFact: func(obj types.Object, f analysis.Fact) bool {
				if m := fs.obj[obj]; m != nil {
					if v, ok := m[reflect.TypeOf(f)]; ok {
						reflect.ValueOf(f).Elem().Set(reflect.ValueOf(v).Elem())
						return true
					}
				}
				return false
			},
			ExportObjectFact: func(obj types.Object, f analysis.Fact) {
				if fs.obj[obj] == nil {
					fs.obj[obj] = map[reflect.Type]analysis.Fact{}
				}
				fs.obj[obj][reflect.TypeOf(f)] = f
			},
			ImportPackageFact: func(p *types.Package, f analysis.Fact) bool {
				if p != c.pkg {
					return false
				}
				if v, ok := fs.pkg[reflect.TypeOf(f)]; ok {
					reflect.ValueOf(f).Elem().Set(reflect.ValueOf(v).Elem())
					return true
				}
				return false
			},
			ExportPackageFact: func(f analysis.Fact) { fs.pkg[reflect.TypeOf(f)] = f },
			AllObjectFacts: func() []analysis.ObjectFact {
				var l []analysis.ObjectFact
				for o, m := range fs.obj {
					for _, f := range m {
						l = append(l, analysis.ObjectFact{Object: o, Fact: f})
					}
				}
				return l
			},
			AllPackageFacts: func() []analysis.PackageFact {
				var l []analysis.PackageFact
				for _, f := range fs.pkg {
					l = append(l, analysis.PackageFact{Package: c.pkg, Fact: f})
				}
				return l
			},
		}
		r, err := a.Run(pass)
		if err != nil {
			c.analysisFailed = true
			return nil
		}
		if r == nil && a.ResultType != nil {
			return nil
		}
		if r == nil {
			r = struct{}{}
		}
		return r
	}
	for _, a := range analyzers {
		run(a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Col < out[j].Col
	})
	return out
}

func toDiag(c *checked, name string, d analysis.Diagnostic) diag {
	p := c.fset.PositionFor(d.Pos, false)
	end := p
	if d.End.IsValid() {
		end = c.fset.PositionFor(d.End, false)
	}
	out := diag{File: p.Filename, Line: p.Line - 1, Col: p.Column - 1, EndLine: end.Line - 1, EndCol: end.Column - 1, Msg: d.Message, Source: name, Severity: 2}
	for _, sf := range d.SuggestedFixes {
		f := fix{Msg: sf.Message}
		for _, e := range sf.TextEdits {
			a := c.fset.PositionFor(e.Pos, false)
			z := a
			if e.End.IsValid() {
				z = c.fset.PositionFor(e.End, false)
			}
			f.Edits = append(f.Edits, fixEdit{File: a.Filename, Line: a.Line - 1, Col: a.Column - 1, EndLine: z.Line - 1, EndCol: z.Column - 1, NewText: string(e.NewText)})
		}
		out.Fixes = append(out.Fixes, f)
	}
	return out
}

var _ = fmt.Sprint
var _ = token.NoPos
