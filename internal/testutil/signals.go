package testutil

import (
	"os"
	"os/signal"
	"syscall"
)

// CatchSIGHUP keeps SIGHUP caught for the life of the test binary. Call it
// from TestMain in a package whose tests send SIGHUP to their own process.
//
// Without it, a SIGHUP that arrives after the test's own handler was
// stopped (signals are delivered asynchronously; slow under -race on a
// busy CI runner) hits Go's default action and kills the whole test
// binary with "signal: hangup". That failed the 0.19.0 and 0.19.1
// release runs. Handlers registered by the code under test still receive
// the signal: signal.Notify delivers to every registered channel.
func CatchSIGHUP() {
	sink := make(chan os.Signal, 1)
	signal.Notify(sink, syscall.SIGHUP)
	go func() {
		for range sink {
		}
	}()
}
