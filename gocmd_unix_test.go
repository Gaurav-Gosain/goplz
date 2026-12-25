//go:build unix

package goplz

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGoCmdKillsProcessGroup verifies that cancelling the context of goCmdCtx
// kills the whole process group of the go command, not only the go pid, so
// grandchild processes cannot hold stdout open or keep running.
func TestGoCmdKillsProcessGroup(t *testing.T) {
	binDir := t.TempDir()
	pidFile := filepath.Join(binDir, "child.pid")
	script := "#!/bin/sh\nsleep 60 &\necho $! > " + pidFile + ".tmp\nmv " + pidFile + ".tmp " + pidFile + "\nwait\n"
	goBin := filepath.Join(binDir, "go")
	if err := os.WriteFile(goBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := goCmdCtx(ctx, os.Environ(), binDir, "list")
		done <- err
	}()

	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				childPID = p
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("fake go command did not start child process")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errStopped) {
			t.Errorf("goCmdCtx after cancel returned %v, want errStopped", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("goCmdCtx did not return promptly after cancel (grandchild held pipe open)")
	}

	// Verify the grandchild process itself is gone.
	checkDeadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(checkDeadline) {
			t.Errorf("grandchild pid %d still alive after goCmdCtx cancel (kill(0)=%v)", childPID, err)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
