//go:build !linux

package privhelper

import (
	"errors"
	"os"
)

// Conn is unavailable off Linux (no user: there).
type Conn struct{}

// NewConn is unavailable off Linux.
func NewConn(*os.File) *Conn { return &Conn{} }

// ErrClosed: the peer closed its end.
var ErrClosed = errors.New("privhelper: connection closed")
