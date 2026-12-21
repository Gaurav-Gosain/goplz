package goplz

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// segStore keeps segments on disk by content key, shared by every daemon
// and worker of the user.
//
// Writers write a temporary file in the same directory, fsync it and
// rename it over the final name, so a reader sees no segment or a whole
// one. The checksum in the header catches a segment torn by a crash
// before the rename's data reached the disk; such a segment is removed and
// rebuilt. The format version is in the directory name and the header.
//
// Mapped segments stay valid when another process trims or replaces their
// file: the mapping keeps the old inode.
type segStore struct {
	dir string
	max int64 // byte cap of the directory

	mu       sync.Mutex
	maps     map[string]*mapped // by key
	lastTrim time.Time
	// use is held for reading while a query reads mapped segments; unmap
	// takes it for writing.
	use sync.RWMutex
}

type mapped struct {
	g    *seg
	used time.Time
	heap bool // data is on the heap, not mapped
}

// maxMaps bounds the mapped segments of one daemon; it keeps far below the
// kernel's limit on mappings.
const maxMaps = 8192

func newSegStore(dir string) *segStore {
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			base = os.TempDir()
		}
		dir = filepath.Join(base, "goplz", fmt.Sprintf("seg-%d", segFormat))
	}
	return &segStore{dir: dir, max: 512 << 20, maps: map[string]*mapped{}}
}

func (s *segStore) path(key string) string { return filepath.Join(s.dir, key[:2], key+".seg") }

// get returns the segment of key, mapping its file on first use.
func (s *segStore) get(key string) (*seg, bool) {
	s.mu.Lock()
	if m := s.maps[key]; m != nil {
		m.used = time.Now()
		s.mu.Unlock()
		return m.g, true
	}
	s.mu.Unlock()
	p := s.path(key)
	data, heap, err := mapFile(p)
	if err != nil {
		return nil, false
	}
	g, err := openSegment(data)
	if err != nil {
		if !heap {
			unmapFile(data)
		}
		_ = os.Remove(p) // torn or foreign: rebuild it
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now) // the trim keeps recently used segments
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.maps[key]; m != nil {
		if !heap {
			unmapFile(data)
		}
		return m.g, true
	}
	s.maps[key] = &mapped{g: g, used: now, heap: heap}
	return g, true
}

// adopt keeps a segment that could not be written to disk on the heap.
func (s *segStore) adopt(key string, data []byte) (*seg, error) {
	g, err := openSegment(data)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.maps[key] = &mapped{g: g, used: time.Now(), heap: true}
	s.mu.Unlock()
	return g, nil
}

// put writes a segment atomically and durably.
func (s *segStore) put(key string, data []byte) error {
	p := s.path(key)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	tmp := filepath.Join(dir, ".tmp-"+hex.EncodeToString(rb[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write segment: %v %v %v", werr, serr, cerr)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// release runs when a query is done with the segments. When no other query
// holds use, it unmaps the least recently used segments above maxMaps and
// drops the pages of the others from the daemon (dropPages): a query that
// reads every segment, as workspace/symbol does, leaves tens of MB resident
// otherwise, and they add to the peak RSS while edits grow the heap.
func (s *segStore) release() {
	if !s.use.TryLock() {
		return
	}
	defer s.use.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.maps) > maxMaps {
		type e struct {
			k string
			t time.Time
		}
		var es []e
		for k, m := range s.maps {
			es = append(es, e{k, m.used})
		}
		sort.Slice(es, func(i, j int) bool { return es[i].t.Before(es[j].t) })
		for _, x := range es[:len(es)-maxMaps*3/4] {
			m := s.maps[x.k]
			if !m.heap {
				unmapFile(m.g.data)
			}
			delete(s.maps, x.k)
		}
	}
	for _, m := range s.maps {
		if !m.heap {
			dropPages(m.g.data)
		}
	}
}

// trim removes the least recently used segment files while the store is
// over its cap, at most once a minute. Segments used in the last ten
// minutes stay: a workspace that is open refers to them. Temporary files
// older than an hour are left by writers that died; they go too.
func (s *segStore) trim() {
	s.mu.Lock()
	if time.Since(s.lastTrim) < time.Minute {
		s.mu.Unlock()
		return
	}
	s.lastTrim = time.Now()
	s.mu.Unlock()
	type ent struct {
		path string
		size int64
		mt   time.Time
	}
	var ents []ent
	var total int64
	now := time.Now()
	_ = filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if len(d.Name()) > 5 && d.Name()[:5] == ".tmp-" {
			if now.Sub(fi.ModTime()) > time.Hour {
				_ = os.Remove(p)
			}
			return nil
		}
		ents = append(ents, ent{p, fi.Size(), fi.ModTime()})
		total += fi.Size()
		return nil
	})
	if total <= s.max {
		return
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].mt.Before(ents[j].mt) })
	for _, e := range ents {
		if total <= s.max*3/4 || now.Sub(e.mt) < 10*time.Minute {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
}
