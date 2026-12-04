package node

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// lockFile is locked by the program that has the node in its folder open:
// a running node, or a change to its secret or a delete. The operating
// system drops the lock when that program ends, also when it crashes or is
// killed, so a lock that nobody holds is never left behind (local.json is:
// only a clean stop removes it).
const lockFile = "node.lock"

// ErrRunning is returned when another program, or this one, has the node
// open.
var ErrRunning = errors.New("node: the node is running; stop it first")

// lockTries and lockWait bound how long Lock and Running wait: Running takes
// the lock for a moment, so a node that starts during it must try again.
const (
	lockTries = 10
	lockWait  = 5 * time.Millisecond
)

// Lock locks the node in dir; unlock releases it. It returns ErrRunning when
// the node runs. A running node holds this lock; so do SetSecret and Remove,
// for the time they change the folder.
func Lock(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := tryLockFor(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { unlockFile(f); f.Close() }, nil
}

// Running tells whether the node in dir runs, in this program or another.
// It does not create anything in dir.
func Running(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDWR, 0)
	if err != nil {
		// No lock file: no node ever ran here (or the folder is not a node's).
		// Another error cannot tell; Lock reports it when it matters.
		return false
	}
	defer f.Close()
	if err := tryLockFor(f); err != nil {
		return errors.Is(err, ErrRunning)
	}
	unlockFile(f)
	return false
}

// tryLockFor tries to lock f a few times: a Running in another program holds
// the lock for a moment.
func tryLockFor(f *os.File) error {
	for i := 0; ; i++ {
		ok, err := tryLock(f)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if i == lockTries-1 {
			return ErrRunning
		}
		time.Sleep(lockWait)
	}
}
