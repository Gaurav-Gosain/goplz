//go:build unix

package goplz

import (
	"testing"
	"time"
)

// An index worker that writes nothing is stopped: a session waited on a
// hung worker for good before.
func TestIndexWorkerStall(t *testing.T) {
	old := indexStall
	indexStall = time.Second
	defer func() { indexStall = old }()
	run := ExecIndexer([]string{"sh", "-c", "sleep 120"})
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := run(IndexRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a stopped worker gave no error")
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("the worker stopped after %v", d)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("a worker that writes nothing was not stopped")
	}
}
