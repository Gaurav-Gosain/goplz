//go:build unix

package golsp

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"syscall"
)

// heapOnSignal writes a heap profile to path.N on each SIGUSR1, for the
// memory gates (MARMOT_LSP_HEAP).
func heapOnSignal(path string, logf func(string, ...any)) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		for n := 0; ; n++ {
			<-ch
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			logf("heap %d: in use %d KB, idle %d KB, released %d KB", n, ms.HeapInuse>>10, ms.HeapIdle>>10, ms.HeapReleased>>10)
			f, err := os.Create(fmt.Sprintf("%s.%d", path, n))
			if err != nil {
				logf("heap profile: %v", err)
				continue
			}
			_ = pprof.WriteHeapProfile(f)
			f.Close()
		}
	}()
}
