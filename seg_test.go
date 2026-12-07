package golsp

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func sampleIndex(dir string) *Index {
	return &Index{
		Package: "example.com/m/a",
		Files:   []string{filepath.Join(dir, "a.go"), "/elsewhere/z.go"},
		Refs: map[string][]ref{
			"example.com/m/a T": {{F: 0, L: 3, C: 5, N: 1, U: 5, UN: 1, D: true}, {F: 1, L: 9, C: 4, N: 1, U: 2, UN: 1}},
			"example.com/m/a F": {{F: 0, L: 7, C: 5, N: 1, U: 5, UN: 1, D: true}},
		},
		Types: []typeRec{{Key: "example.com/m/a T", F: 0, L: 3, C: 5, U: 5, Methods: []methodRec{{Name: "M", Sig: "func()", Key: "example.com/m/a T.M"}}}},
		Syms:  []symRec{{Name: "T", Container: "example.com/m/a", Kind: skStruct, F: 0, L: 3, C: 5, U: 5}},
	}
}

func TestSegmentRoundTrip(t *testing.T) {
	data := encodeSegment(sampleIndex("/w1/a"), "/w1/a")
	g, err := openSegment(data)
	if err != nil {
		t.Fatal(err)
	}
	// Another worktree reads the same segment with its own directory.
	for _, dir := range []string{"/w1/a", "/w2/a"} {
		ps := pkgSeg{g, dir}
		first, n := ps.refs("example.com/m/a T")
		if n != 2 {
			t.Fatalf("refs of T: %d", n)
		}
		r := ps.ref(first + 1)
		if ps.file(r.F) != "/elsewhere/z.go" || r.L != 9 || r.U != 2 || r.D {
			t.Errorf("second ref of T: %+v in %s", r, ps.file(r.F))
		}
		d, ok := ps.decl("example.com/m/a T")
		if !ok || ps.file(d.F) != filepath.Join(dir, "a.go") || d.L != 3 {
			t.Errorf("decl of T in %s: %+v %v", dir, d, ok)
		}
	}
	if _, n := g.refs("example.com/m/a X"); n != 0 {
		t.Errorf("refs of a missing key: %d", n)
	}
	ty := g.typ(0)
	name, sig, key := ty.method(0)
	if string(ty.Key) != "example.com/m/a T" || string(name) != "M" || string(sig) != "func()" || string(key) != "example.com/m/a T.M" {
		t.Errorf("type: %s %s %s %s", ty.Key, name, sig, key)
	}
	if s := g.sym(0); string(s.Name) != "T" || s.Kind != skStruct || s.U != 5 {
		t.Errorf("sym: %+v", s)
	}
}

func TestFillUTF16(t *testing.T) {
	// "é" is 2 bytes and 1 UTF-16 unit; "𝔾" is 4 bytes and 2 units.
	text := "package a\n\nvar é, 𝔾x = 1, 2 // T\n"
	idx := &Index{Files: []string{"/a.go"}, Refs: map[string][]ref{
		"k": {{F: 0, L: 2, C: 8, N: 5}}, // 𝔾x: byte column 8
	}, Syms: []symRec{{Name: "é", F: 0, L: 2, C: 4}}}
	fillUTF16(idx, func(string) ([]byte, bool) { return []byte(text), true })
	if r := idx.Refs["k"][0]; r.U != 7 || r.UN != 3 {
		t.Errorf("𝔾x: ucol %d ulen %d, want 7 and 3", r.U, r.UN)
	}
	if s := idx.Syms[0]; s.U != 4 {
		t.Errorf("é: ucol %d, want 4", s.U)
	}
}

func TestSegmentRejects(t *testing.T) {
	good := encodeSegment(sampleIndex("/w"), "/w")
	for name, mutate := range map[string]func([]byte) []byte{
		"torn":       func(b []byte) []byte { return b[:len(b)-7] },
		"flipped":    func(b []byte) []byte { b[len(b)-3] ^= 0x40; return b },
		"new format": func(b []byte) []byte { binary.LittleEndian.PutUint32(b[8:], segFormat+1); return b },
		"magic":      func(b []byte) []byte { b[0] = 'X'; return b },
		"empty":      func(b []byte) []byte { return nil },
	} {
		if _, err := openSegment(mutate(bytes.Clone(good))); err == nil {
			t.Errorf("%s: a bad segment was read", name)
		}
	}
}

func TestSegStore(t *testing.T) {
	dir := t.TempDir()
	st := newSegStore(dir)
	key := "ab12"
	data := encodeSegment(sampleIndex("/w"), "/w")
	if err := st.put(key, data); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.get(key); !ok {
		t.Fatal("no segment after put")
	}

	// A torn file on disk is removed, and a fresh store reads it as missing.
	torn := newSegStore(dir)
	_ = os.MkdirAll(filepath.Dir(torn.path("cd34")), 0o755)
	if err := os.WriteFile(torn.path("cd34"), data[:len(data)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := torn.get("cd34"); ok {
		t.Error("a torn segment was read")
	}
	if _, err := os.Stat(torn.path("cd34")); !os.IsNotExist(err) {
		t.Error("the torn segment is still on disk")
	}

	// Writers and readers at once: a reader sees no segment or a whole one.
	var wg sync.WaitGroup
	stop := time.Now().Add(300 * time.Millisecond)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ws := newSegStore(dir)
			for i := 0; time.Now().Before(stop); i++ {
				if err := ws.put("ee99", data); err != nil {
					t.Errorf("writer %d: %v", w, err)
					return
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				b, err := os.ReadFile(filepath.Join(dir, "ee", "ee99.seg"))
				if err != nil {
					continue
				}
				if _, err := openSegment(b); err != nil {
					t.Errorf("a reader saw a partial segment (%d bytes)", len(b))
					return
				}
			}
		}()
	}
	wg.Wait()

	// The trim keeps the store under its cap and keeps recent segments.
	small := newSegStore(dir)
	small.max = int64(len(data)) * 2
	old := time.Now().Add(-time.Hour)
	for _, k := range []string{"f001", "f002", "f003", "f004"} {
		if err := small.put(k, data); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(small.path(k), old, old)
	}
	small.trim()
	var total int64
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	if total > small.max {
		t.Errorf("store holds %d bytes, cap %d", total, small.max)
	}
	if _, err := os.Stat(small.path("ab12")); err != nil {
		t.Error("the trim removed a recently used segment")
	}
}
