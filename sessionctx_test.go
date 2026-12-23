package goplz

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// TestGoCmdStopsWithContext: a go command for work whose context ended
// (its session ended) does not start, and its caller sees a refusal: it
// records no listing from it.
func TestGoCmdStopsWithContext(t *testing.T) {
	env := testEnv(t)
	var started atomic.Int32
	hook := func(_ string, _ []string, _, refused bool) {
		if !refused {
			started.Add(1)
		}
	}
	old := onGoCmd.Swap(&hook)
	t.Cleanup(func() { onGoCmd.Store(old) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := goCmdCtx(ctx, env, "", "env", "GOARCH"); !errors.Is(err, errPaused) {
		t.Errorf("go env after the end of its context: error %v, want a refusal", err)
	}
	if n := started.Load(); n != 0 {
		t.Errorf("%d go commands started after the end of their context", n)
	}
}
