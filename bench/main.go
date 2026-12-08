// Command lspbench drives language servers over LSP from a JSON plan and
// logs timings, results and memory as JSON lines. It also summarizes those
// logs (report) and compares the answers of two servers (compare).
//
// Stdlib only. Memory steps read /proc and use ss(8), so they need Linux.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
)

var t0 = time.Now()
var logw *json.Encoder
var logmu sync.Mutex

func emit(m map[string]any) {
	logmu.Lock()
	defer logmu.Unlock()
	m["t"] = time.Since(t0).Seconds()
	logw.Encode(m)
}

type conn struct {
	name    string
	w       io.Writer
	wmu     sync.Mutex
	nextID  int
	mu      sync.Mutex
	pending map[int]chan *msg
	last    time.Time // last notification/progress activity
	active  map[string]bool
	diags   map[string]json.RawMessage
	ndiag   int
	pubs    map[string]int // publishes per URI
	dead    bool           // the server closed the connection
	cmd     *exec.Cmd
	root    string
}

type msg struct {
	ID     *json.RawMessage `json:"id,omitempty"`
	Method string           `json:"method,omitempty"`
	Params json.RawMessage  `json:"params,omitempty"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  json.RawMessage  `json:"error,omitempty"`
}

func newConn(name string, r io.Reader, w io.Writer) *conn {
	c := &conn{name: name, w: w, pending: map[int]chan *msg{}, active: map[string]bool{}, diags: map[string]json.RawMessage{}, last: time.Now()}
	go c.readLoop(bufio.NewReaderSize(r, 1<<20))
	return c
}

func (c *conn) send(v any) {
	b, _ := json.Marshal(v)
	c.wmu.Lock()
	fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n", len(b))
	c.w.Write(b)
	c.wmu.Unlock()
}

func (c *conn) readLoop(r *bufio.Reader) {
	for {
		n := -1
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				emit(map[string]any{"ev": "eof", "s": c.name, "err": err.Error()})
				c.mu.Lock()
				for _, ch := range c.pending {
					close(ch)
				}
				c.pending = map[int]chan *msg{}
				c.dead = true
				c.mu.Unlock()
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				n, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return
		}
		var m msg
		if err := json.Unmarshal(buf, &m); err != nil {
			continue
		}
		c.handle(&m)
	}
}

func (c *conn) handle(m *msg) {
	if m.Method == "" && m.ID != nil { // response
		id, _ := strconv.Atoi(string(*m.ID))
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
		return
	}
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
	if m.ID != nil { // server-to-client request
		var result any
		switch m.Method {
		case "workspace/configuration":
			var p struct{ Items []any }
			json.Unmarshal(m.Params, &p)
			arr := make([]any, len(p.Items))
			for i := range arr {
				arr[i] = map[string]any{}
			}
			result = arr
		}
		c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
		return
	}
	switch m.Method {
	case "$/progress":
		var p struct {
			Token any
			Value struct{ Kind, Title, Message string }
		}
		json.Unmarshal(m.Params, &p)
		tok := fmt.Sprint(p.Token)
		c.mu.Lock()
		switch p.Value.Kind {
		case "begin":
			c.active[tok] = true
			emit(map[string]any{"ev": "progress", "s": c.name, "kind": "begin", "title": p.Value.Title})
		case "end":
			delete(c.active, tok)
			emit(map[string]any{"ev": "progress", "s": c.name, "kind": "end", "msg": p.Value.Message})
		}
		c.mu.Unlock()
	case "textDocument/publishDiagnostics":
		var p struct {
			URI         string
			Diagnostics json.RawMessage
		}
		json.Unmarshal(m.Params, &p)
		c.mu.Lock()
		c.diags[p.URI] = p.Diagnostics
		c.ndiag++
		if c.pubs == nil {
			c.pubs = map[string]int{}
		}
		c.pubs[p.URI]++
		c.mu.Unlock()
	case "window/logMessage", "window/showMessage":
		var p struct {
			Type    int
			Message string
		}
		json.Unmarshal(m.Params, &p)
		if p.Type <= 2 {
			emit(map[string]any{"ev": "servermsg", "s": c.name, "type": p.Type, "msg": trunc(p.Message, 400)})
		}
	}
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func (c *conn) call(method string, params any, timeout time.Duration) (*msg, time.Duration, error) {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return nil, 0, fmt.Errorf("connection closed")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan *msg, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	start := time.Now()
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, time.Since(start), fmt.Errorf("connection closed")
		}
		if len(m.Error) > 0 {
			return m, time.Since(start), fmt.Errorf("%s", m.Error)
		}
		return m, time.Since(start), nil
	case <-time.After(timeout):
		return nil, timeout, fmt.Errorf("timeout")
	}
}

func (c *conn) notify(method string, params any) {
	c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// quiet waits until no progress is active and no message arrived for q.
// cpuTree returns the CPU ticks of pid with its reaped children and its
// live descendants.
func cpuTree(pid int) int64 {
	stat := func(p int) (ppid int, own, kids int64, ok bool) {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p))
		if err != nil {
			return 0, 0, 0, false
		}
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
		pp, _ := strconv.Atoi(f[1])
		u, _ := strconv.ParseInt(f[11], 10, 64)
		k, _ := strconv.ParseInt(f[12], 10, 64)
		cu, _ := strconv.ParseInt(f[13], 10, 64)
		ck, _ := strconv.ParseInt(f[14], 10, 64)
		return pp, u + k, cu + ck, true
	}
	ents, _ := os.ReadDir("/proc")
	children := map[int][]int{}
	for _, e := range ents {
		p, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if pp, _, _, ok := stat(p); ok {
			children[pp] = append(children[pp], p)
		}
	}
	var total int64
	var walk func(p int, top bool)
	walk = func(p int, top bool) {
		_, own, kids, ok := stat(p)
		if !ok {
			return
		}
		total += own
		if top {
			total += kids
		}
		for _, c := range children[p] {
			walk(c, false)
		}
	}
	walk(pid, true)
	return total
}

func cpuTicks(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return -1
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	u, _ := strconv.ParseInt(f[11], 10, 64)
	k, _ := strconv.ParseInt(f[12], 10, 64)
	return u + k
}

// quiet waits until no progress is active, no message arrived for q, and,
// when pid is set, the process used under 5% of one CPU over the last q.
func (c *conn) quiet(q, max time.Duration, minpub, pid int) (time.Duration, bool) {
	start := time.Now()
	type sample struct {
		t time.Time
		c int64
	}
	var hist []sample
	for {
		time.Sleep(100 * time.Millisecond)
		cpuIdle := true
		if pid > 0 {
			now := sample{time.Now(), cpuTicks(pid)}
			hist = append(hist, now)
			for len(hist) > 1 && now.t.Sub(hist[1].t) >= q {
				hist = hist[1:]
			}
			old := hist[0]
			cpuIdle = now.t.Sub(old.t) >= q-200*time.Millisecond && float64(now.c-old.c)/100 < 0.05*now.t.Sub(old.t).Seconds()
		}
		c.mu.Lock()
		idle := len(c.active) == 0 && time.Since(c.last) >= q && c.ndiag >= minpub && cpuIdle
		c.mu.Unlock()
		if idle {
			// Already quiet at the start: report 0, not a negative time.
			d := time.Since(start) - q
			if d < 0 {
				d = 0
			}
			return d, true
		}
		if time.Since(start) > max {
			return time.Since(start), false
		}
	}
}

func uri(p string) string { return "file://" + p }

type step struct {
	Op      string
	S       string
	Name    string
	Cmd     []string
	Env     []string
	Sock    string
	Root    string
	Files   []string
	Ms      int
	Max     int
	URL     string
	Out     string
	Pid     string
	Per     int
	Methods []string
	Queries string
	Repeat  int
	MinPub  int
}

var conns = map[string]*conn{}
var procs = map[string]*exec.Cmd{}

// resolvePid accepts a session or process name, a pid, or sock:GLOB: the
// process that listens on a unix socket that matches GLOB.
func resolvePid(name string) int {
	if !strings.HasPrefix(name, "sock:") {
		return pidOf(name)
	}
	pid := 0
	matches, _ := filepath.Glob(name[len("sock:"):])
	out, _ := exec.Command("ss", "-xlpn").Output()
	for _, l := range strings.Split(string(out), "\n") {
		for _, m := range matches {
			if strings.Contains(l, m) {
				if i := strings.Index(l, "pid="); i >= 0 {
					fmt.Sscanf(l[i+4:], "%d", &pid)
				}
			}
		}
	}
	return pid
}

func pidOf(name string) int {
	if c, ok := conns[name]; ok && c.cmd != nil {
		return c.cmd.Process.Pid
	}
	if p, ok := procs[name]; ok {
		return p.Process.Pid
	}
	n, _ := strconv.Atoi(name)
	return n
}

func procMem(pid int) map[string]any {
	out := map[string]any{"pid": pid}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		out["err"] = err.Error()
		return out
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			switch f[0] {
			case "VmRSS:", "VmHWM:", "VmSwap:", "RssAnon:", "RssFile:":
				kb, _ := strconv.Atoi(f[1])
				out[strings.TrimSuffix(f[0], ":")+"_MB"] = kb / 1024
			}
		}
	}
	return out
}

func startCmd(s step) (*exec.Cmd, io.ReadCloser, io.WriteCloser) {
	cmd := exec.Command(s.Cmd[0], s.Cmd[1:]...)
	cmd.Env = append(os.Environ(), s.Env...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if s.Root != "" {
		cmd.Dir = s.Root
	}
	var r io.ReadCloser
	var w io.WriteCloser
	if s.Op == "start" {
		r, _ = cmd.StdoutPipe()
		w, _ = cmd.StdinPipe()
	}
	if err := cmd.Start(); err != nil {
		emit(map[string]any{"ev": "fatal", "err": err.Error()})
		os.Exit(1)
	}
	return cmd, r, w
}

// Query generation: identifiers that are selector names or called functions.
type query struct {
	Method string `json:"method"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Col    int    `json:"col"` // UTF-16
	Name   string `json:"name"`
}

