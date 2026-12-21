//go:build linux

package goplz

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

// residentKB returns the Rss of the mapping that starts at the first byte
// of data, from /proc/self/smaps.
func residentKB(t *testing.T, data []byte) int {
	t.Helper()
	start := fmt.Sprintf("%x-", uintptr(unsafe.Pointer(&data[0])))
	f, err := os.Open("/proc/self/smaps")
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, start) {
			in = true
			continue
		}
		if in && strings.HasPrefix(l, "Rss:") {
			kb, _ := strconv.Atoi(strings.Fields(l)[1])
			return kb
		}
	}
	t.Fatalf("no mapping at %s", start)
	return 0
}

// TestReleaseDropsSegmentPages: a query that reads mapped segments leaves
// their pages resident in the daemon (RssFile), and they count in its peak
// RSS while later edits grow the heap. When the last reader is done, the
// store drops them from the daemon; the page cache keeps them, so the next
// query maps them again without reading the disk.
func TestReleaseDropsSegmentPages(t *testing.T) {
	idx := sampleIndex("/w/a")
	for i := range 60000 {
		idx.Syms = append(idx.Syms, symRec{Name: "Symbol" + strconv.Itoa(i), Container: "example.com/m/a", Kind: skFunction, F: 0, L: i, C: 1, U: 1})
	}
	data := encodeSegment(idx, "/w/a")
	st := newSegStore(t.TempDir())
	if err := st.put("ab12", data); err != nil {
		t.Fatal(err)
	}
	st.use.RLock()
	g, ok := st.get("ab12")
	if !ok {
		t.Fatal("no segment")
	}
	if st.maps["ab12"].heap {
		t.Skip("segment not mapped")
	}
	sum := 0
	for _, b := range g.data {
		sum += int(b)
	}
	_ = sum
	if kb := residentKB(t, g.data); kb < len(g.data)/1024/2 {
		t.Fatalf("after a read %d kB of %d kB resident: the test reads too little", kb, len(g.data)/1024)
	}
	st.use.RUnlock()
	st.release()
	if kb := residentKB(t, g.data); kb > 64 {
		t.Errorf("after release %d kB of the segment (%d kB) stay resident, want none", kb, len(g.data)/1024)
	}
	// The segment stays valid: a later read sees the same bytes.
	if g2, ok := st.get("ab12"); !ok || g2 != g || g2.n[secSyms] != len(idx.Syms) {
		t.Errorf("segment not readable after release")
	}
}
