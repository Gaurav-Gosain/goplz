package goplz

import (
	"errors"
	"io"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"
)

// net.Pipe blocks Write until the peer reads the entire frame.
type outTestConn struct {
	net.Conn
	once    sync.Once
	started chan struct{}
}

func (c *outTestConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(p)
}

func outResponse(id int) message {
	return message{JSONRPC: "2.0", ID: raw(id), Result: raw(nil)}
}

func outDiag(uri string, version int) message {
	return message{JSONRPC: "2.0", Method: "textDocument/publishDiagnostics",
		Params: raw(map[string]any{"uri": uri, "version": version})}
}

func outProgress(token any, kind, msg string) message {
	return message{JSONRPC: "2.0", Method: "$/progress",
		Params: raw(map[string]any{"token": token, "value": map[string]string{"kind": kind, "message": msg}})}
}

func enqueueOut(t *testing.T, w *OutWriter, messages ...message) {
	t.Helper()
	for _, m := range messages {
		if err := w.Enqueue(m); err != nil {
			t.Fatal(err)
		}
	}
}

func stalledOut(t *testing.T, limit int, timeout time.Duration) (*OutWriter, net.Conn) {
	t.Helper()
	local, peer := net.Pipe()
	c := &outTestConn{Conn: local, started: make(chan struct{})}
	w := NewOutWriter(c, limit, timeout)
	t.Cleanup(func() {
		peer.Close()
		w.Close()
	})
	enqueueOut(t, w, outResponse(0))
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not start")
	}
	return w, peer
}

func readOut(t *testing.T, peer net.Conn, want ...message) {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	r := newReader(peer)
	for i, m := range append([]message{outResponse(0)}, want...) {
		got, err := r.read()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !reflect.DeepEqual(*got, m) {
			t.Fatalf("frame %d: got %s, want %s", i, raw(got), raw(m))
		}
	}
}

func TestOutWriterCoalesces(t *testing.T) {
	w, peer := stalledOut(t, 0, 0)
	begin := outProgress(1, "begin", "start")
	end := outProgress(1, "end", "done")
	report := outProgress(1, "report", "latest")
	other := outProgress("1", "report", "string token")
	partial := message{JSONRPC: "2.0", Method: "$/progress", Params: raw(map[string]any{"token": 2, "value": []int{3}})}
	a, b := outDiag("a", 2), outDiag("b", 1)
	enqueueOut(t, w, outDiag("a", 1), begin, outProgress(1, "report", "old"),
		b, other, report, end, a, begin, report, end, partial, partial, outResponse(1))
	readOut(t, peer, begin, b, other, report, end, a, begin, report, end, partial, partial, outResponse(1))
}

// TestOutWriterFull: a newer message of the same key replaces the pending
// one also at the limit. A message that finds the queue full drops none:
// a dropped clear or end leaves a stale error or progress in the editor.
// The writer stops and closes the connection, so the session ends.
func TestOutWriterFull(t *testing.T) {
	w, peer := stalledOut(t, 3, 0)
	// Before the overflow: net.Pipe refuses a deadline once the other end
	// is closed.
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	begin := outProgress("a", "begin", "start")
	enqueueOut(t, w, begin, outDiag("a", 1), outDiag("b", 1), outDiag("a", 2))
	if err := w.Enqueue(outProgress("a", "end", "done")); !errors.Is(err, ErrOutQueueFull) {
		t.Fatalf("full queue: got %v, want ErrOutQueueFull", err)
	}
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
		t.Fatal("a full queue did not stop the writer")
	}
	if err := w.Enqueue(outDiag("c", 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("enqueue after a full queue: got %v", err)
	}
	if _, err := io.ReadAll(peer); err != nil {
		t.Fatalf("peer read: got %v, want the end of the connection", err)
	}
}

func TestOutWriterStalledResponses(t *testing.T) {
	w, peer := stalledOut(t, 2, 0)
	enqueueOut(t, w, outDiag("a", 1))
	var resps []message
	for i := 1; i <= 1000; i++ {
		resps = append(resps, outResponse(i))
	}
	// Responses beyond the limit drop nothing: the diagnostics go first.
	want := append([]message{outDiag("a", 1)}, resps...)
	done := make(chan error, 1)
	go func() {
		for _, m := range resps {
			if err := w.write(m); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("enqueue blocked on the stalled connection")
	}
	readOut(t, peer, want...)
}

func TestOutWriterDeadline(t *testing.T) {
	w, peer := stalledOut(t, 1, 50*time.Millisecond)
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
		t.Fatal("write deadline did not stop the writer")
	}
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("peer read: got %v, want EOF", err)
	}
	if err := w.Enqueue(outResponse(1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("enqueue after timeout: got %v", err)
	}
}

func TestOutWriterClose(t *testing.T) {
	w, _ := stalledOut(t, 1, 0)
	enqueueOut(t, w, outResponse(1))
	done := make(chan struct{})
	go func() {
		w.Close()
		w.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not interrupt the write")
	}
	select {
	case <-w.done:
	default:
		t.Fatal("Close returned before the writer exited")
	}
	if err := w.Enqueue(outResponse(2)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("enqueue after Close: got %v", err)
	}
}

// TestOutWriterReplaceAtLimit: a newer diagnostic that replaces a pending
// one takes no new place in the queue. With the queue at its limit from
// responses, the replacement does not end the session.
func TestOutWriterReplaceAtLimit(t *testing.T) {
	w, peer := stalledOut(t, 2, 0)
	enqueueOut(t, w, outDiag("a", 1), outResponse(1), outResponse(2))
	if err := w.Enqueue(outDiag("a", 2)); err != nil {
		t.Fatalf("replace diagnostic a at the limit: got %v", err)
	}
	readOut(t, peer, outResponse(1), outResponse(2), outDiag("a", 2))
}
