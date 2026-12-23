package goplz

import (
	"io/fs"
	"path/filepath"
	"testing"
)

// TestCheckCacheBound: the entries on disk stay within checkCacheMax; the
// newest stays whatever its size.
func TestCheckCacheBound(t *testing.T) {
	checkCacheRoot = t.TempDir()
	old := checkCacheMax
	checkCacheMax = 1
	t.Cleanup(func() { checkCacheRoot, checkCacheMax = "", old })
	keys := []string{"aa01", "bb02", "cc03"}
	for _, k := range keys {
		keepCheckResult(k, CheckResult{Package: k})
	}
	dir, _ := checkCacheDir()
	var left []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left = append(left, filepath.Base(p))
		}
		return nil
	})
	if len(left) != 1 || left[0] != "cc03" {
		t.Errorf("entries after three writes over the bound: %v, want only the newest", left)
	}
	if res, ok := loadCheckResult("cc03"); !ok || res.Package != "cc03" {
		t.Errorf("the newest entry: %v %v", res, ok)
	}
	if _, ok := loadCheckResult("aa01"); ok {
		t.Errorf("a removed entry answered")
	}
}
