//go:build !windows

package engine

import (
	"errors"
	"os"
	"syscall"
)

var errRunLockHeld = errors.New("run lock held by another execution")

func tryLockRunFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errRunLockHeld
	}
	return err
}

func unlockRunFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
