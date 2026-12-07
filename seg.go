package golsp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"path/filepath"
	"sort"
	"strings"
)

// A segment is the index of one package in a flat, position-independent
// binary form. It is written once, never changed, and read in place: the
// daemon maps segment files and answers queries from the mapped pages
// without decoding them into the heap.
//
// Layout, all integers little endian:
//
//	header (32 bytes): magic "GLSPSEG\x00", format u32, 0 u32,
//	                   body length u64, CRC-32C of the body u32, 0 u32
//	body: a table of 7 sections, each (offset u32, count u32) from the
//	      start of the body, then the sections:
//	  strings  bytes
//	  files    count x (str off u32, len u32)  names relative to the package directory
//	  keys     count x (str off u32, len u32, first ref u32, refs u32)  sorted by key
//	  refs     count x (file, line, col, ucol u32, len u16, ulen u16, flags u32)
//	  types    count x (key off, len, flags, file, line, col, ucol, first method, methods u32)
//	  methods  count x (name off, len, sig off, len, key off, len u32)
//	  syms     count x (name off, len, container off, len, kind, file, line, col, ucol u32)
//
// Columns are bytes (col) and UTF-16 units (ucol, ulen), so a query writes
// LSP ranges without reading source.
const (
	segFormat   = 1
	segMagic    = "GLSPSEG\x00"
	segHeader   = 32
	segSections = 7
	refSize     = 24
	keySize     = 16
	typeSize    = 36
	methodSize  = 24
	symSize     = 36
)

