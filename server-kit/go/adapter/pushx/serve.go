package pushx

import (
	"context"
	"time"
)

// Serve runs the runner in the background until ctx ends or stop is called.
//
// stop cancels the loop and waits up to timeout for an in-flight batch to
// finish, so an application can close its database only after delivery has
// stopped touching it. It reports whether the loop finished in time; a false
// return means a provider call was still running, and its lease simply expires
// and is retried by the next runner.
func Serve(ctx context.Context, runner *Runner, wake <-chan struct{}, report func(error)) (stop func(timeout time.Duration) bool) {
	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runner.Run(serveCtx, wake, report)
	}()
	return func(timeout time.Duration) bool {
		cancel()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
			return true
		case <-timer.C:
			return false
		}
	}
}
