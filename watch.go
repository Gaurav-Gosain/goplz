package goplz

import (
	"crypto/sha256"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// One change on disk reaches every session of a daemon as its own
// didChangeWatchedFiles, each at its own time. Each event dropped the
// shared realm, also when the session had already moved to a realm made
// after the change: twelve sessions rebuilt a cold realm after every edit
// of another agent. Each event also made every workspace graph stale,
// those of other roots too.
//
// Now the daemon keeps, per realm key and file, the state of the file at
// the last event that it acted on (a hash of the content) and when. An event acts again unless each of its files has the
// kept state and the shared realm of now was made after that event and
// after the last change of the file (its change time, which no tool can
// set back): only then did the realm read the file as it is. An event for
// a file that is gone, is a symbolic link, is not a regular one, has no
// change time or is too large to hash always acts. The decision and the drops happen
// under one lock: a later event of the same change returns only once the
// first one has dropped the realm and the graphs.

// watchMemory is how long a kept state stays.
const watchMemory = 10 * time.Minute

// maxWatchHash is the largest file whose content is hashed; an event for
// a larger one always acts.
const maxWatchHash = 4 << 20

// watchStamp is what an event handler reads of a file.
type watchStamp struct {
	state string
	ctime time.Time // zero where the system does not tell it
	other bool      // not a regular file, or unreadable: always a change
}

type watchState struct {
	state string
	at    time.Time
}

// watchStampOf reads the stamp of the file at path. It opens only a regular
// file, without blocking, and reads at most maxWatchHash bytes of it.
func watchStampOf(path string) watchStamp {
	if li, err := os.Lstat(path); err == nil && li.Mode()&os.ModeSymlink != 0 {
		// A link: the stamp of its target tells nothing of where the link
		// went in between (back to a target of an earlier event).
		return watchStamp{other: true}
	}
	fi, err := os.Stat(path)
	if err != nil {
		// Gone, or not readable: no change time tells whether a realm of
		// now read the file before or after the change (a file made
		// again and deleted again reads gone at both late events).
		return watchStamp{other: true}
	}
	ct := changeTime(fi)
	if !fi.Mode().IsRegular() || ct.IsZero() || fi.Size() > maxWatchHash {
		// Not a regular file, no change time on this system, or too large
		// to hash (a size and a time that a tool can set back).
		return watchStamp{other: true, ctime: ct}
	}
	f, err := openNoBlock(path)
	if err != nil {
		return watchStamp{other: true, ctime: ct}
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxWatchHash+1)); err != nil {
		return watchStamp{other: true, ctime: ct}
	}
	return watchStamp{state: string(h.Sum(nil)), ctime: ct}
}

// actOnChange acts on a watch event of the session for the files in
// stamps (none: the event named no file), once per change: it marks stale
// the shared realm of the session's root and the workspace graphs that the
// files touch, and reports whether it did.
func (s *server) actOnChange(stamps map[string]watchStamp) bool {
	sh := s.cfg.Shared
	rk := envKey(s.cfg.Env) + "\x00" + s.wsRoot
	sh.watchMu.Lock()
	defer sh.watchMu.Unlock()
	sh.mu.Lock()
	if sh.watched == nil {
		sh.watched = map[string]watchState{}
	}
	now := time.Now()
	for k, w := range sh.watched {
		if now.Sub(w.at) > watchMemory {
			delete(sh.watched, k)
		}
	}
	r := sh.realms[rk]
	cur := r
	if cur != nil && cur.isStale() {
		cur = nil // no realm of now: the next one reads the files as they are
	}
	act := len(stamps) == 0
	// For a duplicate event: a graph made before this may hold an older
	// read of the files. Graphs have their own age, apart from the realm.
	var before time.Time
	for p, st := range stamps {
		w, ok := sh.watched[rk+"\x00"+p]
		if !ok || st.other || w.state != st.state {
			act = true
			continue
		}
		if cur != nil && (!cur.born.After(w.at) || !cur.born.After(st.ctime)) {
			act = true // the realm of now may hold an older read of the file
		}
		for _, t := range []time.Time{w.at, st.ctime} {
			if t.After(before) {
				before = t
			}
		}
	}
	if act {
		if r != nil {
			r.stale.Store(true)
		}
		for p, st := range stamps {
			if !st.other {
				sh.watched[rk+"\x00"+p] = watchState{st.state, now}
			}
		}
	}
	sh.mu.Unlock()
	switch {
	case act && len(stamps) == 0:
		s.staleGraphs()
	case act:
		s.staleGraphsOf(slices.Sorted(maps.Keys(stamps)), time.Time{})
	default:
		s.staleGraphsOf(slices.Sorted(maps.Keys(stamps)), before)
	}
	return act
}

// staleGraphsOf marks stale the workspace graphs that the changes in paths
// touch: a path in the graph's root, a file of the graph, or a file in the
// directory of one of its packages (a new file). A nonzero before keeps
// the graphs made after it: they read the files as they are.
func (s *server) staleGraphsOf(paths []string, before time.Time) {
	si := s.index()
	si.gen.Add(1)
	si.mu.Lock()
	defer si.mu.Unlock()
	for _, e := range si.graphs {
		if !e.stale && e.g != nil && (before.IsZero() || !e.born.After(before)) && touches(e.g, paths) {
			e.stale = true
		}
	}
}

func touches(g *graph, paths []string) bool {
	var dirs map[string]bool
	for _, p := range paths {
		if g.root != "" && (p == g.root || strings.HasPrefix(p, g.root+string(filepath.Separator))) {
			return true
		}
		if len(g.byFile[p]) > 0 {
			return true
		}
		if dirs == nil {
			dirs = map[string]bool{}
			for _, w := range g.pkgs {
				if w.meta != nil {
					dirs[w.meta.Dir] = true
				}
			}
		}
		if dirs[filepath.Dir(p)] {
			return true
		}
	}
	return false
}
