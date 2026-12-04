package dnsfwd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Exchanger sends one query to one upstream server and returns its reply
// (a Strategy: plain DNS over UDP with TCP fallback today; DoT/DoH later).
type Exchanger interface {
	Exchange(ctx context.Context, server string, q dnsmessage.Question, do bool) (*dnsmessage.Message, error)
}

// Result classes of an upstream attempt (metrics label "result").
const (
	ResultOK        = "ok"
	ResultTimeout   = "timeout"
	ResultServfail  = "servfail"
	ResultRefused   = "refused"
	ResultTruncated = "truncated" // UDP reply truncated: retried over TCP
	ResultError     = "error"
)

// errTruncated: a UDP reply with TC set; the caller retries over TCP.
var errTruncated = errors.New("truncated")

// PlainDNS is classic DNS: UDP, and TCP when the UDP reply is truncated.
type PlainDNS struct {
	Dialer  net.Dialer
	OnRetry func(server string) // called when a truncated reply is retried over TCP (metrics)
}

// Exchange implements Exchanger.
func (p *PlainDNS) Exchange(ctx context.Context, server string, q dnsmessage.Question, do bool) (*dnsmessage.Message, error) {
	m, err := p.exchange(ctx, "udp", server, q, do)
	if errors.Is(err, errTruncated) {
		if p.OnRetry != nil {
			p.OnRetry(server)
		}
		return p.exchange(ctx, "tcp", server, q, do)
	}
	return m, err
}

func (p *PlainDNS) exchange(ctx context.Context, network, server string, q dnsmessage.Question, do bool) (*dnsmessage.Message, error) {
	id := uint16(rand.Uint32())
	b, err := upstreamQuery(id, q, do)
	if err != nil {
		return nil, err
	}
	conn, err := p.Dialer.DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if network == "tcp" {
		return tcpRoundTrip(conn, b, id, q)
	}
	return udpRoundTrip(conn, b, id, q)
}

// udpRoundTrip sends b and reads replies until one matches id and q
// (late or spoofed replies are skipped).
func udpRoundTrip(conn net.Conn, b []byte, id uint16, q dnsmessage.Question) (*dnsmessage.Message, error) {
	if _, err := conn.Write(b); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		var m dnsmessage.Message
		if m.Unpack(buf[:n]) != nil || m.Header.ID != id || !m.Header.Response || !sameQuestion(&m, q) {
			continue
		}
		if m.Header.Truncated {
			return nil, errTruncated
		}
		return &m, nil
	}
}

func tcpRoundTrip(conn net.Conn, b []byte, id uint16, q dnsmessage.Question) (*dnsmessage.Message, error) {
	if err := writeTCP(conn, b); err != nil {
		return nil, err
	}
	resp, err := readTCP(conn)
	if err != nil {
		return nil, err
	}
	var m dnsmessage.Message
	if err := m.Unpack(resp); err != nil {
		return nil, err
	}
	if m.Header.ID != id || !sameQuestion(&m, q) {
		return nil, errors.New("reply does not match the query")
	}
	return &m, nil
}

// writeTCP writes one length-prefixed DNS message.
func writeTCP(w io.Writer, b []byte) error {
	if len(b) > 65535 {
		return errors.New("message too large")
	}
	out := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(out, uint16(len(b)))
	copy(out[2:], b)
	_, err := w.Write(out)
	return err
}

// readTCP reads one length-prefixed DNS message.
func readTCP(r io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err := io.ReadFull(r, b)
	return b, err
}

// classify maps an attempt's outcome to a result label.
func classify(m *dnsmessage.Message, err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ResultTimeout
	case err != nil:
		return ResultError
	case m.Header.RCode == dnsmessage.RCodeServerFailure:
		return ResultServfail
	case m.Header.RCode == dnsmessage.RCodeRefused:
		return ResultRefused
	}
	return ResultOK
}

// RetryConfig is how upstreams are queried (host-wide).
type RetryConfig struct {
	Timeout  time.Duration // per attempt
	Attempts int           // per query, rotating across the servers
}

// Observer receives upstream and query outcomes (metrics; may be nil).
type Observer interface {
	Upstream(server, result string, d time.Duration)
}

// upstreams queries the server list with retry and failover.
type upstreams struct {
	servers func() []string
	ex      Exchanger
	retry   RetryConfig
	obs     Observer
	sleep   func(context.Context, time.Duration) error
}

// resolve returns the first usable answer (NOERROR or NXDOMAIN) or an error
// after all attempts. Attempt i uses server i mod len, so a dead first
// server costs one timeout, not all of them.
func (u *upstreams) resolve(ctx context.Context, q dnsmessage.Question, do bool) (*answer, error) {
	servers := u.servers()
	if len(servers) == 0 {
		return nil, errors.New("no upstream DNS servers")
	}
	attempts := max(1, u.retry.Attempts)
	var last error
	for i := 0; i < attempts; i++ {
		if i > 0 && i >= len(servers) {
			if err := u.sleep(ctx, time.Duration(i-len(servers)+1)*50*time.Millisecond); err != nil {
				return nil, err
			}
		}
		s := servers[i%len(servers)]
		m, err := u.attempt(ctx, s, q, do)
		if err == nil {
			return answerOf(m), nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("all %d upstream attempts failed: %w", attempts, last)
}

// attempt runs one exchange with the per-attempt timeout; SERVFAIL and
// REFUSED count as failures.
func (u *upstreams) attempt(ctx context.Context, s string, q dnsmessage.Question, do bool) (*dnsmessage.Message, error) {
	actx, cancel := context.WithTimeout(ctx, u.retry.Timeout)
	defer cancel()
	start := time.Now()
	m, err := u.ex.Exchange(actx, s, q, do)
	res := classify(m, err)
	if u.obs != nil {
		u.obs.Upstream(s, res, time.Since(start))
	}
	switch res {
	case ResultOK:
		return m, nil
	case ResultServfail, ResultRefused:
		return nil, fmt.Errorf("%s: %s", s, res)
	}
	return nil, fmt.Errorf("%s: %w", s, err)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
