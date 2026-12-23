package goplz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// The worker process (goplz -check) runs once per check, so it keeps
// nothing in memory: a daemon ran 800 to 1100 checks an hour from source
// with nobody editing. A check result is now kept on disk, and a check
// whose inputs did not change answers from it with no type check.
//
// An entry has two parts, like a compiler's dependency file:
//   - its key, from what the request fixes: the goplz binary, the go env
//     that changes a build (as the go command reads it: the last of two
//     settings counts), the packages to check (ID, path, files, go
//     version, import map) and the packages with unsaved documents;
//   - the inputs that the check read, each with what it found: every file
//     (through one snapshot, so the check and the record see the same
//     bytes; unsaved documents are the content), the listing of each
//     package it loaded, and how it loaded it (an export file and its
//     bytes, or its source).
//
// A lookup takes the entry of the key and reads each input again, as a
// new check would: the same file through the snapshot, the listing, and
// the choice between export data and source. Any difference is a miss. A
// check that could not read a file (other than a missing one), or whose
// analyzers failed, keeps nothing.

// checkCacheVersion is the format of an entry; an entry of another version
// is not read. The directory name has it too.
const checkCacheVersion = 2

var (
	// checkCacheRoot, when set (tests), replaces the user cache directory.
	checkCacheRoot string
	// checkCacheMax bounds the bytes of the entries on disk: the least
	// recently used go first, and an entry larger than it is not written.
	// A var for tests.
	checkCacheMax int64 = 256 << 20
)

// checkCacheEntries bounds the number of entries.
const checkCacheEntries = 4096

// onTrimScan, when set (tests), runs after a trim has read the directory.
var onTrimScan func()

