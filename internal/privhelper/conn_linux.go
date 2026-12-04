//go:build linux

package privhelper

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// maxMsg bounds one message (request or response).
const maxMsg = 2 << 20

// Pair creates the socket pair: parent keeps p, the child gets c (pass it
// as an inherited fd; close it in the parent after the child started).
func Pair() (p, c *os.File, err error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	return NewFile(fds[0], "privhelper-parent"), NewFile(fds[1], "privhelper-child"), nil
}

// NewFile wraps a socket fd for the runtime poller (non-blocking), so
// Close and a blocked read on another goroutine are safe.
func NewFile(fd int, name string) *os.File {
	_ = unix.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), name)
}

// Conn is one end. Send/Recv are one message each; Call is a locked
// request/response round trip (the client side).
type Conn struct {
	f  *os.File
	mu sync.Mutex
}

// NewConn wraps an end of the pair.
func NewConn(f *os.File) *Conn { return &Conn{f: f} }

// Close closes the end.
func (c *Conn) Close() error { return c.f.Close() }

// send writes one message, optionally passing fd (-1 = none).
func (c *Conn) send(b []byte, fd int) error {
	if len(b) > maxMsg {
		return errors.New("privhelper: message too large")
	}
	var oob []byte
	if fd >= 0 {
		oob = unix.UnixRights(fd)
	}
	rc, err := c.f.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Write(func(s uintptr) bool {
		serr = unix.Sendmsg(int(s), b, oob, nil, 0)
		return serr != unix.EAGAIN
	}); err != nil {
		return err
	}
	return serr
}

// recv reads one message and at most one passed fd (-1 = none). EOF (the
// peer closed) is io.EOF-like: errClosed.
func (c *Conn) recv() ([]byte, int, error) {
	buf, oob := make([]byte, maxMsg), make([]byte, unix.CmsgSpace(4))
	rc, err := c.f.SyscallConn()
	if err != nil {
		return nil, -1, err
	}
	var n, oobn, flags int
	var rerr error
	if err := rc.Read(func(s uintptr) bool {
		n, oobn, flags, _, rerr = unix.Recvmsg(int(s), buf, oob, unix.MSG_CMSG_CLOEXEC)
		return rerr != unix.EAGAIN
	}); err != nil {
		if errors.Is(err, os.ErrClosed) {
			return nil, -1, ErrClosed
		}
		return nil, -1, err
	}
	if rerr != nil {
		return nil, -1, rerr
	}
	if n == 0 && oobn == 0 {
		return nil, -1, ErrClosed
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		closeFds(oob[:oobn])
		return nil, -1, errors.New("privhelper: message truncated")
	}
	fd := -1
	if oobn > 0 {
		fds := fds(oob[:oobn])
		if len(fds) > 0 {
			fd = fds[0]
			for _, x := range fds[1:] { // only one fd per message is accepted
				_ = unix.Close(x)
			}
		}
	}
	return buf[:n], fd, nil
}

// ErrClosed: the peer closed its end.
var ErrClosed = errors.New("privhelper: connection closed")

func fds(oob []byte) []int {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil
	}
	var out []int
	for _, m := range msgs {
		if r, err := unix.ParseUnixRights(&m); err == nil {
			out = append(out, r...)
		}
	}
	return out
}

func closeFds(oob []byte) {
	for _, fd := range fds(oob) {
		_ = unix.Close(fd)
	}
}

// Call sends req (with fd, -1 = none) and waits for the response.
func (c *Conn) Call(req Request, fd int) (Response, error) {
	b, err := Encode(req)
	if err != nil {
		return Response{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.send(b, fd); err != nil {
		return Response{}, fmt.Errorf("privhelper %s: %w", req.Op, err)
	}
	rb, rfd, err := c.recv()
	if rfd >= 0 {
		_ = unix.Close(rfd)
	}
	if err != nil {
		return Response{}, fmt.Errorf("privhelper %s: %w", req.Op, err)
	}
	var resp Response
	if err := decodeStrict(rb, &resp); err != nil {
		return Response{}, err
	}
	if resp.Err != "" {
		return resp, errors.New(resp.Err)
	}
	return resp, nil
}

// RecvRaw reads one request (server side) and its passed fd (-1 = none).
func RecvRaw(c *Conn) ([]byte, int, error) { return c.recv() }

// SendRaw writes one response (server side).
func SendRaw(c *Conn, r Response) error {
	b, err := Encode(r)
	if err != nil {
		return err
	}
	return c.send(b, -1)
}
