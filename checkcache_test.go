package goplz

import (
	"os"
	"strings"
	"testing"
	"time"
)

// cacheSetup gives the check cache its own directory and bound.
func cacheSetup(t *testing.T) string {
	t.Helper()
	old := checkCacheMax
	checkCacheRoot = t.TempDir()
	checkCacheMax = 1 << 30
	t.Cleanup(func() { checkCacheRoot, checkCacheMax = "", old })
	dir, _ := checkCacheDir()
	return dir
}

// keepAged writes an entry for each key, each older than the next.
func keepAged(t *testing.T, dir string, keys ...string) int64 {
	t.Helper()
	var size int64
	for i, k := range keys {
		keepCheckResult(k, CheckResult{Package: k})
		p := checkEntryPath(dir, k)
		at := time.Now().Add(time.Duration(i-len(keys)) * time.Minute)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		size = fi.Size()
	}
	return size
}

func present(dir string, keys ...string) []string {
	var got []string
	for _, k := range keys {
		if _, err := os.Stat(checkEntryPath(dir, k)); err == nil {
			got = append(got, k)
		}
	}
	return got
}

// TestCheckCacheHardBound: the entries never pass checkCacheMax. Two that
// fit exactly stay; a third makes the oldest go; one larger than the bound
// is not written and makes nothing go.
func TestCheckCacheHardBound(t *testing.T) {
	dir := cacheSetup(t)
	size := keepAged(t, dir, "aa01", "bb02")
	checkCacheMax = 2 * size
	keepCheckResult("cc03", CheckResult{Package: "cc03"})
	if got := present(dir, "aa01", "bb02", "cc03"); strings.Join(got, " ") != "bb02 cc03" {
		t.Errorf("three entries, room for two: %v, want bb02 cc03", got)
	}
	keepCheckResult("dd04", CheckResult{Package: strings.Repeat("x", int(checkCacheMax))})
	if got := present(dir, "bb02", "cc03", "dd04"); strings.Join(got, " ") != "bb02 cc03" {
		t.Errorf("an entry over the bound: %v, want bb02 cc03 and no dd04", got)
	}
}

// TestCheckCacheTrimRace: another process removes the oldest entry between
// the scan and the removals of a trim. The trim counts it as gone and
// removes no more than it must.
func TestCheckCacheTrimRace(t *testing.T) {
	dir := cacheSetup(t)
	size := keepAged(t, dir, "aa01", "bb02", "cc03")
	checkCacheMax = 2 * size
	onTrimScan = func() { _ = os.Remove(checkEntryPath(dir, "aa01")) }
	t.Cleanup(func() { onTrimScan = nil })
	keepCheckResult("dd04", CheckResult{Package: "dd04"})
	if got := present(dir, "bb02", "cc03", "dd04"); strings.Join(got, " ") != "cc03 dd04" {
		t.Errorf("after a trim that raced another: %v, want cc03 dd04", got)
	}
}
