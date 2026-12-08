package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

// compareCmd compares the answers that two servers gave to the same
// queries. Both files are the "out" files of a queries step. Definition,
// type definition, implementation and references compare the sets of
// locations; hover compares the first line of the first code block.
// Other methods are not compared.
func compareCmd(args []string) {
	if len(args) != 2 {
		usage()
	}
	a, err := readResults(args[0])
	if err == nil {
		var b map[string]string
		b, err = readResults(args[1])
		if err == nil {
			os.Exit(compare(a, b))
		}
	}
	fmt.Fprintln(os.Stderr, "lspbench:", err)
	os.Exit(1)
}

type resultLine struct {
	Q      query           `json:"q"`
	Result json.RawMessage `json:"result"`
}

func readResults(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var r resultLine
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		norm, ok := normalize(r.Q.Method, r.Result)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%s %s:%d:%d %s", r.Q.Method, r.Q.File, r.Q.Line+1, r.Q.Col+1, r.Q.Name)
		out[key] = norm
	}
	return out, sc.Err()
}

func normalize(method string, raw json.RawMessage) (string, bool) {
	switch method {
	case "textDocument/definition", "textDocument/typeDefinition", "textDocument/implementation", "textDocument/references":
		var locs []map[string]json.RawMessage
		if json.Unmarshal(raw, &locs) != nil {
			var one map[string]json.RawMessage
			if json.Unmarshal(raw, &one) != nil || one == nil {
				return "", true // null: no locations
			}
			locs = append(locs, one)
		}
		var keys []string
		for _, l := range locs {
			u, r := l["uri"], l["range"]
			if u == nil { // LocationLink
				u, r = l["targetUri"], l["targetSelectionRange"]
			}
			var rg struct {
				Start struct{ Line, Character int }
			}
			var us string
			json.Unmarshal(u, &us)
			json.Unmarshal(r, &rg)
			keys = append(keys, fmt.Sprintf("%s:%d:%d", us, rg.Start.Line+1, rg.Start.Character+1))
		}
		slices.Sort(keys)
		return strings.Join(slices.Compact(keys), " "), true
	case "textDocument/hover":
		var h struct {
			Contents struct{ Value string }
		}
		if json.Unmarshal(raw, &h) != nil {
			return "", true
		}
		v := h.Contents.Value
		if i := strings.Index(v, "```"); i >= 0 {
			v = v[i+3:]
			if j := strings.IndexByte(v, '\n'); j >= 0 {
				v = v[j+1:]
			}
		}
		line, _, _ := strings.Cut(v, "\n")
		return strings.TrimSpace(line), true
	}
	return "", false
}

// compare prints the queries whose answers differ and returns 1 if any do.
func compare(a, b map[string]string) int {
	var keys []string
	for k := range a {
		if _, ok := b[k]; ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	same := 0
	for _, k := range keys {
		if a[k] == b[k] {
			same++
			continue
		}
		fmt.Printf("differ: %s\n", short(k))
		printDiff(a[k], b[k])
	}
	fmt.Printf("%d of %d queries give the same answer\n", same, len(keys))
	if same != len(keys) {
		return 1
	}
	return 0
}

// printDiff prints what only a and only b answered: the locations of a
// location result (at most 5 of each), or both hover lines.
func printDiff(a, b string) {
	if !strings.HasPrefix(a, "file://") && !strings.HasPrefix(b, "file://") {
		fmt.Printf("  a: %s\n  b: %s\n", a, b)
		return
	}
	as, bs := strings.Fields(a), strings.Fields(b)
	for _, side := range []struct {
		name       string
		have, miss []string
	}{{"only a", as, bs}, {"only b", bs, as}} {
		var only []string
		for _, l := range side.have {
			if !slices.Contains(side.miss, l) {
				only = append(only, short(l))
			}
		}
		if len(only) == 0 {
			continue
		}
		more := ""
		if len(only) > 5 {
			more = fmt.Sprintf(" and %d more", len(only)-5)
			only = only[:5]
		}
		fmt.Printf("  %s (%d of %d): %s%s\n", side.name, len(only), len(side.have), strings.Join(only, " "), more)
	}
}

// short removes the file:// scheme and the workspace directory ($WS).
func short(s string) string {
	s = strings.ReplaceAll(s, "file://", "")
	if ws := os.Getenv("WS"); ws != "" {
		s = strings.ReplaceAll(s, ws+"/", "")
	}
	return s
}
