package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"time"
)

// errInterrupted is the cause of a context canceled by a signal.
var errInterrupted = errors.New("stopped by a signal")

// signalContext returns a context that is canceled when one of sigs arrives, so
// that deferred cleanup still runs, such as closing Best Buy's browser and saving
// its sign-in. After the first signal the default handling comes back, so a
// second one ends the process at once. stop releases the signals.
func signalContext(parent context.Context, sigs ...os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel(context.Canceled)
		})
	}
	go func() {
		select {
		case <-ch:
			signal.Stop(ch)
			cancel(errInterrupted)
		case <-done:
		}
	}()
	return ctx, stop
}

// exitCodeTerminated is what a shell reports for a process ended by SIGTERM.
const exitCodeTerminated = 143

// terminateGrace is how long a run gets to clean up after SIGTERM, such as
// closing Best Buy's browser and saving its sign-in, before it is ended. It is
// longer than doctor's own 30s wait for Best Buy's check to stop.
const terminateGrace = 45 * time.Second

// handlesSIGTERM reports whether Run turns SIGTERM into cancellation for the
// command in args. serve shuts down gracefully on SIGTERM by itself.
func handlesSIGTERM(args []string) bool {
	return len(args) == 0 || args[0] != "serve"
}

// exitAfterGrace calls exit(exitCodeTerminated) if ctx is canceled by a signal
// and done is not called within grace. A command waiting at a prompt never
// looks at ctx, so without this it would wait for a key that never comes.
func exitAfterGrace(ctx context.Context, grace time.Duration, exit func(int)) (done func()) {
	finished := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-finished:
			return
		case <-ctx.Done():
		}
		if !errors.Is(context.Cause(ctx), errInterrupted) {
			return
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-finished:
		case <-timer.C:
			exit(exitCodeTerminated)
		}
	}()
	return func() { once.Do(func() { close(finished) }) }
}

// terminatedExitCode returns exitCodeTerminated if a signal stopped the run, and
// code otherwise.
func terminatedExitCode(ctx context.Context, code int) int {
	if errors.Is(context.Cause(ctx), errInterrupted) {
		return exitCodeTerminated
	}
	return code
}
