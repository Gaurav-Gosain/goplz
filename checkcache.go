package goplz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"hash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The worker process (goplz -check) runs once per check, so it keeps
// nothing in memory: a daemon ran 800 to 1100 checks an hour from source
// with nobody editing. A check result is now kept on disk under a hash of
// every input of the check, and a check with the same hash answers from
// it with no type check.
//
// The inputs: the goplz binary, the go env that changes a build (go
// version, GOOS, GOARCH, GOFLAGS with its build tags, cgo settings, and
// every GO and CGO_ variable of the environment), and for each package
// checked its files with their contents (an unsaved document is the
// content), its go version and import map. For each dep, direct or not:
// its export file, which go list names by the build cache's action ID, so
// a new file comes with every change of the dep's source, flags or
// toolchain; a dep read from source (unsaved documents) gives its files
// with their contents instead. A dep with no export file makes the check
// one that is not kept.

// checkCacheVersion is the format of an entry; an entry of another version
// is not read. The directory name has it too.
const checkCacheVersion = 1

var (
	// checkCacheRoot, when set (tests), replaces the user cache directory.
	checkCacheRoot string
	// checkCacheMax bounds the bytes of the entries on disk; the least
	// recently used go first. A var for tests.
	checkCacheMax int64 = 256 << 20
)

// onTrimScan, when set (tests), runs after a trim has read the directory.
var onTrimScan func()

type checkEntry struct {
	V   int
	Key string
	Res CheckResult
}

func checkCacheDir() (string, bool) {
	base := checkCacheRoot
	if base == "" {
		b, err := os.UserCacheDir()
		if err != nil {
			return "", false
		}
		base = filepath.Join(b, "goplz")
	}
	return filepath.Join(base, fmt.Sprintf("check-%d", checkCacheVersion)), true
}

func checkEntryPath(dir, key string) string {
	return filepath.Join(dir, key[:2], key)
}

// loadCheckResult returns the kept result for key. A damaged entry, or one
// of another format or key, is removed and answers nothing.
func loadCheckResult(key string) (CheckResult, bool) {
	dir, ok := checkCacheDir()
	if !ok {
		return CheckResult{}, false
	}
	p := checkEntryPath(dir, key)
	b, err := os.ReadFile(p)
	if err != nil {
		return CheckResult{}, false
	}
	var e checkEntry
	if err := json.Unmarshal(b, &e); err != nil || e.V != checkCacheVersion || e.Key != key {
		_ = os.Remove(p)
		return CheckResult{}, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now) // recently used
	return e.Res, true
}

