package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"syscall"
)

// SOCKS5 protocol constants (RFC 1928 / RFC 1929).
const (
	socks5Version    = 0x05
	socks5CmdConnect = 0x01

	socks5AtypIP4    = 0x01
	socks5AtypDomain = 0x03
	socks5AtypIP6    = 0x04

	socks5AuthNone         = 0x00
	socks5AuthUserPass     = 0x02
	socks5AuthNoAcceptable = 0xFF

	socks5RepSucceeded          = 0x00
	socks5RepGeneralFailure     = 0x01
	socks5RepNetworkUnreachable = 0x03
	socks5RepHostUnreachable    = 0x04
	socks5RepConnRefused        = 0x05
	socks5RepCmdNotSupported    = 0x07
	socks5RepAtypNotSupported   = 0x08
)

// socks5Handshake negotiates the auth method with the client. When user and
// password are both empty, no-auth (0x00) is required; otherwise RFC 1929
// username/password (0x02) is required and verified.
func socks5Handshake(conn net.Conn, user, password string) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("read method header: %w", err)
	}
	if head[0] != socks5Version {
		return fmt.Errorf("unsupported socks version %d", head[0])
	}
	nMethods := int(head[1])
	if nMethods == 0 {
		return errors.New("client offered no auth methods")
	}
	methods := make([]byte, nMethods)
	if _, err := io.ReadFull(conn, methods); err != nil {
		return fmt.Errorf("read methods: %w", err)
	}
	offers := func(m byte) bool {
		for _, b := range methods {
			if b == m {
				return true
			}
		}
		return false
	}

	if user == "" && password == "" {
		if !offers(socks5AuthNone) {
			_, _ = conn.Write([]byte{socks5Version, socks5AuthNoAcceptable})
			return errors.New("client does not offer no-auth method")
		}
		if _, err := conn.Write([]byte{socks5Version, socks5AuthNone}); err != nil {
			return fmt.Errorf("write method reply: %w", err)
		}
		return nil
	}

	if !offers(socks5AuthUserPass) {
		_, _ = conn.Write([]byte{socks5Version, socks5AuthNoAcceptable})
		return errors.New("client does not offer username/password method")
	}
	if _, err := conn.Write([]byte{socks5Version, socks5AuthUserPass}); err != nil {
		return fmt.Errorf("write method reply: %w", err)
	}
	return socks5Auth(conn, user, password)
}

// socks5Auth verifies RFC 1929 username/password subnegotiation.
func socks5Auth(conn net.Conn, user, password string) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("read auth header: %w", err)
	}
	if head[0] != 0x01 {
		return fmt.Errorf("unsupported auth version %d", head[0])
	}
	ulen := int(head[1])
	rest := make([]byte, ulen+1)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return fmt.Errorf("read auth body: %w", err)
	}
	uname := string(rest[:ulen])
	plen := int(rest[ulen])
	pass := make([]byte, plen)
	if _, err := io.ReadFull(conn, pass); err != nil {
		return fmt.Errorf("read auth password: %w", err)
	}
	if uname != user || string(pass) != password {
		_, _ = conn.Write([]byte{0x01, 0x01})
		return errors.New("authentication failed")
	}
	if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
		return fmt.Errorf("write auth reply: %w", err)
	}
	return nil
}

// socks5ReadRequest parses a CONNECT request and returns the target address
// in host:port form. No reply is sent here except for unsupported
// command/address-type errors; the caller dials first and then replies.
func socks5ReadRequest(conn net.Conn) (string, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return "", fmt.Errorf("read request header: %w", err)
	}
	if head[0] != socks5Version {
		return "", fmt.Errorf("unsupported socks version %d", head[0])
	}
	if head[1] != socks5CmdConnect {
		_ = socks5WriteReply(conn, socks5RepCmdNotSupported, nil)
		return "", fmt.Errorf("unsupported command %d", head[1])
	}

	var host string
	switch head[3] {
	case socks5AtypIP4:
		buf := make([]byte, net.IPv4len)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return "", fmt.Errorf("read ipv4 address: %w", err)
		}
		host = net.IP(buf).String()
	case socks5AtypIP6:
		buf := make([]byte, net.IPv6len)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return "", fmt.Errorf("read ipv6 address: %w", err)
		}
		host = net.IP(buf).String()
	case socks5AtypDomain:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return "", fmt.Errorf("read domain length: %w", err)
		}
		buf := make([]byte, int(lenBuf[0]))
		if _, err := io.ReadFull(conn, buf); err != nil {
			return "", fmt.Errorf("read domain: %w", err)
		}
		host = string(buf)
	default:
		_ = socks5WriteReply(conn, socks5RepAtypNotSupported, nil)
		return "", fmt.Errorf("unsupported address type %d", head[3])
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBuf); err != nil {
		return "", fmt.Errorf("read port: %w", err)
	}
	port := binary.BigEndian.Uint16(portBuf)
	return net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

// socks5WriteReply sends a CONNECT reply. bindAddr may be nil, in which case
// a zero IPv4 address is reported.
func socks5WriteReply(conn net.Conn, rep byte, bindAddr *net.TCPAddr) error {
	reply := []byte{socks5Version, rep, 0x00, socks5AtypIP4, 0, 0, 0, 0, 0, 0}
	if bindAddr != nil {
		if ip4 := bindAddr.IP.To4(); ip4 != nil {
			copy(reply[4:8], ip4)
		} else if ip16 := bindAddr.IP.To16(); ip16 != nil {
			reply = make([]byte, 4+net.IPv6len+2)
			reply[0] = socks5Version
			reply[1] = rep
			reply[3] = socks5AtypIP6
			copy(reply[4:20], ip16)
		}
		binary.BigEndian.PutUint16(reply[len(reply)-2:], uint16(bindAddr.Port))
	}
	_, err := conn.Write(reply)
	return err
}

// socks5RepForDialErr maps a dial error to the closest SOCKS5 reply code.
func socks5RepForDialErr(err error) byte {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return socks5RepConnRefused
	case errors.Is(err, syscall.EHOSTUNREACH):
		return socks5RepHostUnreachable
	case errors.Is(err, syscall.ENETUNREACH):
		return socks5RepNetworkUnreachable
	case os.IsTimeout(err):
		return socks5RepHostUnreachable
	default:
		return socks5RepGeneralFailure
	}
}
