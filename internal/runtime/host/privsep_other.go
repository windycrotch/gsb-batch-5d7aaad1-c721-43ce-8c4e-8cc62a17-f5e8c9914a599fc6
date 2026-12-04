//go:build !linux

package host

import "github.com/bigbadbyte/runbox/internal/privhelper"

// Serve is unavailable off Linux.
func Serve(*privhelper.Conn, privhelper.Policy, *Local) error { return errLinuxOnly }

// Client is unavailable off Linux; the host runtime is rejected there.
type Client struct{ C *privhelper.Conn }