type checkEntry struct {
	V      int
	Key    string
	Inputs map[string]string // kind NUL path -> what the check found
	Res    *CheckResult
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

// loadCheckEntry returns the entry of key. A damaged entry, or one of
// another format or key, or without a result, answers nothing; it stays
// for a write to replace (removing it could remove a good replacement).
func loadCheckEntry(key string) (checkEntry, bool) {
	dir, ok := checkCacheDir()
	if !ok {
		return checkEntry{}, false
	}
	p := checkEntryPath(dir, key)
	b, err := os.ReadFile(p)
	if err != nil {
		return checkEntry{}, false
	}
	var e checkEntry
	if err := json.Unmarshal(b, &e); err != nil || e.V != checkCacheVersion || e.Key != key || e.Res == nil || e.Res.Package == "" {
		return checkEntry{}, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now) // recently used
	return e, true
}

// loadCheckResult is the result of the entry of key, without a check of
// its inputs (tests).
func loadCheckResult(key string) (CheckResult, bool) {
	e, ok := loadCheckEntry(key)
	if !ok {
		return CheckResult{}, false
	}
	return *e.Res, true
}

// keepCheckResult keeps res under key with no inputs (tests).
func keepCheckResult(key string, res CheckResult) {
	keepCheckEntry(key, nil, res)
}

// keepCheckEntry writes the entry of key (a whole file or none: a rename)
// and trims the directory. An entry larger than checkCacheMax is not
// written.
func keepCheckEntry(key string, inputs map[string]string, res CheckResult) {
	dir, ok := checkCacheDir()
	if !ok {
		return
	}
	b, err := json.Marshal(checkEntry{V: checkCacheVersion, Key: key, Inputs: inputs, Res: &res})
	if err != nil || int64(len(b)) > checkCacheMax {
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
// entries fit checkCacheMax and checkCacheEntries; keep, the newest,
// stays (it fits: keepCheckEntry wrote no larger one). An entry that
// another process removed meanwhile counts as removed, so that two trims
// at once remove no more than they must.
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
	n := len(es)
	if total <= checkCacheMax && n <= checkCacheEntries {
		return
	}
	slices.SortFunc(es, func(a, b ent) int { return a.at.Compare(b.at) })
	for _, e := range es {
		if total <= checkCacheMax && n <= checkCacheEntries {
			break
		}
		if e.path == keep {
			continue
		}
		if err := os.Remove(e.path); err == nil || errors.Is(err, fs.ErrNotExist) {
			total -= e.size
			n--
		}
	}
}

// binaryID names the goplz binary that checks: another build can report
// other diagnostics. A build with a revision and no local edits is named by
// it; others by the executable file.
var binaryID = sync.OnceValue(func() string {
	var b strings.Builder
	rev, modified := "", true
	if bi, ok := debug.ReadBuildInfo(); ok {
		b.WriteString(bi.Main.Version)
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
	}
	fmt.Fprintf(&b, " %s", rev)
	if rev == "" || modified {
		if exe, err := os.Executable(); err == nil {
			if fi, err := os.Stat(exe); err == nil {
				fmt.Fprintf(&b, " %s %d %d", exe, fi.Size(), fi.ModTime().UnixNano())
			}
		}
	}
	return b.String()
})

// buildEnvVars are the go env values that change a build, read with go env
// so that the defaults of the toolchain count too.
var buildEnvVars = []string{"GOROOT", "GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "CC", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_LDFLAGS", "GOEXPERIMENT", "GOAMD64", "GOARM", "GOARM64", "GO386"}

var buildEnvCache sync.Map // the exact environment -> go env output

func buildEnv(ctx context.Context, env []string) (string, bool) {
	k := strings.Join(env, "\x00") // in order: the last of two settings counts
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

// effectiveEnv is the GO, CGO_, PATH and HOME settings of env as a command
// reads them (the last of two counts), sorted.
func effectiveEnv(env []string) string {
	last := map[string]string{}
	for _, kv := range env {
		if strings.HasPrefix(kv, "GO") || strings.HasPrefix(kv, "CGO_") || strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "HOME=") {
			k, _, _ := strings.Cut(kv, "=")
			last[k] = kv
		}
	}
	return strings.Join(slices.Sorted(maps.Values(last)), "\x00")
}

// checkPreKey is the key of a check of metas: what the request fixes. The
// inputs that the check reads are in the entry (inputRec).
func checkPreKey(ctx context.Context, env []string, sizes types.Sizes, metas []*pkgMeta, source []string) (string, bool) {
	be, ok := buildEnv(ctx, env)
	if !ok {
		return "", false
	}
	h := sha256.New()
	fmt.Fprintf(h, "goplz check %d\x00%s\x00%s\x00%s\x00", checkCacheVersion, binaryID(), effectiveEnv(env), be)
	// The sizes that the checker uses (from the last GOARCH that is set,
	// while a go env reads the last one, also when it is empty).
	fmt.Fprintf(h, "sizes\x00%T %+v\x00", sizes, sizes)
	fmt.Fprintf(h, "source\x00%s\x00", strings.Join(slices.Sorted(slices.Values(source)), "\x00"))
	for _, m := range metas {
		fmt.Fprintf(h, "pkg\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00", m.ID, m.Path, m.Name, m.Dir, m.Root, m.GoVersion, m.Error)
		fmt.Fprintf(h, "%s\x00", strings.Join(m.Files, "\x00"))
		for _, k := range slices.Sorted(maps.Keys(m.ImportMap)) {
			fmt.Fprintf(h, "%s=%s\x00", k, m.ImportMap[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// inputRec records what a check read, for its cache entry.
type inputRec struct {
	mu         sync.Mutex
	in         map[string]string
	incomplete bool // a read failed, or an input changed in the check
}

func (x *inputRec) put(k, v string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if old, ok := x.in[k]; ok && old != v {
		x.incomplete = true
	}
	x.in[k] = v
}

func (x *inputRec) fail() {
	x.mu.Lock()
	x.incomplete = true
	x.mu.Unlock()
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func listingDigest(l listed) string {
	b, _ := json.Marshal(l)
	return digest(b)
}

// snapshot reads each file once for a check: the unsaved document, or the
// file on disk. The check, its analyzers and the record of its inputs see
// the same bytes.
type snapshot struct {
	mu       sync.Mutex
	overlays map[string]string
	files    map[string]snapFile
	rec      *inputRec // when set, reads are recorded
}

type snapFile struct {
	data  []byte
	state int // 0 read, 1 missing, 2 failed
}

func newSnapshot(overlays map[string]string) *snapshot {
	return &snapshot{overlays: overlays, files: map[string]snapFile{}}
}

func (s *snapshot) get(path string) snapFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.files[path]; ok {
		return f
	}
	var f snapFile
	if t, ok := s.overlays[path]; ok {
		f.data = []byte(t)
	} else if b, err := workerReadFile(path); err == nil {
		f.data = b
	} else if errors.Is(err, fs.ErrNotExist) {
		f.state = 1
	} else {
		f.state = 2
	}
	s.files[path] = f
	return f
}

// read is the sourceFunc of the check.
func (s *snapshot) read(path string) ([]byte, bool) {
	f := s.get(path)
	if s.rec != nil {
		switch f.state {
		case 0:
			s.rec.put("f\x00"+path, digest(f.data))
		case 1:
			s.rec.put("f\x00"+path, "-")
		default:
			s.rec.fail()
		}
	}
	return f.data, f.state == 0
}

// readFile is read for analyzers.
func (s *snapshot) readFile(path string) ([]byte, error) {
	b, ok := s.read(path)
	if !ok {
		return nil, fs.ErrNotExist
	}
	return b, nil
}

// lookupCheck returns the kept result of key if every input of its entry
// reads the same now: each file through snap, each listing in r (listed
// with dir if missing), and each choice between export data and source,
// as the loader of r makes it (realm.loadCtx).
func lookupCheck(ctx context.Context, r *realm, snap *snapshot, dirs []string, key string) (CheckResult, bool) {
	e, ok := loadCheckEntry(key)
	if !ok {
		return CheckResult{}, false
	}
	ctx, refused := refusalScope(ctx)
	// Each listing from the directory that the check listed it from, in
	// the order of the checked packages: a module decides which version
	// of an import it gets. A listing that the request gave has no
	// directory; it must be in the request again.
	from := map[string][]string{}
	for k, v := range e.Inputs {
		if kind, p, _ := strings.Cut(k, "\x00"); kind == "d" && v != "" {
			from[v] = append(from[v], p)
		}
	}
	order := slices.Clone(dirs)
	for _, d := range slices.Sorted(maps.Keys(from)) {
		if !slices.Contains(order, d) {
			order = append(order, d)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// The listings of a lookup that misses go: the check after it lists
	// as a cold check does (a module decides which copy of an import it
	// gets, and the entry's directories may no longer be right).
	exports, listedFrom := maps.Clone(r.exports), maps.Clone(r.listedFrom)
	hit := false
	defer func() {
		if !hit {
			r.exports, r.listedFrom = exports, listedFrom
		}
	}()
	for _, d := range order {
		if ps := from[d]; len(ps) > 0 {
			slices.Sort(ps)
			r.ensureUnlocked(ctx, d, ps)
		}
	}
	if refused() {
		return CheckResult{}, false
	}
	for k, v := range e.Inputs {
		kind, p, _ := strings.Cut(k, "\x00")
		l, listedOK := r.exports[p]
		exported := l.Export != "" && !r.fromSource[p]
		switch kind {
		case "f":
			f := snap.get(p)
			got := "-"
			if f.state == 2 {
				return CheckResult{}, false
			} else if f.state == 0 {
				got = digest(f.data)
			}
			if got != v {
				return CheckResult{}, false
			}
		case "l":
			if !listedOK || listingDigest(l) != v {
				return CheckResult{}, false
			}
		case "x":
			if !exported {
				return CheckResult{}, false
			}
			b, err := os.ReadFile(l.Export)
			if err != nil || digest(b) != v {
				return CheckResult{}, false
			}
		case "s":
			if exported {
				return CheckResult{}, false
			}
		case "d":
			if r.listedFrom[p] != v {
				return CheckResult{}, false
			}
		case "e":
			if l.Dir != "" {
				return CheckResult{}, false
			}
		default:
			return CheckResult{}, false
		}
	}
	hit = true
	return *e.Res, true
}
