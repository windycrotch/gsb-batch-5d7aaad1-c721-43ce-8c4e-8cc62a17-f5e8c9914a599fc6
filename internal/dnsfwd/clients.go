package dnsfwd

import (
	"net/netip"
	"sync"
	"time"
)

// Client is one registered runner: its runner config's identity in metrics
// and its AAAA policy (rfc GHA-018 §9 Q5: nothing that changes what a name
// resolves to).
type Client struct {
	Profile  string `json:"profile"`
	ScaleSet string `json:"scaleSet"`
	Driver   string `json:"driver"`
	AAAA     string `json:"aaaa"`
}

// seen tracks one registered runner's activity (silent-runner check).
type seen struct {
	Client
	since     time.Time // registered
	lastQuery time.Time // zero = never asked
}

// Clients maps runner IPs to their runner config (set by the daemon over
// the control socket).
type Clients struct {
	mu   sync.RWMutex
	byIP map[netip.Addr]*seen
	def  Client // unknown sources on the runner subnet
	now  func() time.Time
}

// NewClients returns an empty map; def applies to unknown sources.
func NewClients(def Client) *Clients {
	return &Clients{byIP: map[netip.Addr]*seen{}, def: def, now: time.Now}
}

// Set registers (or updates) one runner. A runner already known with the
// same config keeps its history.
func (c *Clients) Set(ip netip.Addr, cl Client) {
	c.mu.Lock()
	c.setLocked(ip, cl)
	c.mu.Unlock()
}

func (c *Clients) setLocked(ip netip.Addr, cl Client) {
	if s, ok := c.byIP[ip]; ok && s.Client == cl {
		return
	}
	c.byIP[ip] = &seen{Client: cl, since: c.now()}
}

// Delete unregisters one runner.
func (c *Clients) Delete(ip netip.Addr) {
	c.mu.Lock()
	delete(c.byIP, ip)
	c.mu.Unlock()
}

// Sync replaces the whole set (daemon re-sync); runners kept keep their history.
func (c *Clients) Sync(all map[netip.Addr]Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ip := range c.byIP {
		if _, ok := all[ip]; !ok {
			delete(c.byIP, ip)
		}
	}
	for ip, cl := range all {
		c.setLocked(ip, cl)
	}
}

// Lookup returns the runner config of ip (and notes the query); known=false
// gives the default.
func (c *Clients) Lookup(ip netip.Addr) (Client, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.byIP[ip]
	if !ok {
		return c.def, false
	}
	s.lastQuery = c.now()
	return s.Client, true
}

// Len is the number of registered runners.
func (c *Clients) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.byIP)
}

// Silent counts runners registered longer than grace that never sent a
// query: every runner resolves GitHub within seconds of starting, so these
// can't reach the forwarder (firewall rule gone, wrong address) and are
// resolving through the fallback or not at all.
func (c *Clients) Silent(grace time.Duration) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cut := c.now().Add(-grace)
	n := 0
	for _, s := range c.byIP {
		if s.lastQuery.IsZero() && s.since.Before(cut) {
			n++
		}
	}
	return n
}

// Known reports whether ip is a registered runner (no side effects).
func (c *Clients) Known(ip netip.Addr) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.byIP[ip]
	return ok
}
