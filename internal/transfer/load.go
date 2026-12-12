package transfer

import (
	"runtime"
	"sync"
	"time"
)

// LoadController starts controlled local CPU burners for the experiment. The
// burners are real work in the runner process, but per-peer CPU telemetry is
// still a configured/simulated input unless an external metrics source is
// added; reports label that distinction explicitly.
type LoadController struct {
	stop chan struct{}
	done sync.WaitGroup
}

// StartCPULoad starts worker goroutines that consume CPU until Stop is called.
func StartCPULoad(workers int) *LoadController {
	if workers < 0 {
		workers = 0
	}
	controller := &LoadController{stop: make(chan struct{})}
	controller.done.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer controller.done.Done()
			for {
				select {
				case <-controller.stop:
					return
				default:
					// A small amount of arithmetic plus Gosched keeps the
					// burner observable without allocating unbounded memory.
					value := uint64(1)
					for j := 0; j < 10000; j++ {
						value = value*1664525 + 1013904223
					}
					runtime.KeepAlive(value)
					runtime.Gosched()
				}
			}
		}()
	}
	return controller
}

// Stop stops all burner goroutines and waits for them to exit.
func (c *LoadController) Stop() {
	if c == nil {
		return
	}
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	c.done.Wait()
}

// Wait allows callers to keep a scenario phase alive for a measured duration
// without busy-waiting in the experiment runner.
func Wait(duration time.Duration, stop <-chan struct{}) {
	if duration <= 0 {
		return
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-stop:
	}
}
