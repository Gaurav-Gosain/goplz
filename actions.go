package goplz

import "strings"

type codeAction struct {
	Title string `json:"title"`
	Kind  string `json:"kind"`
	Edit  struct {
		Changes map[string][]textEdit `json:"changes"`
	} `json:"edit"`
}

// wants reports whether the client asked for actions of kind (only is the
// context.only filter; empty means every kind).
func wants(only []string, kind string) bool {
	if len(only) == 0 {
		return true
	}
	for _, o := range only {
		if kind == o || strings.HasPrefix(kind, o+".") {
			return true
		}
	}
	return false
}

func (s *server) codeActions(uri, path string, only []string) (any, error) {
	out := []codeAction{}
	if wants(only, "source.organizeImports") {
		es, err := s.organizeImports(path)
		if err != nil {
			return nil, err
		}
		if len(es) > 0 {
			a := codeAction{Title: "Organize Imports", Kind: "source.organizeImports"}
			a.Edit.Changes = map[string][]textEdit{uri: es}
			out = append(out, a)
		}
	}
	return out, nil
}
