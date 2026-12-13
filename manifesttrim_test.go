package goplz

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Every workspace root and environment has its own manifest. A save
// removes the manifests that no daemon read or wrote in manifestMaxAge,
// stale temporary files and the directories of older formats; a load keeps
// its manifest young.
func TestManifestTrim(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	defer func(d time.Duration) { manifestMaxAge = d }(manifestMaxAge)
	manifestMaxAge = 24 * time.Hour
	lastManifestTrim.Store(0)
	defer lastManifestTrim.Store(0)

	keep := &manifest{Format: manifestFormat, Root: "/keep", Env: "e"}
	gone := &manifest{Format: manifestFormat, Root: "/gone", Env: "e"}
	for _, m := range []*manifest{keep, gone} {
		lastManifestTrim.Store(time.Now().UnixNano()) // no trim yet
		if err := m.save(); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(manifestPath("/keep", "e"))
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{manifestPath("/keep", "e"), manifestPath("/gone", "e")} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	tmp := filepath.Join(dir, "x.json.1.0x1.tmp")
	if err := os.WriteFile(tmp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, old, old); err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(dir)
	older, newer := filepath.Join(base, "manifest-1"), filepath.Join(base, "manifest-999")
	for _, d := range []string{older, newer} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if loadManifest("/keep", "e") == nil {
		t.Fatal("loadManifest of a saved manifest: nil")
	}
	lastManifestTrim.Store(0)
	other := &manifest{Format: manifestFormat, Root: "/other", Env: "e"}
	if err := other.save(); err != nil {
		t.Fatal(err)
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	for p, want := range map[string]bool{
		manifestPath("/keep", "e"):  true,  // read just now
		manifestPath("/other", "e"): true,  // written just now
		manifestPath("/gone", "e"):  false, // unused for two days
		tmp:                         false,
		older:                       false,
		newer:                       true,
	} {
		if got := exists(p); got != want {
			t.Errorf("%s: exists %v, want %v", filepath.Base(p), got, want)
		}
	}
}
