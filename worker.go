package golsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
)

// CheckRequest asks for a whole-package check of the package of File.
type CheckRequest struct {
	File     string
	Env      []string
	Overlays map[string]string // open documents: path -> text
}

// CheckResult is the diagnostics of every file of the package.
type CheckResult struct {
	Package string
	Diags   []diag
}

// RunCheck type checks the package of req.File with every function body
// and returns its diagnostics. It is what the worker process runs.
func RunCheck(req CheckRequest) (CheckResult, error) {
	tmp, err := os.MkdirTemp("", "marmot-lsp-check-")
	if err != nil {
		return CheckResult{}, err
	}
	defer os.RemoveAll(tmp)
	dirty := map[string][]byte{}
	for p, t := range req.Overlays {
		if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, []byte(t)) {
			dirty[p] = []byte(t)
		}
	}
	ov, err := writeOverlay(tmp, dirty)
	if err != nil {
		return CheckResult{}, err
	}
	env := req.Env
	if env == nil {
		env = os.Environ()
	}
	meta, err := pkgFor(env, req.File, ov)
	if err != nil {
		return CheckResult{}, err
	}
	src := func(path string) ([]byte, bool) {
		if t, ok := req.Overlays[path]; ok {
			return []byte(t), true
		}
		b, err := os.ReadFile(path)
		return b, err == nil
	}
	c := check(newRealm(env, ov), meta, src, nil, true)
	res := CheckResult{Package: meta.ID}
	for _, f := range meta.Files {
		res.Diags = append(res.Diags, c.diags[f]...)
	}
	if len(res.Diags) == 0 {
		// Analyzers run on packages that type check, as gopls's do.
		res.Diags = append(res.Diags, analyze(c)...)
	}
	if meta.Error != "" && len(res.Diags) == 0 && len(meta.Files) > 0 {
		res.Diags = append(res.Diags, diag{File: meta.Files[0], Msg: meta.Error, Source: "go list"})
	}
	return res, nil
}

// ServeCheck runs one RunCheck: a JSON CheckRequest on in, a JSON
// CheckResult on out.
func ServeCheck(in io.Reader, out io.Writer) error {
	var req CheckRequest
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return err
	}
	res, err := RunCheck(req)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}

// ExecWorker returns a Worker that runs argv as a child process speaking
// ServeCheck.
func ExecWorker(argv []string) func(CheckRequest) (CheckResult, error) {
	return func(req CheckRequest) (CheckResult, error) {
		cmd := exec.Command(argv[0], argv[1:]...)
		in, _ := json.Marshal(req)
		cmd.Stdin = bytes.NewReader(in)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		cmd.Env = slices.Clone(req.Env)
		if err := cmd.Run(); err != nil {
			return CheckResult{}, fmt.Errorf("%v: %s", err, errb.String())
		}
		var res CheckResult
		err := json.Unmarshal(out.Bytes(), &res)
		return res, err
	}
}
