package goplz

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The daemon serves every client of one user and one goplz binary. A
// client connects to its unix socket and sends one handshake line, then
// speaks LSP. The handshake is a JSON object; fields that a daemon does not
// know are ignored, so forwarders and daemons of other versions still talk.
type handshake struct {
	V   int      `json:"v"`
	Env []string `json:"env"`
}

const handshakeVersion = 1

// maxSocketPath is the longest unix socket path that every supported
// system accepts.
const maxSocketPath = 103

// SocketDir returns the directory of the daemon sockets, private to the
// user.
func SocketDir() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, fmt.Sprintf("goplz-%d", os.Getuid()))
	// A unix socket path holds at most 104 bytes on macOS (108 on Linux):
	// "/lsp-" + 16 hex + ".sock" must fit after dir.
	if len(dir)+len("/lsp-0123456789abcdef.sock") > maxSocketPath {
		dir = filepath.Join("/tmp", fmt.Sprintf("goplz-%d", os.Getuid()))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o700)
}

// BinaryHash returns a short hash of the content of the executable at
// path. It is memoized in dir by path, size, modification time and inode.
func BinaryHash(dir, path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	var ino uint64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	sig := fmt.Sprintf("%s %d %d %d", path, fi.Size(), fi.ModTime().UnixNano(), ino)
	memo := filepath.Join(dir, "hash-"+shortHash(sig))
	if b, err := os.ReadFile(memo); err == nil {
		if s, h, ok := strings.Cut(strings.TrimSpace(string(b)), "\t"); ok && s == sig {
			return h, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hw := sha256.New()
	if _, err := io.Copy(hw, f); err != nil {
		return "", err
	}
	h := hex.EncodeToString(hw.Sum(nil))[:16]
	_ = os.WriteFile(memo, []byte(sig+"\t"+h+"\n"), 0o600)
	return h, nil
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// DaemonConfig sets up a daemon.
type DaemonConfig struct {
	Socket string
	// Idle is how long the daemon waits without clients before it exits.
	Idle time.Duration
	// Worker runs whole-package checks (see Config.Worker).
	Worker func(CheckRequest) (CheckResult, error)
	// Indexer computes package indexes (see Config.Indexer).
	Indexer func(IndexRequest) ([]*Index, error)
	Log     func(format string, args ...any)
}

// ServeDaemon listens on the socket and serves clients until it has had
// none for cfg.Idle. Another live daemon on the socket makes it return at
// once; a stale socket file is replaced.
func ServeDaemon(cfg DaemonConfig) error {
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if c, err := net.Dial("unix", cfg.Socket); err == nil {
		c.Close()
		return nil // another daemon serves this socket
	}
	_ = os.Remove(cfg.Socket)
	ln, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		return err
	}
	defer os.Remove(cfg.Socket)
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(256 << 20)
	if p := os.Getenv("GOPLZ_HEAP"); p != "" {
		heapOnSignal(p, cfg.Log)
	}
	shared := NewShared()
	var mu sync.Mutex
	active := 0
	last := time.Now()
	go func() {
		for tick := 1; ; tick++ {
			time.Sleep(time.Second)
			mu.Lock()
			idle := active == 0 && time.Since(last) > cfg.Idle
			mu.Unlock()
			if tick%60 == 0 {
				checks, realms, graphs := shared.dropIdle(checkIdle), shared.dropIdleRealms(realmIdle), shared.idx.dropIdleGraphs(graphIdle)
				if checks || realms || graphs {
					debug.FreeOSMemory()
				}
			}
			if idle {
				cfg.Log("idle for %v: exiting", cfg.Idle)
				ln.Close()
				return
			}
		}
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				saves.Wait()
				return nil
			}
			return err
		}
		mu.Lock()
		active++
		mu.Unlock()
		go func() {
			defer func() {
				conn.Close()
				mu.Lock()
				active--
				last = time.Now()
				mu.Unlock()
			}()
			if err := serveConn(conn, cfg, shared); err != nil {
				cfg.Log("session: %v", err)
			}
		}()
	}
}

func serveConn(conn net.Conn, cfg DaemonConfig, shared *Shared) (err error) {
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("panic: %v\n%s", e, debug.Stack())
		}
	}()
	br := bufio.NewReaderSize(conn, 1<<16)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return err
	}
	var hs handshake
	if err := json.Unmarshal(line, &hs); err != nil {
		return fmt.Errorf("bad handshake: %v", err)
	}
	if hs.V < 1 {
		return fmt.Errorf("handshake version %d", hs.V)
	}
	env := hs.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	return Serve(Config{Env: env, Log: cfg.Log, Worker: cfg.Worker, Indexer: cfg.Indexer, NoMemoryLimit: true, Shared: shared}, br, conn)
}

// Dial connects to the daemon of exe, starting one with start if none
// answers, and sends the handshake.
func Dial(exe string, env []string, start func(socket, log string) error) (net.Conn, error) {
	dir, err := SocketDir()
	if err != nil {
		return nil, err
	}
	h, err := BinaryHash(dir, exe)
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "lsp-"+h+".sock")
	conn, err := net.Dial("unix", sock)
	if err != nil {
		if err := start(sock, filepath.Join(dir, "lsp-"+h+".log")); err != nil {
			return nil, err
		}
		for range 200 {
			if conn, err = net.Dial("unix", sock); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			return nil, fmt.Errorf("daemon did not start on %s: %v", sock, err)
		}
	}
	b, _ := json.Marshal(handshake{V: handshakeVersion, Env: env})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// StartDetached runs argv as a daemon: its own session, no terminal,
// output appended to log.
func StartDetached(argv []string, log string) error {
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
