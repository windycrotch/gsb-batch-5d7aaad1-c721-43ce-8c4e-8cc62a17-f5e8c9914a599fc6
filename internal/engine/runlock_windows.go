package engine

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32P        = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32P.NewProc("LockFileEx")
	procUnlockFileEx = kernel32P.NewProc("UnlockFileEx")
	errRunLockHeld   = errors.New("run lock held by another execution")
)

const (
	lockfileExclusiveLock   = 0x00000002
	lockfileFailImmediately = 0x00000001
	errorLockViolation      = 33
)

// LockFileEx on a one-byte range at offset 0. The zero Overlapped asks for the
// lock at the file position implied by its Offset fields (0,0); no completion
// port is involved.
func tryLockRunFile(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, e1 := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return nil
	}
	var errno syscall.Errno
	if errors.As(e1, &errno) && errno == errorLockViolation {
		return errRunLockHeld
	}
	if e1 != nil {
		return e1
	}
	return errRunLockHeld
}

func unlockRunFile(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, e1 := procUnlockFileEx.Call(
		f.Fd(),
		0,
		1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 && e1 != nil {
		return e1
	}
	return nil
}
