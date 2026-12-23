package goplz

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// ErrOutQueueFull means the queue has no room for another non-response.
var ErrOutQueueFull = errors.New("the output queue is full")

// OutWriter owns the write side of one LSP connection. A write error or
// deadline failure closes the connection, waking the session's reader.
// Enqueue and Close are safe for concurrent use.
type OutWriter struct {
	conn    net.Conn
	timeout time.Duration
	limit   int
	done    chan struct{}

	mu          sync.Mutex
	ready       *sync.Cond
	closed      bool
	queue       list.List // *outFrame in wire order
	replaceable list.List // *list.Element in queue, oldest first
	latest      map[outKey]*list.Element
}

type outKey struct {
	method, key string
}

type outFrame struct {
	data  []byte
	key   outKey
	evict *list.Element
}

// NewOutWriter starts one writer. Nonpositive limit and timeout values
// select 256 pending messages and 30 seconds per frame, respectively.
// Call Close when the session ends.
func NewOutWriter(conn net.Conn, limit int, timeout time.Duration) *OutWriter {
	if limit <= 0 {
		limit = 256
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	w := &OutWriter{conn: conn, limit: limit, timeout: timeout,
		done: make(chan struct{}), latest: make(map[outKey]*list.Element)}
	w.ready = sync.NewCond(&w.mu)
	go w.run()
	return w
}

// Enqueue snapshots a JSON-RPC message and returns without waiting for I/O.
// A newer diagnostic or progress report replaces a pending one for the
// same URI or token. Begin and end separate successive uses of a token.
// At capacity, a non-response that replaces none stops the writer and
// gets ErrOutQueueFull: no message is dropped. Responses may exceed the
// limit: even a queue full of responses must accept the next response
// without blocking or losing an earlier one.
func (w *OutWriter) Enqueue(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// The server already has the envelope. Avoid decoding large results again.
	header, ok := v.(message)
	if !ok {
		if err := json.Unmarshal(body, &header); err != nil {
			return err
		}
	}
	response := header.Method == "" && len(header.ID) != 0
	var key outKey
	var boundary bool
	if len(header.ID) == 0 {
		key, boundary = outMessageKey(header.Method, header.Params)
	}
	buf := make([]byte, 0, len(body)+48)
	buf = fmt.Appendf(buf, "Content-Length: %d\r\n\r\n", len(body))
	frame := &outFrame{data: append(buf, body...), key: key}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return net.ErrClosed
	}
	replaced := false
	if old := w.latest[key]; old != nil && !boundary {
		w.remove(old)
		replaced = true
	}
	// A replacement takes the place of the one it removes: no new place.
	if w.queue.Len() >= w.limit && !response && !replaced {
		// A client this far behind has stalled. A dropped message would
		// leave stale state in the editor (an error that is gone, a
		// progress that never ends), so the session ends instead.
		w.mu.Unlock()
		w.stop()
		w.mu.Lock()
		return ErrOutQueueFull
	}
	e := w.queue.PushBack(frame)
	if boundary {
		delete(w.latest, key)
	} else if key.method != "" {
		frame.evict = w.replaceable.PushBack(e)
		w.latest[key] = e
	}
	w.ready.Signal()
	return nil
}

// write implements the same in-package interface as the synchronous writer.
func (w *OutWriter) write(v any) error { return w.Enqueue(v) }

func outMessageKey(method string, params json.RawMessage) (outKey, bool) {
	switch method {
	case "textDocument/publishDiagnostics":
		var p struct{ URI string }
		if json.Unmarshal(params, &p) == nil && p.URI != "" {
			return outKey{method, p.URI}, false
		}
	case "$/progress":
		var p struct {
			Token any
			Value struct{ Kind string }
		}
		// Partial results also use $/progress. Only work-done reports
		// supersede one another.
		if json.Unmarshal(params, &p) == nil {
			switch p.Token.(type) {
			case string, float64:
				key := outKey{method, string(raw(p.Token))}
				switch p.Value.Kind {
				case "report":
					return key, false
				case "begin", "end":
					return key, true
				}
			}
		}
	}
	return outKey{}, false
}

// remove runs with mu held. A later begin may already have reused the token.
func (w *OutWriter) remove(e *list.Element) *outFrame {
	f := w.queue.Remove(e).(*outFrame)
	if f.evict != nil {
		w.replaceable.Remove(f.evict)
		if w.latest[f.key] == e {
			delete(w.latest, f.key)
		}
	}
	return f
}

func (w *OutWriter) run() {
	defer close(w.done)
	defer w.stop()
	for {
		w.mu.Lock()
		for !w.closed && w.queue.Len() == 0 {
			w.ready.Wait()
		}
		if w.closed {
			w.mu.Unlock()
			return
		}
		f := w.remove(w.queue.Front())
		w.mu.Unlock()

		if err := w.conn.SetWriteDeadline(time.Now().Add(w.timeout)); err != nil {
			return
		}
		if n, err := w.conn.Write(f.data); err != nil || n != len(f.data) {
			return
		}
	}
}

func (w *OutWriter) stop() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.queue.Init()
	w.replaceable.Init()
	w.latest = nil
	w.ready.Signal()
	w.mu.Unlock()
	w.conn.Close()
}

// Close drops pending messages, closes the connection to interrupt any
// active write, and waits for the writer to exit. Repeated calls are safe.
func (w *OutWriter) Close() {
	w.stop()
	<-w.done
}