func genQueries(files []string, per int, methods []string) []query {
	var qs []query
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil && af == nil {
			continue
		}
		var ids []*ast.Ident
		ast.Inspect(af, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				ids = append(ids, n.Sel)
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok {
					ids = append(ids, id)
				}
			}
			return true
		})
		sort.Slice(ids, func(i, j int) bool { return ids[i].Pos() < ids[j].Pos() })
		lines := bytes.Split(src, []byte("\n"))
		step := 1
		if len(ids) > per && per > 0 {
			step = len(ids) / per
		}
		k := 0
		for i := 0; i < len(ids) && (per <= 0 || k < per); i += step {
			id := ids[i]
			p := fset.Position(id.Pos())
			ln := lines[p.Line-1]
			col := len(utf16.Encode([]rune(string(ln[:p.Column-1]))))
			for _, m := range methods {
				q := query{Method: m, File: f, Line: p.Line - 1, Col: col, Name: id.Name}
				if m == "textDocument/completion" {
					q.Col += len(utf16.Encode([]rune(id.Name)))
				}
				qs = append(qs, q)
			}
			k++
		}
	}
	return qs
}

func summarize(method string, raw json.RawMessage) (int, string) {
	// Count of items and a hash of a normalized form.
	var v any
	json.Unmarshal(raw, &v)
	n := 0
	switch x := v.(type) {
	case []any:
		n = len(x)
	case map[string]any:
		if items, ok := x["items"].([]any); ok {
			n = len(items)
		} else {
			n = 1
		}
	case nil:
		n = 0
	}
	h := sha256.Sum256(raw)
	return n, hex.EncodeToString(h[:6])
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		runCmd(os.Args[2:])
	case "report":
		reportCmd(os.Args[2:])
	case "compare":
		compareCmd(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: lspbench run -plan PLAN.json [-out LOG.jsonl]
       lspbench report LOG.jsonl...
       lspbench compare A-results.jsonl B-results.jsonl

run expands $VAR and ${VAR} in the plan from the environment.
`)
	os.Exit(2)
}

func runCmd(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	plan := fs.String("plan", "", "plan JSON file")
	out := fs.String("out", "", "JSON lines log (default stdout)")
	fs.Parse(args)
	if *plan == "" {
		usage()
	}
	var steps []step
	b, err := os.ReadFile(*plan)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lspbench:", err)
		os.Exit(1)
	}
	b = []byte(os.ExpandEnv(string(b)))
	if err := json.Unmarshal(b, &steps); err != nil {
		panic(err)
	}
	w := io.Writer(os.Stdout)
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		w = f
	}
	logw = json.NewEncoder(w)
	for _, s := range steps {
		switch s.Op {
		case "spawn": // background process, e.g. a daemon
			cmd, _, _ := startCmd(s)
			procs[s.Name] = cmd
			emit(map[string]any{"ev": "spawn", "name": s.Name, "pid": cmd.Process.Pid})
		case "start": // server over stdio
			cmd, r, wr := startCmd(s)
			c := newConn(s.Name, r, wr)
			c.cmd = cmd
			conns[s.Name] = c
			emit(map[string]any{"ev": "start", "s": s.Name, "pid": cmd.Process.Pid})
		case "dial":
			var nc net.Conn
			for i := 0; i < 100; i++ {
				nc, err = net.Dial("unix", s.Sock)
				if err == nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err != nil {
				emit(map[string]any{"ev": "fatal", "err": err.Error()})
				os.Exit(1)
			}
			conns[s.Name] = newConn(s.Name, nc, nc)
			emit(map[string]any{"ev": "dial", "s": s.Name})
		case "init":
			c := conns[s.S]
			c.root = s.Root
			params := map[string]any{
				"processId":        os.Getpid(),
				"rootUri":          uri(s.Root),
				"workspaceFolders": []any{map[string]any{"uri": uri(s.Root), "name": filepath.Base(s.Root)}},
				"capabilities": map[string]any{
					"window":    map[string]any{"workDoneProgress": true},
					"workspace": map[string]any{"configuration": true, "workspaceFolders": true},
					"textDocument": map[string]any{
						"hover":              map[string]any{"contentFormat": []string{"markdown", "plaintext"}},
						"documentSymbol":     map[string]any{"hierarchicalDocumentSymbolSupport": true},
						"publishDiagnostics": map[string]any{},
						"completion":         map[string]any{"completionItem": map[string]any{"snippetSupport": false}},
					},
				},
			}
			_, d, err := c.call("initialize", params, 10*time.Minute)
			c.notify("initialized", map[string]any{})
			emit(map[string]any{"ev": "init", "s": s.S, "ms": d.Milliseconds(), "err": fmt.Sprint(err)})
		case "open":
			c := conns[s.S]
			for _, f := range s.Files {
				p := f
				if !filepath.IsAbs(p) {
					p = filepath.Join(c.root, f)
				}
				src, err := os.ReadFile(p)
				if err != nil {
					emit(map[string]any{"ev": "openerr", "file": p, "err": err.Error()})
					continue
				}
				c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri(p), "languageId": "go", "version": 1, "text": string(src)}})
			}
			emit(map[string]any{"ev": "open", "s": s.S, "n": len(s.Files)})
		case "quiet":
			c := conns[s.S]
			q, max := s.Ms, s.Max
			if q == 0 {
				q = 2000
			}
			if max == 0 {
				max = 600000
			}
			d, ok := c.quiet(time.Duration(q)*time.Millisecond, time.Duration(max)*time.Millisecond, s.MinPub, resolvePid(s.Pid))
			c.mu.Lock()
			nd, nf := 0, 0
			for _, raw := range c.diags {
				var arr []any
				json.Unmarshal(raw, &arr)
				if len(arr) > 0 {
					nf++
					nd += len(arr)
				}
			}
			c.mu.Unlock()
			emit(map[string]any{"ev": "quiet", "s": s.S, "ms": d.Milliseconds(), "ok": ok, "diag_files": nf, "diags": nd, "publishes": c.ndiag})
			// Each diagnostic published so far, so two servers can be compared.
			c.mu.Lock()
			for u, raw := range c.diags {
				var arr []struct {
					Range struct {
						Start struct{ Line int }
					}
					Severity int
					Source   string
					Message  string
				}
				json.Unmarshal(raw, &arr)
				for _, x := range arr {
					emit(map[string]any{"ev": "diag", "s": s.S, "file": strings.TrimPrefix(u, "file://"), "line": x.Range.Start.Line + 1, "severity": x.Severity, "source": x.Source, "msg": trunc(x.Message, 200)})
				}
			}
			c.mu.Unlock()
		case "queries":
			c := conns[s.S]
			var files []string
			for _, f := range s.Files {
				if !filepath.IsAbs(f) {
					f = filepath.Join(c.root, f)
				}
				files = append(files, f)
			}
			qs := genQueries(files, s.Per, s.Methods)
			rep := max(s.Repeat, 1)
			var rf *os.File
			if s.Out != "" {
				rf, _ = os.Create(s.Out)
			}
			for r := 0; r < rep; r++ {
				for _, q := range qs {
					var params any
					td := map[string]any{"uri": uri(q.File)}
					pos := map[string]any{"line": q.Line, "character": q.Col}
					switch q.Method {
					case "textDocument/documentSymbol":
						params = map[string]any{"textDocument": td}
					case "workspace/symbol":
						params = map[string]any{"query": q.Name}
					case "textDocument/references":
						params = map[string]any{"textDocument": td, "position": pos, "context": map[string]any{"includeDeclaration": true}}
					case "textDocument/rename":
						params = map[string]any{"textDocument": td, "position": pos, "newName": q.Name + "Renamed"}
					default:
						params = map[string]any{"textDocument": td, "position": pos}
					}
					m, d, err := c.call(q.Method, params, 2*time.Minute)
					rec := map[string]any{"ev": "q", "s": s.S, "rep": r, "m": q.Method, "file": q.File, "line": q.Line, "col": q.Col, "name": q.Name, "us": d.Microseconds()}
					if err != nil {
						rec["err"] = trunc(err.Error(), 200)
					} else {
						n, h := summarize(q.Method, m.Result)
						rec["n"], rec["h"] = n, h
						if rf != nil && r == 0 {
							json.NewEncoder(rf).Encode(map[string]any{"q": q, "result": m.Result})
						}
					}
					emit(rec)
				}
			}
			if rf != nil {
				rf.Close()
			}
		case "heap":
			resp, err := http.Get(s.URL)
			if err != nil {
				emit(map[string]any{"ev": "heap", "err": err.Error()})
				continue
			}
			f, _ := os.Create(s.Out)
			n, _ := io.Copy(f, resp.Body)
			resp.Body.Close()
			f.Close()
			emit(map[string]any{"ev": "heap", "out": s.Out, "bytes": n})
		case "keys":
			// Edits that each append a comment line to a file, as typing
			// does; per edit: the time to the next publish for the file and
			// the CPU of the server's process tree until it is idle again.
			c := conns[s.S]
			p := s.Files[0]
			if !filepath.IsAbs(p) {
				p = filepath.Join(c.root, p)
			}
			src, _ := os.ReadFile(p)
			text := string(src)
			pid := resolvePid(s.Pid)
			n := max(s.Repeat, 1)
			for i := range n {
				text += fmt.Sprintf("// edit %d\n", i)
				c.mu.Lock()
				before := c.pubs[uri(p)]
				c.mu.Unlock()
				cpu0 := cpuTree(pid)
				t0 := time.Now()
				c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri(p), "version": 2 + i},
					"contentChanges": []any{map[string]any{"text": text}}})
				var diagMs int64 = -1
				last := cpu0
				stable := 0
				for time.Since(t0) < 30*time.Second {
					time.Sleep(20 * time.Millisecond)
					c.mu.Lock()
					got := c.pubs[uri(p)] > before
					c.mu.Unlock()
					if got && diagMs < 0 {
						diagMs = time.Since(t0).Milliseconds()
					}
					now := cpuTree(pid)
					if now == last {
						stable++
					} else {
						stable = 0
					}
					last = now
					// Idle: no CPU tick for 500 ms after the publish (or
					// after 3 s without one).
					if stable >= 25 && (diagMs >= 0 || time.Since(t0) > 3*time.Second) {
						break
					}
				}
				emit(map[string]any{"ev": "key", "s": s.S, "file": p, "i": i, "diag_ms": diagMs, "cpu_ms": (last - cpu0) * 10, "wall_ms": time.Since(t0).Milliseconds()})
			}
		case "sigedit":
			// A signature change: add a first parameter to func Name in
			// Files[0] (open), then measure, for each of Files[1:] (callers in
			// other files, open or not), the time until a published
			// diagnostic names the call; then undo the edit and measure the
			// time until those diagnostics are gone.
			c := conns[s.S]
			abs := func(p string) string {
				if !filepath.IsAbs(p) {
					return filepath.Join(c.root, p)
				}
				return p
			}
			p := abs(s.Files[0])
			// The edited file's first publish: the daemon has loaded its package.
			for t0 := time.Now(); time.Since(t0) < 5*time.Minute; time.Sleep(50 * time.Millisecond) {
				c.mu.Lock()
				n := c.pubs[uri(p)]
				c.mu.Unlock()
				if n > 0 {
					break
				}
			}
			src, _ := os.ReadFile(p)
			orig := string(src)
			decl := "func " + s.Name + "("
			if !strings.Contains(orig, decl) {
				emit(map[string]any{"ev": "sigedit", "err": "no " + decl})
				break
			}
			edited := strings.Replace(orig, decl, decl+"sigeditX int, ", 1)
			mention := func(u string) bool {
				c.mu.Lock()
				d := string(c.diags[u])
				c.mu.Unlock()
				return strings.Contains(d, s.Name)
			}
			wait := func(want bool) map[string]int64 {
				t0 := time.Now()
				got := map[string]int64{}
				for time.Since(t0) < 30*time.Second && len(got) < len(s.Files)-1 {
					time.Sleep(10 * time.Millisecond)
					for _, f := range s.Files[1:] {
						if _, ok := got[f]; !ok && mention(uri(abs(f))) == want {
							got[f] = time.Since(t0).Milliseconds()
						}
					}
				}
				for _, f := range s.Files[1:] {
					if _, ok := got[f]; !ok {
						got[f] = -1
					}
				}
				return got
			}
			c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri(p), "version": 1000},
				"contentChanges": []any{map[string]any{"text": edited}}})
			emit(map[string]any{"ev": "sigedit", "s": s.S, "phase": "break", "ms": wait(true)})
			c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri(p), "version": 1001},
				"contentChanges": []any{map[string]any{"text": orig}}})
			emit(map[string]any{"ev": "sigedit", "s": s.S, "phase": "undo", "ms": wait(false)})
		case "mem":
			pid := resolvePid(s.Pid)
			m := procMem(pid)
			m["ev"], m["name"] = "mem", s.Pid
			if s.Name != "" {
				m["label"] = s.Name
			}
			emit(m)
		case "dumpdiags":
			c := conns[s.S]
			c.mu.Lock()
			f, _ := os.Create(s.Out)
			json.NewEncoder(f).Encode(c.diags)
			f.Close()
			c.mu.Unlock()
			emit(map[string]any{"ev": "dumpdiags", "s": s.S, "out": s.Out})
		case "sleep":
			time.Sleep(time.Duration(s.Ms) * time.Millisecond)
		case "close":
			c := conns[s.S]
			c.call("shutdown", nil, 30*time.Second)
			c.notify("exit", nil)
			if c.cmd != nil {
				done := make(chan struct{})
				go func() { c.cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
				}
			}
			emit(map[string]any{"ev": "close", "s": s.S})
		case "heapsig":
			// SIGUSR1 to a process that writes a heap profile on it.
			pid := resolvePid(s.Pid)
			if pid > 0 {
				syscall.Kill(pid, syscall.SIGUSR1)
				time.Sleep(2 * time.Second)
			}
			emit(map[string]any{"ev": "heapsig", "pid": pid, "name": s.Name})
		case "kill":
			if p, ok := procs[s.Name]; ok {
				syscall.Kill(-p.Process.Pid, syscall.SIGTERM)
				time.Sleep(2 * time.Second)
				syscall.Kill(-p.Process.Pid, syscall.SIGKILL)
				p.Wait()
			}
			emit(map[string]any{"ev": "kill", "name": s.Name})
		default:
			emit(map[string]any{"ev": "badop", "op": s.Op})
		}
	}
	// Kill anything left.
	for _, c := range conns {
		if c.cmd != nil && c.cmd.ProcessState == nil {
			syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	for _, p := range procs {
		if p.ProcessState == nil {
			syscall.Kill(-p.Process.Pid, syscall.SIGKILL)
		}
	}
}
