package goplz

import (
	"context"
	"testing"
	"time"
)

// TestAdmission: capacity goes in order of arrival; a waiter whose
// context ends leaves the queue, at the head or in the middle, and the
// ones behind it go on; a release runs once; a context that has ended
// gets nothing, also when the capacity is free.
func TestAdmission(t *testing.T) {
	var a admission
	bg := context.Background()
	got := func(ctx context.Context, w int) chan func() {
		ch := make(chan func(), 1)
		go func() {
			if rel, ok := a.acquire(ctx, w, 2); ok {
				ch <- rel
			} else {
				ch <- nil
			}
		}()
		time.Sleep(20 * time.Millisecond) // queue in this order
		return ch
	}
	recv := func(ch chan func(), what string) func() {
		t.Helper()
		select {
		case r := <-ch:
			return r
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no grant", what)
		}
		return nil
	}
	pending := func(ch chan func(), what string) {
		t.Helper()
		select {
		case <-ch:
			t.Fatalf("%s: granted, want a wait", what)
		case <-time.After(50 * time.Millisecond):
		}
	}

	big := recv(got(bg, 2), "first big")
	headCtx, cancelHead := context.WithCancel(bg)
	head := got(headCtx, 2) // waits behind big
	midCtx, cancelMid := context.WithCancel(bg)
	mid := got(midCtx, 1)
	last := got(bg, 1)
	pending(head, "head")
	pending(last, "last")
	cancelMid()
	if r := recv(mid, "cancelled middle"); r != nil {
		t.Fatal("a cancelled waiter got capacity")
	}
	cancelHead()
	if r := recv(head, "cancelled head"); r != nil {
		t.Fatal("a cancelled waiter got capacity")
	}
	pending(last, "last behind big")
	big()
	big() // a second release gives back nothing
	l := recv(last, "last")
	small := recv(got(bg, 1), "second small")
	pending(got(bg, 1), "third small")
	l()
	small()
	a.mu.Lock()
	peak, used := a.peak, a.used
	a.mu.Unlock()
	if peak > 2 {
		t.Errorf("peak %d over the capacity 2", peak)
	}
	if used != 1 { // the third small one now holds 1
		t.Errorf("in use %d after the releases, want 1", used)
	}

	var free admission
	done, cancel := context.WithCancel(bg)
	cancel()
	if _, ok := free.acquire(done, 1, 2); ok {
		t.Error("a context that has ended got free capacity")
	}
	free.mu.Lock()
	defer free.mu.Unlock()
	if free.used != 0 || len(free.queue) != 0 {
		t.Errorf("after an ended context: %d in use, %d waiting; want none", free.used, len(free.queue))
	}
}
