package goplz

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dialRaw connects to a daemon socket and sends a handshake line.
func dialRaw(t *testing.T, sock string, hs string) net.Conn {
	t.Helper()
	var c net.Conn
	var err error
	for range 100 {
		if c, err = net.Dial("unix", sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte(hs + "\n")); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDaemonSessions(t *testing.T) {
	env := testEnv(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc Hello() string { return Other() }\n\nfunc Other() string { return \"\" }\n",
	})
	sdir, err := os.MkdirTemp("", "gl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sdir)
	sock := filepath.Join(sdir, "d.sock")
	done := make(chan error, 1)
	go func() { done <- ServeDaemon(DaemonConfig{Socket: sock, Idle: time.Second}) }()

	envJSON, _ := json.Marshal(env)
	session := func(hs string) (*client, net.Conn) {
		conn := dialRaw(t, sock, hs)
		c := &client{t: t, w: &writer{w: conn}, resp: map[string]chan *message{}, diags: map[string][]map[string]any{}, dch: make(chan struct{}, 100), gone: make(chan struct{})}
		go c.readLoop(conn)
		return c, conn
	}
	aFile := filepath.Join(dir, "a", "a.go")
	defAt := func(c *client) []location {
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		text, _ := os.ReadFile(aFile)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": string(text)}})
		var locs []location
		_ = json.Unmarshal(c.call("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": map[string]any{"line": 2, "character": 30}}), &locs)
		return locs
	}
	// A client that crashes mid-session (its connection drops).
	c1, conn1 := session(`{"v":1,"env":` + string(envJSON) + `}`)
	if locs := defAt(c1); len(locs) != 1 || locs[0].Range.Start != (lspPos{4, 5}) {
		t.Fatalf("session 1 definition: %+v", locs)
	}
	conn1.Close()
	// A newer forwarder: a higher version and fields this daemon does not know.
	c2, conn2 := session(`{"v":2,"env":` + string(envJSON) + `,"future":true}`)
	if locs := defAt(c2); len(locs) != 1 || locs[0].Range.Start != (lspPos{4, 5}) {
		t.Fatalf("session 2 definition: %+v", locs)
	}
	conn2.Close()
	// No clients: the daemon exits after its idle time.
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("daemon did not exit when idle")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
}
