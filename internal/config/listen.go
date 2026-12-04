package config

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ListenAuto is the listen value meaning "the runner network's gateway IP"
// (rfc GHA-020); "auto:<port>" picks the port.
const ListenAuto = "auto"

// ListenSpec is a parsed dns.listen / registryCache.listen.
type ListenSpec struct {
	Auto bool
	Addr netip.AddrPort // explicit address (Auto: only the port is set)
}

// ParseListen parses "auto", "auto:<port>" or an IPv4 "ip:port"; port is
// the default for "auto". The unspecified address (0.0.0.0) is refused:
// these services must never answer on every interface.
func ParseListen(key, v string, port uint16) (ListenSpec, error) {
	if v == ListenAuto {
		return ListenSpec{Auto: true, Addr: netip.AddrPortFrom(netip.Addr{}, port)}, nil
	}
	if p, ok := strings.CutPrefix(v, ListenAuto+":"); ok {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return ListenSpec{}, fmt.Errorf("%s: %q: bad port", key, v)
		}
		return ListenSpec{Auto: true, Addr: netip.AddrPortFrom(netip.Addr{}, uint16(n))}, nil
	}
	ap, err := netip.ParseAddrPort(v)
	switch {
	case err != nil || !ap.Addr().Is4() || ap.Port() == 0:
		return ListenSpec{}, fmt.Errorf("%s: %q must be auto, auto:<port> or IPv4 ip:port (the runner network's gateway IP)", key, v)
	case ap.Addr().IsUnspecified():
		return ListenSpec{}, fmt.Errorf("%s: %q would answer on every interface; use auto (the runner network's gateway IP)", key, v)
	}
	return ListenSpec{Addr: ap}, nil
}

// Resolve returns the address to use on a runner network whose gateway is gw.
func (l ListenSpec) Resolve(gw netip.Addr) string {
	if l.Auto {
		return netip.AddrPortFrom(gw, l.Addr.Port()).String()
	}
	return l.Addr.String()
}

// Default ports of the auto listen addresses.
const (
	DNSPort           = 53
	RegistryCachePort = 5500
)

// ListenSpec parses dns.listen (validated at load).
func (d DNSConfig) ListenSpec() ListenSpec {
	l, _ := ParseListen("dns.listen", d.Listen, DNSPort)
	return l
}

// ListenSpec parses registryCache.listen (validated at load).
func (g RegistryCacheConfig) ListenSpec() ListenSpec {
	l, _ := ParseListen("registryCache.listen", g.Listen, RegistryCachePort)
	return l
}

// ResolveListen replaces auto listen addresses with the runner network's
// gateway IP (the daemon calls it right after detecting the network; the
// services get the result announced, rfc GHA-020). Explicit addresses stay.
func (r *Resolved) ResolveListen(gw netip.Addr) {
	r.DNS.Listen = r.DNS.ListenSpec().Resolve(gw)
	r.RegistryCache.Listen = r.RegistryCache.ListenSpec().Resolve(gw)
}

// ListenHost is the host part of a resolved listen address ("" when unresolved).
func ListenHost(v string) string {
	h, _, err := net.SplitHostPort(v)
	if err != nil || h == ListenAuto {
		return ""
	}
	return h
}
