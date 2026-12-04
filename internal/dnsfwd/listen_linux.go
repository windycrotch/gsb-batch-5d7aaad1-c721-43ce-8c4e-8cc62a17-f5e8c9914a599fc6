//go:build linux

package dnsfwd

import (
	"context"
	"errors"
	"net"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// udpReadBuffer is the receive buffer asked per UDP socket (the kernel caps
// it at net.core.rmem_max for unprivileged processes).
const udpReadBuffer = 4 << 20

// Listen opens UDP sockets (one per CPU, at most 8, with SO_REUSEPORT so
// the kernel spreads clients across them) and a TCP listener on addr, all
// with IP_FREEBIND: the forwarder can bind the runner bridge IP before the
// bridge exists (start order vs Docker and the daemon doesn't matter).
func Listen(ctx context.Context, addr string) ([]net.PacketConn, net.Listener, error) {
	// Port 0 (tests): the kernel picks a free UDP port, whose TCP twin may
	// be taken by someone else; pick again a few times.
	_, port, _ := net.SplitHostPort(addr)
	for try := 0; ; try++ {
		pcs, ln, err := listenOnce(ctx, addr)
		if err == nil || port != "0" || try == 9 || !errors.Is(err, syscall.EADDRINUSE) {
			return pcs, ln, err
		}
	}
}

func listenOnce(ctx context.Context, addr string) ([]net.PacketConn, net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_FREEBIND, 1)
			if serr == nil {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			}
		})
		if err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(ctx, "udp4", addr)
	if err != nil {
		return nil, nil, err
	}
	addr = pc.LocalAddr().String() // a ":0" port is now fixed for the others
	pcs := []net.PacketConn{pc}
	for i := 1; i < min(8, runtime.NumCPU()); i++ {
		p, err := lc.ListenPacket(ctx, "udp4", addr)
		if err != nil {
			break // one socket still works
		}
		pcs = append(pcs, p)
	}
	for _, p := range pcs {
		if u, ok := p.(*net.UDPConn); ok {
			_ = u.SetReadBuffer(udpReadBuffer)
		}
	}
	ln, err := lc.Listen(ctx, "tcp4", addr)
	if err != nil {
		closeAll(pcs)
		return nil, nil, err
	}
	return pcs, ln, nil
}

func closeAll(pcs []net.PacketConn) {
	for _, p := range pcs {
		p.Close()
	}
}
