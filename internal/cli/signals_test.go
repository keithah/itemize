//go:build !windows

package cli

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SIGTERM (cron, launchd, `timeout`) must cancel the run, so that deferred
// cleanup such as closing Best Buy's browser and saving its sign-in still runs.
func TestSignalContext_CancelsOnSignal(t *testing.T) {
	ctx, stop := signalContext(context.Background(), syscall.SIGUSR1)
	defer stop()
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGUSR1))
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("context not canceled by the signal")
	}
	assert.ErrorIs(t, context.Cause(ctx), errInterrupted)
}

func TestSignalContext_StopReleasesTheSignal(t *testing.T) {
	ctx, stop := signalContext(context.Background(), syscall.SIGUSR2)
	stop()
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}

// A command waiting at a prompt never looks at ctx, so after SIGTERM the run
// gets a grace period to clean up and is then ended, as SIGTERM did before.
func TestExitAfterGrace_EndsAStuckRun(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	exited := make(chan int, 1)
	done := exitAfterGrace(ctx, 10*time.Millisecond, func(code int) { exited <- code })
	defer done()
	cancel(errInterrupted)
	select {
	case code := <-exited:
		assert.Equal(t, exitCodeTerminated, code)
	case <-time.After(5 * time.Second):
		t.Fatal("stuck run was not ended")
	}
}

func TestExitAfterGrace_RunThatFinishesIsNotEnded(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	exited := make(chan int, 1)
	done := exitAfterGrace(ctx, 50*time.Millisecond, func(code int) { exited <- code })
	cancel(errInterrupted)
	done() // the run returned in time
	select {
	case <-exited:
		t.Fatal("ended a run that finished")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestExitAfterGrace_OtherCancelIsIgnored(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	exited := make(chan int, 1)
	done := exitAfterGrace(ctx, 10*time.Millisecond, func(code int) { exited <- code })
	defer done()
	cancel(context.Canceled)
	select {
	case <-exited:
		t.Fatal("ended without a signal")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTerminatedExitCode(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	assert.Equal(t, 1, terminatedExitCode(ctx, 1))
	cancel(errInterrupted)
	assert.Equal(t, exitCodeTerminated, terminatedExitCode(ctx, 1))
	assert.Equal(t, 143, exitCodeTerminated, "128 + SIGTERM, as the shell reports it")
}

// serve has its own graceful SIGTERM shutdown, which must keep exiting 0 and
// must not race a forced exit.
func TestHandlesSIGTERM(t *testing.T) {
	assert.False(t, handlesSIGTERM([]string{"serve", "-port", "8085"}))
	assert.True(t, handlesSIGTERM([]string{"sync", "-days", "14"}))
	assert.True(t, handlesSIGTERM([]string{"bestbuy", "setup"}))
	assert.True(t, handlesSIGTERM(nil))
}

// doctor gives Best Buy's check checkStopGrace to close its browser after a
// timeout, so the whole run must get longer than that after SIGTERM.
func TestTerminateGraceOutlastsDoctorsGrace(t *testing.T) {
	assert.Greater(t, terminateGrace, 30*time.Second)
}
