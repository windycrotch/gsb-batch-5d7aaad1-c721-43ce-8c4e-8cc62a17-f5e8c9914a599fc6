//go:build !linux

package diskimg

import "errors"

var errUnsupported = errors.New("disk images are only supported on Linux")

func sysMountLoop(string, string, FS, bool) error { return errUnsupported }
func sysNoCOW(string) error                       { return nil }
func sysUnmount(string) error                     { return errUnsupported }
func sysLoopDevOf(string) (string, error)         { return "", errUnsupported }
func sysRefreshCapacity(string) error             { return errUnsupported }
func sysLoopDirectIO(string) (bool, error)        { return false, errUnsupported }
func sysSetLoopDirectIO(string) error             { return errUnsupported }
