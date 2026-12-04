//go:build linux

package privdrop

import (
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/testutil"
)

// TestExecForwardsSignals sends SIGHUP to this process; a late one must not
// kill the test binary (testutil.CatchSIGHUP).
func TestMain(m *testing.M) {
	testutil.CatchSIGHUP()
	os.Exit(m.Run())
}

// A SIGHUP with no test handler registered (as when one lands after
// TestExecForwardsSignals returned) must not end the binary.
func TestLateSIGHUPDoesNotKill(t *testing.T) {
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	time.Sleep(200 * time.Millisecond)
}
