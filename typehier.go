package goplz

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"golang.org/x/tools/go/types/objectpath"
)

// typeItem is a type hierarchy item. Data holds the object key of the type
// and the file the hierarchy started from, whose graph answers the
// supertypes and subtypes requests.
type typeItem struct {
	Name           string       `json:"name"`
	Kind           int          `json:"kind"`
	Detail         string       `json:"detail,omitempty"`
	URI            string       `json:"uri"`
	Range          lspRange     `json:"range"`
	SelectionRange lspRange     `json:"selectionRange"`
	Data           typeItemData `json:"data"`
}

type typeItemData struct {
	Key  string `json:"key"`
	Path string `json:"path"`
}

// prepareTypeHierarchy returns the item of the named type at pos, as
// gopls does: the range and the selection range are the name.
func (s *server) prepareTypeHierarchy(path string, pos lspPos) (any, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil {
		return nil, err
	}
	tn, ok := obj.(*types.TypeName)
	if !ok || tn.Pkg() == nil {
		return nil, fmt.Errorf("not a type name")
	}
	named, ok := types.Unalias(tn.Type()).(*types.Named)
	if !ok {
		return nil, fmt.Errorf("not a type name")
	}
	tn = named.Obj()
	var enc objectpath.Encoder
	k := objKey(&enc, tn)
	if k == "" {
		return nil, fmt.Errorf("not a type name")
	}
	p, ok := s.position(c, tn)
	if !ok {
		return nil, nil
	}
	loc, ok := s.locationOf(p, tn.Name())
	if !ok {
		return nil, nil
	}
	kind := skClass
	if types.IsInterface(named) {
		kind = skInterface
	}
	return []typeItem{{Name: tn.Name(), Kind: kind, Detail: tn.Pkg().Path(), URI: loc.URI, Range: loc.Range, SelectionRange: loc.Range, Data: typeItemData{k, path}}}, nil
}

// typeRelations returns the supertypes (the interfaces the item's type
// implements) or the subtypes (the types that implement the item's
// interface) from the type records of the indexes of every package of the
// graph. As gopls, it leaves out the type itself and empty interfaces,
// and it returns null when there are none.
func (s *server) typeRelations(it typeItem, super bool) (any, error) {
	if it.Data.Key == "" || it.Data.Path == "" {
		return nil, nil
	}
	g, err := s.graphFor(it.Data.Path)
	if err != nil {
		return nil, err
	}
	defer s.reading()()
	ids := make([]string, 0, len(g.pkgs))
	for id := range g.pkgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	idxs, err := s.indexes(g, ids, false)
	// The method set of the type, from its own record.
	var want methodReq
	iface := false
	for _, sg := range idxs {
		for i := range sg.n[secTypes] {
			if tr := sg.typ(i); string(tr.Key) == it.Data.Key {
				want, iface = methodReq{}, tr.Iface
				for j := range tr.n {
					name, sig, _ := tr.method(j)
					want[string(name)] = string(sig)
				}
				break
			}
		}
		if want != nil {
			break
		}
	}
	if want == nil || !super && !iface {
		return nil, err
	}
	var out []typeItem
	seen := map[string]bool{}
	b := newLocs(s)
	for _, sg := range idxs {
		for i := range sg.n[secTypes] {
			tr := sg.typ(i)
			k := string(tr.Key)
			if k == it.Data.Key || seen[k] || tr.Iface && tr.n == 0 {
				continue
			}
			if super && !(tr.Iface && coveredBy(tr, want)) || !super && !covers(tr, want) {
				continue
			}
			sp := strings.LastIndexByte(k, ' ')
			if sp < 0 {
				continue
			}
			n := len(b.out)
			if r, ok := sg.decl(k); ok {
				b.addRef(sg, r)
			} else {
				// Packages checked without their syntax (the standard
				// library, modules) keep no declaring reference: find the
				// name in the declarations of their files.
				s.typeDeclFromSource(g, k[:sp], k[sp+1:], b)
			}
			seen[k] = true
			if len(b.out) == n {
				continue
			}
			loc := b.out[n]
			kind := skClass
			if tr.Iface {
				kind = skInterface
			}
			out = append(out, typeItem{Name: k[sp+1:], Kind: kind, Detail: k[:sp], URI: loc.URI, Range: loc.Range, SelectionRange: loc.Range, Data: typeItemData{k, it.Data.Path}})
		}
	}
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("the type hierarchy is incomplete: %v", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].URI != out[j].URI {
			return out[i].URI < out[j].URI
		}
		return out[i].Range.Start.Line < out[j].Range.Start.Line
	})
	return out, nil
}

// typeDeclFromSource adds the position of the type declaration name in
// package path, read from the declarations of the package files.
func (s *server) typeDeclFromSource(g *graph, path, name string, b *locBuilder) {
	for _, id := range g.byPath[path] {
		w := g.pkgs[id]
		if w == nil {
			continue
		}
		for _, f := range w.meta.Files {
			af := s.parseDecls(f)
			if af == nil {
				continue
			}
			for _, d := range af.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, sp := range gd.Specs {
					if ts := sp.(*ast.TypeSpec); ts.Name.Name == name {
						p := s.pfset.PositionFor(ts.Name.Pos(), false)
						b.add(f, p.Line-1, p.Column-1, len(name))
						return
					}
				}
			}
		}
	}
}
