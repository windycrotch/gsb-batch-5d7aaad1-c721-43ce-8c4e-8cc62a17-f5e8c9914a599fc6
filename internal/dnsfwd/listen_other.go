//go:build !linux

package dnsfwd

import (
	"context"
	"net"
)

// Listen opens UDP and TCP sockets on addr (no IP_FREEBIND off Linux: the
// address must exist).
func Listen(ctx context.Context, addr string) ([]net.PacketConn, net.Listener, error) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp4", addr)
	if err != nil {
		return nil, nil, err
	}
	ln, err := lc.Listen(ctx, "tcp4", addr)
	if err != nil {
		pc.Close()
		return nil, nil, err
	}
	return []net.PacketConn{pc}, ln, nil
}
