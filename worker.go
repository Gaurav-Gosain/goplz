package goplz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"
)

// CheckRequest asks for a whole-package check of the package of File.
type CheckRequest struct {
	File     string
	Env      []string
	Overlays map[string]string // open documents: path -> text
	// Pkgs are the packages to check; empty means the package of File.
	Pkgs []*pkgMeta
	// Exports is the export listing of the session realm; with it the
	// worker runs no go list. Source names the packages with unsaved
	// documents, which it reads from source instead of export data.
	Exports map[string]listed
	Source  []string
	// ctx is the context of the go commands of a check in this process
	// (pauseCtx); nil is foreground work. A worker process never gets it.
	ctx context.Context
}

// CheckResult is the diagnostics of every file of the package.
type CheckResult struct {
	Package string
	Diags   []diag
}

// workerReadFile reads a file from disk for a check (tests replace it).
var workerReadFile = os.ReadFile

// RunCheck type checks the package of req.File with every function body
// and returns its diagnostics. It is what the worker process runs.
func RunCheck(req CheckRequest) (CheckResult, error) {
	ctx := req.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	env := req.Env
	if env == nil {
		env = os.Environ()
	}
	// One snapshot of the files for the whole check: the check, its
	// analyzers and the record of its inputs see the same bytes.
	snap := newSnapshot(req.Overlays)
	src := snap.read
	var r *realm
	metas := req.Pkgs
	if req.Exports != nil {
		var err error
		if r, err = newRealmCtx(ctx, env, ""); err != nil {
			return CheckResult{}, err
		}
		r.exports = req.Exports
		r.src = src
		r.fromSource = map[string]bool{}
		for _, p := range req.Source {
			r.fromSource[p] = true
		}
	} else {
		// Without a listing: go list with an overlay of the unsaved documents.
		tmp, err := os.MkdirTemp("", "goplz-check-")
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
		if r, err = newRealmCtx(ctx, env, ov); err != nil {
			return CheckResult{}, err
		}
		if len(metas) == 0 {
			meta, err := pkgForCtx(ctx, env, req.File, ov)
			if err != nil {
				return CheckResult{}, err
			}
			metas = []*pkgMeta{meta}
		}
	}
	if len(metas) == 0 {
		meta, err := pkgForCtx(ctx, env, req.File, "")
		if err != nil {
			return CheckResult{}, err
		}
		metas = []*pkgMeta{meta}
	}
	// The same inputs: the kept result, with no type check. Only a check
	// with a listing from the daemon is kept: without one the realm reads
	// unsaved documents through a go command overlay, past the snapshot.
	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}
	keyed := req.Exports != nil
	var key string
	if keyed {
		key, keyed = checkPreKey(ctx, env, r.sizes, metas, req.Source)
	}
	if keyed {
		var dirs []string
		for _, m := range metas {
			dirs = append(dirs, m.Dir)
		}
		if res, ok := lookupCheck(ctx, r, snap, dirs, key); ok {
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			return CheckResult{}, err
		}
		r.rec = &inputRec{in: map[string]string{}}
		snap.rec = r.rec
	}
	res := CheckResult{Package: metas[0].ID}
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return CheckResult{}, err
		}
		c := r.checkLocked(ctx, meta, src, true)
		if c.paused || ctx.Err() != nil {
			return CheckResult{}, errPaused // its errors may be wrong
		}
		var ds []diag
		for _, f := range meta.Files {
			ds = append(ds, c.diags[f]...)
		}
		if len(ds) == 0 {
			if err := ctx.Err(); err != nil {
				return CheckResult{}, err
			}
			// Analyzers run on packages that type check, as gopls's do.
			c.readFile = snap.readFile
			ds = append(ds, analyze(c)...)
			if c.analysisFailed && r.rec != nil {
				r.rec.fail()
			}
		}
		if meta.Error != "" && len(ds) == 0 && len(meta.Files) > 0 {
			ds = append(ds, diag{File: meta.Files[0], Msg: meta.Error, Source: "go list"})
		}
		for i := range ds {
			ds[i].Pkg = meta.ID
		}
		res.Diags = append(res.Diags, ds...)
	}
	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}
	// Kept only when every input was read whole and stayed the same in
	// the check.
	if keyed && !r.rec.incomplete {
		keepCheckEntry(key, r.rec.in, res)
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
// ServeCheck. Cancelling req.ctx stops the child process.
func ExecWorker(argv []string) func(CheckRequest) (CheckResult, error) {
	return func(req CheckRequest) (CheckResult, error) {
		ctx := req.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return CheckResult{}, err
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		setProcGroup(cmd)
		cmd.WaitDelay = 5 * time.Second
		in, _ := json.Marshal(req)
		cmd.Stdin = bytes.NewReader(in)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		cmd.Env = slices.Clone(req.Env)
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return CheckResult{}, ctx.Err()
			}
			return CheckResult{}, fmt.Errorf("%v: %s", err, errb.String())
		}
		var res CheckResult
		err := json.Unmarshal(out.Bytes(), &res)
		return res, err
	}
}
