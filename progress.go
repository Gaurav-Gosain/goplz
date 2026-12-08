package goplz

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// progressDelay is how long work runs before the client sees it as
// progress: shorter work shows nothing.
const progressDelay = time.Second

var progressSeq atomic.Int64

// progress reports work that takes longer than progressDelay to a client
// that supports work done progress (the first load of a package runs go
// list and may build export data for a while). The returned func ends it.
func (s *server) progress(title, msg string) (end func()) {
	if !s.workDone.Load() {
		return func() {}
	}
	var mu sync.Mutex
	done, begun := false, false
	token := fmt.Sprintf("goplz-%d", progressSeq.Add(1))
	t := time.AfterFunc(progressDelay, func() {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		begun = true
		_ = s.out.write(message{JSONRPC: "2.0", ID: raw(token), Method: "window/workDoneProgress/create", Params: raw(map[string]any{"token": token})})
		_ = s.out.write(message{JSONRPC: "2.0", Method: "$/progress", Params: raw(map[string]any{"token": token,
			"value": map[string]any{"kind": "begin", "title": title, "message": msg}})})
	})
	return func() {
		t.Stop()
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		done = true
		if begun {
			_ = s.out.write(message{JSONRPC: "2.0", Method: "$/progress", Params: raw(map[string]any{"token": token,
				"value": map[string]any{"kind": "end"}})})
		}
	}
}
