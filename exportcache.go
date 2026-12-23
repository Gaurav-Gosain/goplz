package goplz

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/gcexportdata"
)

// The export cache holds the export data of packages that goplz checked
// from source, so that the next start reads them without a type check and
// without a compile. go list -export compiles every package that the build
// cache lacks; on a cold build cache that takes minutes on a big module.
// goplz lists without -export and checks those packages from source once.
//
// An entry is a file named by the source key of its package: the go
// command, the build environment, the files of the package (name, size,
// modification time) and the keys of its imports. A change to any of them
// gives a new key; the old entry ages out. The cache has a size cap and
// trims whole entries, oldest first.

const exportCacheFormat = 1

// exportCacheMax is the size cap of the export cache in bytes.
var exportCacheMax int64 = 1 << 30

var lastExportTrim atomic.Int64

// exportCacheRoot, when set, replaces the cache directory (tests).
var exportCacheRoot string

func exportCacheDir() string {
	if exportCacheRoot != "" {
		return exportCacheRoot
	}
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "goplz", fmt.Sprintf("export-%d", exportCacheFormat))
}

func exportCachePath(key string) string {
	return filepath.Join(exportCacheDir(), key[:2], key+".x")
}

// buildEnvKey hashes what changes the export data of every package: the go
// command and the build environment.
func buildEnvKey(env []string) string {
	h := sha256.New()
	g := goBinary()
	fmt.Fprintf(h, "go %s %d\x00", g, stampOf(g))
	for _, k := range []string{"GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOAMD64", "GOARM64", "GOARM", "GO386"} {
		for i := len(env) - 1; i >= 0; i-- {
			if v, ok := strings.CutPrefix(env[i], k+"="); ok {
				fmt.Fprintf(h, "%s=%s\x00", k, v)
				break
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// cacheable reports whether r reads and writes the export cache for path:
// only a shared realm without overlay, for a package that it does not read
// from source on purpose.
func (r *realm) cacheable(path string) bool {
	return r.base == nil && r.overlay == "" && !r.fromSource[path] && r.src == nil
}

// srcKey returns the source key of path, or "" when it has none (an error,
// a missing file, or an import without a key). The caller holds r.mu.
func (r *realm) srcKey(path string) string {
	if r.srcKeys == nil {
		r.srcKeys = map[string]string{}
		r.envKey = buildEnvKey(r.env)
	}
	if k, ok := r.srcKeys[path]; ok {
		return k
	}
	r.srcKeys[path] = "" // an import cycle has no key
	l, ok := r.exports[path]
	if !ok || l.Dir == "" || l.Error != "" || len(l.GoFiles) == 0 {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "goplz export %d\x00%s\x00%s\x00%s\x00", exportCacheFormat, r.envKey, path, l.Name)
	for _, f := range l.GoFiles {
		p := filepath.Join(l.Dir, f)
		fi, err := os.Stat(p)
		if err != nil {
			return ""
		}
		fmt.Fprintf(h, "f %s %d %d\x00", p, fi.Size(), fi.ModTime().UnixNano())
	}
	for _, q := range l.Imports {
		if q == "unsafe" || q == "C" {
			fmt.Fprintf(h, "i %s\x00", q)
			continue
		}
		k := r.srcKey(q)
		if k == "" {
			return ""
		}
		fmt.Fprintf(h, "i %s %s\x00", q, k)
	}
	k := hex.EncodeToString(h.Sum(nil)[:16])
	r.srcKeys[path] = k
	return k
}

// cachedExport returns the export cache entry of path, or "".
func (r *realm) cachedExport(path string) string {
	k := r.srcKey(path)
	if k == "" {
		return ""
	}
	f := exportCachePath(k)
	if _, err := os.Stat(f); err != nil {
		return ""
	}
	now := time.Now()
	_ = os.Chtimes(f, now, now) // the trim removes the oldest entries first
	return f
}

// writeExport writes the export data of p to the cache entry of path and
// returns the entry, or "".
func (r *realm) writeExport(path string, p *types.Package) string {
	k := r.srcKey(path)
	if k == "" {
		return ""
	}
	return writeExportKey(k, r.fset, p)
}

// writeExportKey writes the export data of p to the cache entry of key and
// returns the entry, or "". It touches no realm state: workers call it in
// parallel.
func writeExportKey(k string, fset *token.FileSet, p *types.Package) string {
	var buf bytes.Buffer
	if err := gcexportdata.Write(&buf, fset, p); err != nil {
		return ""
	}
	f := exportCachePath(k)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return ""
	}
	tmp := f + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	if err := os.Rename(tmp, f); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	trimExports(exportCacheDir())
	return f
}

// exportReader returns a reader of the export data in f: the archive of
// go list -export, or a file that writeExport wrote.
func exportReader(f io.Reader) (io.Reader, error) {
	br := bufio.NewReader(f)
	head, _ := br.Peek(8)
	if bytes.HasPrefix(head, []byte("!<arch>")) || bytes.HasPrefix(head, []byte("go objec")) {
		return gcexportdata.NewReader(br) //lint:ignore SA1019 needed for Go 1.27 export files
	}
	return br, nil
}

// trimExports keeps the export cache under exportCacheMax: it removes whole
// entries, the least recently used first, and old temporary files. It runs
// at most once an hour.
func trimExports(dir string) {
	now := time.Now()
	last := lastExportTrim.Load()
	if now.UnixNano()-last < int64(time.Hour) || !lastExportTrim.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	type ent struct {
		path  string
		size  int64
		mtime int64
	}
	var ents []ent
	var total int64
	subs, _ := os.ReadDir(dir)
	for _, s := range subs {
		if !s.IsDir() {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(dir, s.Name()))
		for _, e := range files {
			fi, err := e.Info()
			if err != nil || e.IsDir() {
				continue
			}
			p := filepath.Join(dir, s.Name(), e.Name())
			if strings.HasSuffix(e.Name(), ".tmp") {
				if now.Sub(fi.ModTime()) > time.Hour {
					_ = os.Remove(p)
				}
				continue
			}
			ents = append(ents, ent{p, fi.Size(), fi.ModTime().UnixNano()})
			total += fi.Size()
		}
	}
	if total <= exportCacheMax {
		return
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].mtime < ents[j].mtime })
	for _, e := range ents {
		if total <= exportCacheMax*3/4 {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
}
