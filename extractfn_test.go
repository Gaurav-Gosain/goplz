package goplz

import (
	"path/filepath"
	"testing"
)

// TestExtractFunction compares the refactor.extract actions for selected
// statements with the replies of gopls 0.24 (edits resolved): extract
// function and method, with parameters and results, a return that surely
// runs, a return in an if (the shouldReturn result), an error return, a
// label, a continue of a loop outside the selection (the ctrl result), a
// variable declared before the call, a for post statement, parameters in
// the order of gopls (context first), a name that is taken, the results of
// a function literal, a free variable defined again, a selected block, a
// break of a switch, a label at the end, goto, and selections
// that are not whole statements (gopls writes the code that it writes).
func TestExtractFunction(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srcs := map[string]string{
		"go.mod": "module example.com/f\n\ngo 1.24\n",
		"f.go":   "package x\n\nimport \"fmt\"\n\ntype S struct{ n int }\n\nfunc (s *S) M(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc F(xs []int) (int, error) {\n\tsum := 0\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\tif sum < 0 {\n\t\treturn 0, fmt.Errorf(\"neg\")\n\t}\n\ty := sum * 2\n\treturn y, nil\n}\n\nfunc G(n int) error {\n\terr := check(n)\n\tif err != nil {\n\t\treturn err\n\t}\n\tfmt.Println(\"ok\")\n\treturn nil\n}\n\nfunc check(n int) error { return nil }\n\nfunc H() {\n\tx := 1\n\tx++\n\tfmt.Println(x)\nL:\n\tfor i := 0; i < 3; i++ {\n\t\tif i == 1 {\n\t\t\tbreak L\n\t\t}\n\t}\n}\n\nfunc K(m map[string]int) {\n\tfor k, v := range m {\n\t\tif v > 1 {\n\t\t\tcontinue\n\t\t}\n\t\tfmt.Println(k)\n\t}\n\tvar z int\n\tz = len(m)\n\t_ = z\n}\n",
		"y.go":   "package x\n\nfunc q(a int) int {\n\tif a > 0 {\n\t\tprintln(a * 5)\n\t}\n\treturn a * 5\n}\n\nfunc r(p *struct{ n int }) int {\n\tn := 2\n\tfor j := p.n * 9; j < 3; j++ {\n\t\tprintln(j)\n\t}\n\treturn p.n + n\n}\n\ntype T struct{}\n\nfunc (T) Len() int { return 0 }\n\nfunc Len() int { return 1 }\n\nfunc s(t T) int { return t.Len() }\n",
		"g/g.go": "package x\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\nfunc newFunction() {}\n\nfunc A(n int, ctx context.Context) int {\n\tm := n * 2\n\tfmt.Println(ctx, m)\n\treturn m\n}\n\nfunc B(xs []int) {\n\tf := func(x int) (string, bool) {\n\t\tif x > 0 {\n\t\t\treturn \"pos\", true\n\t\t}\n\t\treturn \"\", false\n\t}\n\t_ = f\n}\n\nfunc C(a int) int {\n\tb := 1\n\tb, c := a+b, 2\n\tb = c\n\treturn b\n}\n\nfunc D(n int) {\n\t{\n\t\tn++\n\t\tfmt.Println(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tif n > 0 {\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := 0\nloop:\n\ti++\n\tif i < 3 {\n\t\tgoto loop\n\t}\n}\n\nfunc E() {\n\tx := 1\n\tx = 2\n\ty := 3\n\tfmt.Println(x, y)\n}\n",
	}
	dir := writeTree(t, srcs)
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	for _, name := range []string{"f.go", "y.go", "g/g.go"} {
		f := filepath.Join(dir, name)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": srcs[name]}})
	}
	for _, w := range []struct {
		file                   string
		line, col, eline, ecol int
		want                   string
	}{
		{"f.go", 7, 1, 9, 18, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tc := newFunction(a)\n\ts.n += c\n\treturn c\n}\n\nfunc newFunction(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\treturn c\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tc := s.newMethod(a)\n\ts.n += c\n\treturn c\n}\n\nfunc (*S) newMethod(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\treturn c\n}"]]}]`},
		{"f.go", 8, 1, 8, 11, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := newFunction(b)\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc newFunction(b int) int {\n\tc := b * 2\n\treturn c\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := s.newMethod(b)\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc (*S) newMethod(b int) int {\n\tc := b * 2\n\treturn c\n}"]]}]`},
		{"f.go", 10, 1, 10, 9, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\tnewFunction(s, c)\n\treturn c\n}\n\nfunc newFunction(s *S, c int) {\n\ts.n += c\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\ts.newMethod(c)\n\treturn c\n}\n\nfunc (s *S) newMethod(c int) {\n\ts.n += c\n}"]]}]`},
		// gopls offers an action here that fails when resolved.
		{"f.go", 16, 1, 17, 10, `[]`},
		{"f.go", 16, 1, 18, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[14,0,24,1,"func F(xs []int) (int, error) {\n\tsum := 0\n\tsum = newFunction(xs, sum)\n\tif sum < 0 {\n\t\treturn 0, fmt.Errorf(\"neg\")\n\t}\n\ty := sum * 2\n\treturn y, nil\n}\n\nfunc newFunction(xs []int, sum int) int {\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\treturn sum\n}"]]}]`},
		{"f.go", 19, 1, 21, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[14,0,24,1,"func F(xs []int) (int, error) {\n\tsum := 0\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\ti, err, shouldReturn := newFunction(sum)\n\tif shouldReturn {\n\t\treturn i, err\n\t}\n\ty := sum * 2\n\treturn y, nil\n}\n\nfunc newFunction(sum int) (int, error, bool) {\n\tif sum < 0 {\n\t\treturn 0, fmt.Errorf(\"neg\"), true\n\t}\n\treturn 0, nil, false\n}"]]}]`},
		{"f.go", 22, 1, 23, 14, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[14,0,24,1,"func F(xs []int) (int, error) {\n\tsum := 0\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\tif sum < 0 {\n\t\treturn 0, fmt.Errorf(\"neg\")\n\t}\n\treturn newFunction(sum)\n}\n\nfunc newFunction(sum int) (int, error) {\n\ty := sum * 2\n\treturn y, nil\n}"]]}]`},
		{"f.go", 27, 1, 30, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[26,0,33,1,"func G(n int) error {\n\terr := newFunction(n)\n\tif err != nil {\n\t\treturn err\n\t}\n\tfmt.Println(\"ok\")\n\treturn nil\n}\n\nfunc newFunction(n int) error {\n\terr := check(n)\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}"]]}]`},
		{"f.go", 38, 1, 40, 15, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[37,0,47,1,"func H() {\n\tnewFunction()\nL:\n\tfor i := 0; i < 3; i++ {\n\t\tif i == 1 {\n\t\t\tbreak L\n\t\t}\n\t}\n}\n\nfunc newFunction() {\n\tx := 1\n\tx++\n\tfmt.Println(x)\n}"]]}]`},
		{"f.go", 41, 0, 46, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[37,0,47,1,"func H() {\n\tx := 1\n\tx++\n\tfmt.Println(x)\nnewFunction()\n}\n\nfunc newFunction() {\nL:\n\tfor i := 0; i < 3; i++ {\n\t\tif i == 1 {\n\t\t\tbreak L\n\t\t}\n\t}\n}"]]}]`},
		{"f.go", 7, 6, 7, 11, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[7,1,7,1,"newVar := a + 1\n\t"],[7,6,7,11,"newVar"]]}]`},
		{"f.go", 8, 1, 8, 7, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tnewFunction(b) * 2\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc newFunction(b int) {\n\tc := b\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\ts.newMethod(b) * 2\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc (*S) newMethod(b int) {\n\tc := b\n}"]]}]`},
		{"f.go", 7, 0, 9, 0, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb, c := newFunction(a)\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc newFunction(a int) (int, int) {\n\tb := a + 1\n\tc := b * 2\n\treturn b, c\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb, c := s.newMethod(a)\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn c\n}\n\nfunc (*S) newMethod(a int) (int, int) {\n\tb := a + 1\n\tc := b * 2\n\treturn b, c\n}"]]}]`},
		{"f.go", 51, 2, 53, 3, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[49,0,59,1,"func K(m map[string]int) {\n\tfor k, v := range m {\n\t\tctrl := newFunction(v)\n\t\tswitch ctrl {\n\t\tcase 1:\n\t\t\tcontinue\n\t\t}\n\t\tfmt.Println(k)\n\t}\n\tvar z int\n\tz = len(m)\n\t_ = z\n}\n\nfunc newFunction(v int) int {\n\tif v > 1 {\n\t\treturn 1\n\t}\n\treturn 0\n}"]]}]`},
		{"f.go", 56, 1, 57, 11, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[49,0,59,1,"func K(m map[string]int) {\n\tfor k, v := range m {\n\t\tif v > 1 {\n\t\t\tcontinue\n\t\t}\n\t\tfmt.Println(k)\n\t}\n\tz := newFunction(m)\n\t_ = z\n}\n\nfunc newFunction(m map[string]int) int {\n\tvar z int\n\tz = len(m)\n\treturn z\n}"]]}]`},
		{"f.go", 15, 1, 15, 9, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[14,0,24,1,"func F(xs []int) (int, error) {\n\tnewFunction()\n\tfor _, x := range xs {\n\t\tsum += x\n\t}\n\tif sum < 0 {\n\t\treturn 0, fmt.Errorf(\"neg\")\n\t}\n\ty := sum * 2\n\treturn y, nil\n}\n\nfunc newFunction() {\n\tsum := 0\n}"]]}]`},
		{"f.go", 11, 1, 11, 9, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn newFunction(c)\n}\n\nfunc newFunction(c int) int {\n\treturn c\n}"]]},{"title":"Extract method","kind":"refactor.extract.method","edits":[[6,0,12,1,"func (s *S) M(a int) int {\n\tb := a + 1\n\tc := b * 2\n\tfmt.Println(b, c)\n\ts.n += c\n\treturn s.newMethod(c)\n}\n\nfunc (*S) newMethod(c int) int {\n\treturn c\n}"]]}]`},
		{"y.go", 11, 26, 11, 29, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[9,0,15,1,"func r(p *struct{ n int }) int {\n\tn := 2\n\tfor j := p.n * 9; j < 3; j = newFunction(j) {\n\t\tprintln(j)\n\t}\n\treturn p.n + n\n}\n\nfunc newFunction(j int) int {\n\tj++\n\treturn j\n}"]]}]`},
		{"g/g.go", 10, 1, 11, 20, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[9,0,13,1,"func A(n int, ctx context.Context) int {\n\tm := newFunction1(ctx, n)\n\treturn m\n}\n\nfunc newFunction1(ctx context.Context, n int) int {\n\tm := n * 2\n\tfmt.Println(ctx, m)\n\treturn m\n}"]]}]`},
		{"g/g.go", 17, 2, 19, 3, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[15,0,23,1,"func B(xs []int) {\n\tf := func(x int) (string, bool) {\n\t\ts, b, shouldReturn := newFunction1(x)\n\t\tif shouldReturn {\n\t\t\treturn s, b\n\t\t}\n\t\treturn \"\", false\n\t}\n\t_ = f\n}\n\nfunc newFunction1(x int) (string, bool, bool) {\n\tif x > 0 {\n\t\treturn \"pos\", true, true\n\t}\n\treturn \"\", false, false\n}"]]}]`},
		{"g/g.go", 27, 1, 27, 15, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[25,0,30,1,"func C(a int) int {\n\tb := 1\n\tc := newFunction1(a)\n\tb = c\n\treturn b\n}\n\nfunc newFunction1(a int) int {\n\tb, c := a+b, 2\n\treturn c\n}"]]}]`},
		{"g/g.go", 26, 1, 27, 15, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[25,0,30,1,"func C(a int) int {\n\tb, c := newFunction1(a)\n\tb = c\n\treturn b\n}\n\nfunc newFunction1(a int) (int, int) {\n\tb := 1\n\tb, c := a+b, 2\n\treturn b, c\n}"]]}]`},
		{"g/g.go", 33, 1, 36, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[32,0,50,1,"func D(n int) {\n\t{\n\t\tn = newFunction1(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tif n > 0 {\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := 0\nloop:\n\ti++\n\tif i < 3 {\n\t\tgoto loop\n\t}\n}\n\nfunc newFunction1(n int) int {\n\tn++\n\tfmt.Println(n)\n\treturn n\n}"]]}]`},
		{"g/g.go", 39, 2, 41, 3, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[32,0,50,1,"func D(n int) {\n\t{\n\t\tn++\n\t\tfmt.Println(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tctrl := newFunction1(n)\n\t\tswitch ctrl {\n\t\tcase 1:\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := 0\nloop:\n\ti++\n\tif i < 3 {\n\t\tgoto loop\n\t}\n}\n\nfunc newFunction1(n int) int {\n\tif n > 0 {\n\t\treturn 1\n\t}\n\treturn 0\n}"]]}]`},
		{"g/g.go", 44, 1, 45, 4, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[32,0,50,1,"func D(n int) {\n\t{\n\t\tn++\n\t\tfmt.Println(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tif n > 0 {\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := newFunction1()\n\ti++\n\tif i < 3 {\n\t\tgoto loop\n\t}\n}\n\nfunc newFunction1() int {\n\ti := 0\nloop:\n\t;\n\treturn i\n}"]]}]`},
		{"g/g.go", 46, 1, 49, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[32,0,50,1,"func D(n int) {\n\t{\n\t\tn++\n\t\tfmt.Println(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tif n > 0 {\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := 0\nloop:\n\tctrl := newFunction1(i)\n\tswitch ctrl {\n\tcase 1:\n\t\tgoto loop\n\t}\n}\n\nfunc newFunction1(i int) int {\n\ti++\n\tif i < 3 {\n\t\treturn 1\n\t}\n\treturn 0\n}"]]}]`},
		{"g/g.go", 45, 0, 49, 2, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[32,0,50,1,"func D(n int) {\n\t{\n\t\tn++\n\t\tfmt.Println(n)\n\t}\n\tswitch n {\n\tcase 1:\n\t\tif n > 0 {\n\t\t\tbreak\n\t\t}\n\t\tfmt.Println(n)\n\t}\n\ti := 0\nnewFunction1(i)\n}\n\nfunc newFunction1(i int) {\nloop:\n\ti++\n\tif i < 3 {\n\t\tgoto loop\n\t}\n}"]]}]`},
		{"g/g.go", 28, 1, 29, 9, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[25,0,30,1,"func C(a int) int {\n\tb := 1\n\tb, c := a+b, 2\n\treturn newFunction1(b, c)\n}\n\nfunc newFunction1(b int, c int) int {\n\tb = c\n\treturn b\n}"]]}]`},
		{"g/g.go", 54, 1, 55, 7, `[{"title":"Extract function","kind":"refactor.extract.function","edits":[[52,0,57,1,"func E() {\n\tx := 1\n\tx, y := newFunction1(x)\n\tfmt.Println(x, y)\n}\n\nfunc newFunction1(x int) (int, int) {\n\tx = 2\n\ty := 3\n\treturn x, y\n}"]]}]`},
	} {
		rng := lspRange{lspPos{w.line, w.col}, lspPos{w.eline, w.ecol}}
		if got := actionsIn(t, c, filepath.Join(dir, w.file), rng, []string{"refactor.extract"}); got != w.want {
			t.Errorf("%s %d:%d-%d:%d:\n got %s\nwant %s", w.file, w.line, w.col, w.eline, w.ecol, got, w.want)
		}
	}
}