// keepCheckResult writes the entry for key (a whole file or none: a
// rename) and trims the directory to checkCacheMax.
func keepCheckResult(key string, res CheckResult) {
	dir, ok := checkCacheDir()
	if !ok {
		return
	}
	b, err := json.Marshal(checkEntry{V: checkCacheVersion, Key: key, Res: res})
	if err != nil {
		return
	}
	p := checkEntryPath(dir, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Rename(f.Name(), p) != nil {
		_ = os.Remove(f.Name())
		return
	}
	trimCheckCache(dir, p)
}

// trimCheckCache removes the least recently used entries until the
// entries fit checkCacheMax; keep, the newest, stays.
func trimCheckCache(dir, keep string) {
	type ent struct {
		path string
		size int64
		at   time.Time
	}
	var es []ent
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") && time.Since(fi.ModTime()) < time.Hour {
			return nil // another process writes it now
		}
		es = append(es, ent{p, fi.Size(), fi.ModTime()})
		total += fi.Size()
		return nil
	})
	if onTrimScan != nil {
		onTrimScan()
	}
	if total <= checkCacheMax {
		return
	}
	slices.SortFunc(es, func(a, b ent) int { return a.at.Compare(b.at) })
	for _, e := range es {
		if total <= checkCacheMax {
			break
		}
		if e.path == keep {
			continue
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
}

// binaryID names the goplz binary that checks: another build can report
// other diagnostics.
var binaryID = sync.OnceValue(func() string {
	var b strings.Builder
	if bi, ok := debug.ReadBuildInfo(); ok {
		b.WriteString(bi.Main.Version)
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" || s.Key == "vcs.modified" {
				fmt.Fprintf(&b, " %s=%s", s.Key, s.Value)
			}
		}
	}
	// A build with local edits or no revision: the executable itself.
	if exe, err := os.Executable(); err == nil {
		if fi, err := os.Stat(exe); err == nil {
			fmt.Fprintf(&b, " %s %d %d", exe, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
})

// buildEnvVars are the go env values that change a build, read with go env
// so that the defaults of the toolchain count too.
var buildEnvVars = []string{"GOROOT", "GOMODCACHE", "GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "CC", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_LDFLAGS", "GOEXPERIMENT", "GOAMD64", "GOARM", "GOARM64", "GO386"}

var buildEnvCache sync.Map // envKey -> go env output

func buildEnv(ctx context.Context, env []string) (string, bool) {
	k := envKey(env)
	if v, ok := buildEnvCache.Load(k); ok {
		return v.(string), true
	}
	out, err := goCmdCtx(ctx, env, "", append([]string{"env"}, buildEnvVars...)...)
	if err != nil {
		return "", false
	}
	buildEnvCache.Store(k, string(out))
	return string(out), true
}

// checkInputKey returns the input hash of a check of metas in r, with the
// sources of src; false: the check is not kept (a refused or failed go
// command, a dep with no export file). It lists the deps of metas in r,
// as the check would. The caller does not hold r.mu.
func checkInputKey(ctx context.Context, r *realm, env []string, metas []*pkgMeta, src sourceFunc) (string, bool) {
	ctx, refused := refusalScope(ctx)
	be, ok := buildEnv(ctx, env)
	if !ok {
		return "", false
	}
	h := sha256.New()
	fmt.Fprintf(h, "goplz check %d\x00%s\x00%s\x00%s\x00", checkCacheVersion, binaryID(), be, envKey(env))
	content := func(h hash.Hash, path string) {
		text, ok := src(path)
		if !ok {
			fmt.Fprintf(h, "%s\x00-\x00", path)
			return
		}
		fmt.Fprintf(h, "%s\x00%d\x00", path, len(text))
		h.Write(text)
	}
	var roots []string
	for _, meta := range metas {
		fmt.Fprintf(h, "pkg\x00%s\x00%s\x00%s\x00", meta.ID, meta.GoVersion, meta.Error)
		for _, k := range slices.Sorted(maps.Keys(meta.ImportMap)) {
			fmt.Fprintf(h, "%s=%s\x00", k, meta.ImportMap[k])
		}
		var imports []string
		for _, path := range meta.Files {
			content(h, path)
			// The disk copy too: analyzers read files from disk, also
			// under an unsaved document.
			if b, err := os.ReadFile(path); err == nil {
				fmt.Fprintf(h, "disk\x00%d\x00", len(b))
				h.Write(b)
			}
			text, ok := src(path)
			if !ok {
				continue
			}
			af, _ := parser.ParseFile(token.NewFileSet(), path, text, parser.ImportsOnly)
			if af == nil {
				continue
			}
			for _, is := range af.Imports {
				if p, err := strconv.Unquote(is.Path.Value); err == nil {
					if m, ok := meta.ImportMap[p]; ok {
						p = m
					}
					if i := strings.Index(p, " ["); i >= 0 {
						p = p[:i]
					}
					imports = append(imports, p)
				}
			}
		}
		slices.Sort(imports)
		imports = slices.Compact(imports)
		r.mu.Lock()
		r.ensureUnlocked(ctx, meta.Dir, imports)
		r.mu.Unlock()
		roots = append(roots, imports...)
	}
	if refused() {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	var deps []string
	for len(roots) > 0 {
		p := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if seen[p] || p == "unsafe" || p == "C" {
			continue
		}
		seen[p] = true
		l, ok := r.exports[p]
		if !ok {
			return "", false
		}
		deps = append(deps, p)
		roots = append(roots, l.Imports...)
	}
	slices.Sort(deps)
	// Read-only trees: the standard library of this GOROOT and GOVERSION,
	// and the module cache, whose directories name their versions.
	lines := strings.Split(be, "\n")
	var ro []string
	for _, d := range lines[:min(2, len(lines))] {
		if d = strings.TrimSpace(d); d != "" {
			ro = append(ro, filepath.Join(d, "src")+string(filepath.Separator), d+string(filepath.Separator))
		}
	}
	readOnly := func(dir string) bool {
		for _, p := range ro {
			if strings.HasPrefix(dir+string(filepath.Separator), p) {
				return true
			}
		}
		return false
	}
	disk := func(path string) ([]byte, bool) {
		b, err := os.ReadFile(path)
		return b, err == nil
	}
	for _, p := range deps {
		l := r.exports[p]
		fmt.Fprintf(h, "dep\x00%s\x00%s\x00%s\x00%s\x00", p, l.Name, l.Dir, l.Error)
		for _, k := range slices.Sorted(maps.Keys(l.ImportMap)) {
			fmt.Fprintf(h, "%s=%s\x00", k, l.ImportMap[k])
		}
		if readOnly(l.Dir) {
			// Its content is fixed by the path (and the toolchain above).
			fmt.Fprintf(h, "%s\x00", strings.Join(l.GoFiles, "\x00"))
			continue
		}
		// Every dep, direct or not, by its contents: a dep of a dep can
		// change the errors of the package with its own source the same.
		// A dep with unsaved documents is read with them, as the check
		// reads it; the others from disk, as their export data is built.
		read := disk
		if r.fromSource[p] {
			read = src
		}
		for _, f := range l.GoFiles {
			if !filepath.IsAbs(f) {
				f = filepath.Join(l.Dir, f)
			}
			text, ok := read(f)
			if !ok {
				return "", false
			}
			fmt.Fprintf(h, "%s\x00%d\x00", f, len(text))
			h.Write(text)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), true
}
