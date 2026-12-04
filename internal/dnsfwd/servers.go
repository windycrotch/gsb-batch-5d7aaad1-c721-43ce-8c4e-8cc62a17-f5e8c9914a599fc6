package dnsfwd

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// UpstreamHost is the upstream list entry meaning "what the host uses".
const UpstreamHost = "host"

// ParseUpstream validates one dns.upstreams entry: "host" or an IPv4
// address with an optional port (hostnames are refused: they would need
// DNS to find DNS).
func ParseUpstream(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == UpstreamHost {
		return s, nil
	}
	host, port := s, "53"
	if h, p, err := net.SplitHostPort(s); err == nil {
		host, port = h, p
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return "", fmt.Errorf("dns.upstreams: %q is not \"host\" or an IPv4 address[:port] (hostnames are refused)", s)
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return "", fmt.Errorf("dns.upstreams: %q is a loopback/unspecified address (the host's stub resolver: use \"host\", which reads its uplinks)", s)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

// HostSource reads the host's upstream servers (resolver files).
type HostSource func() []netip.Addr

// ServerList resolves the configured upstreams to "ip:port" servers,
// re-reading the host's files at most every interval. OnChange is called
// (with the new list) when the effective list changes (cache flush, log).
type ServerList struct {
	entries  []string // validated: "host" or ip:port
	host     HostSource
	interval time.Duration
	now      func() time.Time
	OnChange func(old, cur []string)

	mu     sync.Mutex
	cur    []string
	readAt time.Time
}

// FixedServers is a list of literal "ip:port" servers, unvalidated (tests).
func FixedServers(servers ...string) *ServerList {
	return &ServerList{entries: servers, interval: time.Hour, now: time.Now}
}

// NewServerList validates entries (see ParseUpstream).
func NewServerList(entries []string, host HostSource, interval time.Duration) (*ServerList, error) {
	l := &ServerList{host: host, interval: interval, now: time.Now}
	for _, e := range entries {
		v, err := ParseUpstream(e)
		if err != nil {
			return nil, err
		}
		l.entries = append(l.entries, v)
	}
	if len(l.entries) == 0 {
		return nil, fmt.Errorf("dns.upstreams: empty (use [host])")
	}
	return l, nil
}

// Servers returns the current list (Options.Servers).
func (l *ServerList) Servers() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.cur != nil && now.Sub(l.readAt) < l.interval {
		return l.cur
	}
	l.readAt = now
	next := l.expand()
	if l.cur != nil && !slices.Equal(next, l.cur) && l.OnChange != nil {
		l.OnChange(l.cur, next)
	}
	if len(next) > 0 || l.cur == nil {
		l.cur = next // keep the last good list if the host files are briefly empty
	}
	return l.cur
}

func (l *ServerList) expand() []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, e := range l.entries {
		if e != UpstreamHost {
			add(e)
			continue
		}
		if l.host == nil {
			continue
		}
		for _, ip := range l.host() {
			add(net.JoinHostPort(ip.String(), "53"))
		}
	}
	return out
}