const (
	secStrings = iota
	secFiles
	secKeys
	secRefs
	secTypes
	secMethods
	secSyms
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// encodeSegment writes idx as a segment. Files under dir are stored
// relative to it, so worktrees with the same package share segments.
func encodeSegment(idx *Index, dir string) []byte {
	var str bytes.Buffer
	strs := map[string][2]uint32{}
	s := func(v string) [2]uint32 {
		if r, ok := strs[v]; ok {
			return r
		}
		r := [2]uint32{uint32(str.Len()), uint32(len(v))}
		str.WriteString(v)
		strs[v] = r
		return r
	}
	le := binary.LittleEndian
	var files, keysB, refs, types, methods, syms []byte
	u32 := func(b []byte, vs ...uint32) []byte {
		for _, v := range vs {
			b = le.AppendUint32(b, v)
		}
		return b
	}
	for _, f := range idx.Files {
		if dir != "" {
			if r, err := filepath.Rel(dir, f); err == nil && !strings.HasPrefix(r, "..") {
				f = r
			}
		}
		x := s(f)
		files = u32(files, x[0], x[1])
	}
	ks := make([]string, 0, len(idx.Refs))
	for k := range idx.Refs {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	nrefs := uint32(0)
	for _, k := range ks {
		rs := idx.Refs[k]
		x := s(k)
		keysB = u32(keysB, x[0], x[1], nrefs, uint32(len(rs)))
		for _, r := range rs {
			flags := uint32(0)
			if r.D {
				flags = 1
			}
			refs = u32(refs, uint32(r.F), uint32(r.L), uint32(r.C), uint32(r.U))
			refs = le.AppendUint16(refs, uint16(r.N))
			refs = le.AppendUint16(refs, uint16(r.UN))
			refs = u32(refs, flags)
			nrefs++
		}
	}
	nm := uint32(0)
	for _, t := range idx.Types {
		x := s(t.Key)
		flags := uint32(0)
		if t.Iface {
			flags = 1
		}
		types = u32(types, x[0], x[1], flags, uint32(int32(t.F)), uint32(t.L), uint32(t.C), uint32(t.U), nm, uint32(len(t.Methods)))
		for _, m := range t.Methods {
			a, b, c := s(m.Name), s(m.Sig), s(m.Key)
			methods = u32(methods, a[0], a[1], b[0], b[1], c[0], c[1])
			nm++
		}
	}
	for _, r := range idx.Syms {
		a, b := s(r.Name), s(r.Container)
		syms = u32(syms, a[0], a[1], b[0], b[1], uint32(r.Kind), uint32(r.F), uint32(r.L), uint32(r.C), uint32(r.U))
	}
	secs := [][]byte{str.Bytes(), files, keysB, refs, types, methods, syms}
	counts := []int{str.Len(), len(idx.Files), len(ks), int(nrefs), len(idx.Types), int(nm), len(idx.Syms)}
	body := make([]byte, segSections*8)
	for i, sec := range secs {
		for len(body)%4 != 0 {
			body = append(body, 0)
		}
		le.PutUint32(body[i*8:], uint32(len(body)))
		le.PutUint32(body[i*8+4:], uint32(counts[i]))
		body = append(body, sec...)
	}
	out := make([]byte, segHeader, segHeader+len(body))
	copy(out, segMagic)
	le.PutUint32(out[8:], segFormat)
	le.PutUint64(out[16:], uint64(len(body)))
	le.PutUint32(out[24:], crc32.Checksum(body, castagnoli))
	return append(out, body...)
}

// seg reads a segment in place.
type seg struct {
	data []byte // the whole segment; mapped or on the heap
	sec  [segSections][]byte
	n    [segSections]int
}

var errBadSegment = errors.New("bad segment")

// openSegment checks the header, the format and the checksum of data. A
// segment of another format or a torn one is an error, never misread.
func openSegment(data []byte) (*seg, error) {
	le := binary.LittleEndian
	if len(data) < segHeader || string(data[:8]) != segMagic || le.Uint32(data[8:]) != segFormat {
		return nil, errBadSegment
	}
	n := le.Uint64(data[16:])
	if n != uint64(len(data)-segHeader) || n < segSections*8 {
		return nil, errBadSegment
	}
	body := data[segHeader:]
	if crc32.Checksum(body, castagnoli) != le.Uint32(data[24:]) {
		return nil, errBadSegment
	}
	sg := &seg{data: data}
	sizes := [segSections]int{1, 8, keySize, refSize, typeSize, methodSize, symSize}
	for i := range segSections {
		off := int(le.Uint32(body[i*8:]))
		cnt := int(le.Uint32(body[i*8+4:]))
		end := off + cnt*sizes[i]
		if off > len(body) || end > len(body) || end < off {
			return nil, errBadSegment
		}
		sg.sec[i] = body[off:end]
		sg.n[i] = cnt
	}
	return sg, nil
}

func (g *seg) u32(sec, i, field int, size int) uint32 {
	return binary.LittleEndian.Uint32(g.sec[sec][i*size+field*4:])
}

func (g *seg) str(off, n uint32) string {
	return string(g.sec[secStrings][off : off+n])
}

func (g *seg) strBytes(off, n uint32) []byte {
	return g.sec[secStrings][off : off+n]
}

// pkgSeg is a segment as one package variant of one workspace sees it:
// the same segment serves every worktree, each with its own directory.
type pkgSeg struct {
	*seg
	dir string
}

// file returns the absolute path of file i.
func (g pkgSeg) file(i int) string {
	if i < 0 || i >= g.n[secFiles] {
		return ""
	}
	f := g.str(g.u32(secFiles, i, 0, 8), g.u32(secFiles, i, 1, 8))
	if !filepath.IsAbs(f) {
		f = filepath.Join(g.dir, f)
	}
	return f
}

// segRef is one reference read from a segment.
type segRef struct {
	F, L, C, U, N, UN int
	D                 bool
}

func (g *seg) ref(i int) segRef {
	b := g.sec[secRefs][i*refSize:]
	le := binary.LittleEndian
	return segRef{F: int(le.Uint32(b)), L: int(le.Uint32(b[4:])), C: int(le.Uint32(b[8:])), U: int(le.Uint32(b[12:])),
		N: int(le.Uint16(b[16:])), UN: int(le.Uint16(b[18:])), D: le.Uint32(b[20:])&1 != 0}
}

// refs returns the range of references to key: a binary search over the
// sorted key table.
func (g *seg) refs(key string) (first, n int) {
	kb := []byte(key)
	lo, hi := 0, g.n[secKeys]
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if bytes.Compare(g.strBytes(g.u32(secKeys, m, 0, keySize), g.u32(secKeys, m, 1, keySize)), kb) < 0 {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo < g.n[secKeys] && bytes.Equal(g.strBytes(g.u32(secKeys, lo, 0, keySize), g.u32(secKeys, lo, 1, keySize)), kb) {
		return int(g.u32(secKeys, lo, 2, keySize)), int(g.u32(secKeys, lo, 3, keySize))
	}
	return 0, 0
}

// decl returns the declaring reference of key.
func (g *seg) decl(key string) (segRef, bool) {
	first, n := g.refs(key)
	for i := first; i < first+n; i++ {
		if r := g.ref(i); r.D {
			return r, true
		}
	}
	return segRef{}, false
}

// segType is a named type read from a segment; its methods stay in place.
type segType struct {
	g        *seg
	Key      []byte
	Iface    bool
	F        int
	first, n int
}

func (g *seg) typ(i int) segType {
	return segType{g: g, Key: g.strBytes(g.u32(secTypes, i, 0, typeSize), g.u32(secTypes, i, 1, typeSize)),
		Iface: g.u32(secTypes, i, 2, typeSize)&1 != 0, F: int(int32(g.u32(secTypes, i, 3, typeSize))),
		first: int(g.u32(secTypes, i, 7, typeSize)), n: int(g.u32(secTypes, i, 8, typeSize))}
}

// method returns the name, signature and key of method j of t.
func (t segType) method(j int) (name, sig, key []byte) {
	g, i := t.g, t.first+j
	return g.strBytes(g.u32(secMethods, i, 0, methodSize), g.u32(secMethods, i, 1, methodSize)),
		g.strBytes(g.u32(secMethods, i, 2, methodSize), g.u32(secMethods, i, 3, methodSize)),
		g.strBytes(g.u32(secMethods, i, 4, methodSize), g.u32(secMethods, i, 5, methodSize))
}

// segSym is a workspace symbol read from a segment.
type segSym struct {
	Name, Container  []byte
	Kind, F, L, C, U int
}

func (g *seg) sym(i int) segSym {
	return segSym{Name: g.strBytes(g.u32(secSyms, i, 0, symSize), g.u32(secSyms, i, 1, symSize)),
		Container: g.strBytes(g.u32(secSyms, i, 2, symSize), g.u32(secSyms, i, 3, symSize)),
		Kind:      int(g.u32(secSyms, i, 4, symSize)), F: int(g.u32(secSyms, i, 5, symSize)),
		L: int(g.u32(secSyms, i, 6, symSize)), C: int(g.u32(secSyms, i, 7, symSize)), U: int(g.u32(secSyms, i, 8, symSize))}
}
