package goplz

import (
	"io"
	"os"
	"testing"
	"time"
)

// TestExitBeforeCleanup: a removal of the temp directory that blocks, as an
// rmdir on a stalled disk once did for over 10 s, does not hold up the end
// of the session after exit.
func TestExitBeforeCleanup(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, cr) }()
	served := make(chan error, 1)
	cfg := Config{NoMemoryLimit: true, removeTemp: func(dir string) error {
		<-block
		return os.RemoveAll(dir)
	}}
	go func() { served <- Serve(cfg, sr, sw) }()
	w := &writer{w: cw}
	if err := w.write(message{JSONRPC: "2.0", Method: "exit"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatalf("the session did not end 5 s after exit with its cleanup blocked\n%s", goroutines())
	}
	_ = cw.Close()
}
