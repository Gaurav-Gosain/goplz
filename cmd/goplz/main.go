// Command goplz is a light language server for Go. It speaks LSP on stdin
// and stdout. By default it forwards the session to one shared daemon per user
// and binary, which it starts when none runs; GOPLZ_DAEMON=0 serves in this
// process instead.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"time"

	"github.com/Gaurav-Gosain/goplz"
)

// version is set by release builds (-ldflags "-X main.version=...").
var version = ""

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// Internal modes: the worker processes and the daemon.
	if len(args) >= 1 {
		switch args[0] {
		case "-check":
			return fail("goplz -check", goplz.ServeCheck(os.Stdin, os.Stdout))
		case "-index":
			return fail("goplz -index", goplz.ServeIndex(os.Stdin, os.Stdout))
		case "-daemon":
			if len(args) != 2 {
				return usage()
			}
			exe, err := os.Executable()
			if err != nil {
				return fail("goplz -daemon", err)
			}
			return fail("goplz -daemon", goplz.ServeDaemon(goplz.DaemonConfig{
				Socket:  args[1],
				Idle:    10 * time.Minute,
				Worker:  goplz.ExecWorker([]string{exe, "-check"}),
				Indexer: goplz.ExecIndexer([]string{exe, "-index"}),
				Log:     log.Printf,
			}))
		case "version", "-version", "--version":
			if slices.Contains(args[1:], "-json") {
				return versionJSON()
			}
			fmt.Println("goplz", versionString())
			return 0
		case "help", "-h", "-help", "--help":
			usage()
			return 0
		}
	}
	// Editors that start gopls pass "serve" and flags such as -mode=stdio or
	// -rpc.trace. goplz always serves LSP on stdin and stdout, so it accepts
	// and ignores them.
	for _, a := range args {
		if a != "serve" && (len(a) == 0 || a[0] != '-') {
			return usage()
		}
	}
	return serve()
}

func serve() int {
	exe, err := os.Executable()
	if err != nil {
		return fail("goplz", err)
	}
	if os.Getenv("GOPLZ_DAEMON") != "0" {
		start := func(sock, logFile string) error {
			return goplz.StartDetached([]string{exe, "-daemon", sock}, logFile)
		}
		conn, err := goplz.Dial(exe, os.Environ(), start)
		if err == nil {
			return forward(conn)
		}
		fmt.Fprintln(os.Stderr, "goplz: no shared daemon, serving in this process:", err)
	}
	cfg := goplz.Config{
		Env:     os.Environ(),
		Worker:  goplz.ExecWorker([]string{exe, "-check"}),
		Indexer: goplz.ExecIndexer([]string{exe, "-index"}),
	}
	err = goplz.Serve(cfg, os.Stdin, os.Stdout)
	// The temp directory goes away after the session; wait for it a short
	// time only, so that a stalled disk does not hold up the exit.
	goplz.WaitCleanup(2 * time.Second)
	return fail("goplz", err)
}

// forward copies the session between stdin and stdout and the daemon.
func forward(conn net.Conn) int {
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		if c, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		} else {
			_ = conn.Close()
		}
	}()
	_, err := io.Copy(os.Stdout, conn)
	_ = conn.Close()
	return fail("goplz", err)
}

func versionString() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

// versionJSON prints the version in the form of gopls version -json, which
// editor extensions (the VS Code Go extension) parse.
func versionJSON() int {
	type module struct{ Path, Version string }
	v := struct {
		GoVersion string
		Path      string
		Main      module
	}{runtime.Version(), "github.com/Gaurav-Gosain/goplz/cmd/goplz", module{"github.com/Gaurav-Gosain/goplz", versionString()}}
	b, err := json.MarshalIndent(v, "", "	")
	if err != nil {
		return fail("goplz version", err)
	}
	fmt.Println(string(b))
	return 0
}

func fail(what string, err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, what+":", err)
		return 1
	}
	return 0
}

func usage() int {
	fmt.Fprint(os.Stderr, `usage: goplz [serve] [flags]
       goplz version

goplz serves the Language Server Protocol for Go on stdin and stdout.
It ignores the flags that editors pass to gopls (for example -mode=stdio).

Environment:
  GOPLZ_DAEMON=0   serve in this process, not in the shared daemon
  GOPLZ_HEAP=FILE  the daemon writes heap profiles FILE.1, FILE.2, ... on SIGUSR1
`)
	return 2
}
