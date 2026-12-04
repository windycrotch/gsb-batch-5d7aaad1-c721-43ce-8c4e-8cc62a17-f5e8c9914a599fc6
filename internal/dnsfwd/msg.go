package dnsfwd

import (
	"errors"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// maxUDP is the EDNS0 UDP payload size we advertise and the largest UDP
// reply we send (DNS flag day 2020: no fragmentation).
const maxUDP = 1232

// staleTTL is the TTL of answers served from an expired entry (RFC 8767).
const staleTTL = 30

// key identifies a cache entry.
type key struct {
	name  string // lower-case FQDN
	qtype dnsmessage.Type
	class dnsmessage.Class
	do    bool // DNSSEC OK: answers with and without RRSIGs differ
}

func keyOf(q dnsmessage.Question, do bool) key {
	return key{name: strings.ToLower(q.Name.String()), qtype: q.Type, class: q.Class, do: do}
}

// answer is an upstream result without the OPT record: what is cached.
type answer struct {
	rcode       dnsmessage.RCode
	answers     []dnsmessage.Resource
	authorities []dnsmessage.Resource
	additionals []dnsmessage.Resource
}

// query is a parsed client request.
type query struct {
	id      uint16
	q       dnsmessage.Question
	rd      bool
	opcode  dnsmessage.OpCode
	edns    bool
	udpSize int
	do      bool
}

var errNoQuestion = errors.New("query without exactly one question")

// parseQuery parses a client request. The header is returned even when the
// rest is malformed (for a FORMERR reply).
func parseQuery(b []byte) (query, error) {
	var m dnsmessage.Message
	if err := m.Unpack(b); err != nil {
		var p dnsmessage.Parser
		h, herr := p.Start(b)
		if herr != nil {
			return query{}, herr
		}
		return query{id: h.ID, rd: h.RecursionDesired, opcode: h.OpCode}, err
	}
	q := query{id: m.Header.ID, rd: m.Header.RecursionDesired, opcode: m.Header.OpCode, udpSize: 512}
	for _, r := range m.Additionals {
		if r.Header.Type == dnsmessage.TypeOPT {
			q.edns, q.udpSize, q.do = true, int(r.Header.Class), r.Header.DNSSECAllowed()
		}
	}
	if len(m.Questions) != 1 {
		return q, errNoQuestion
	}
	q.q = m.Questions[0]
	return q, nil
}

// answerOf strips the header and OPT record off an upstream reply.
func answerOf(m *dnsmessage.Message) *answer {
	a := &answer{rcode: m.Header.RCode, answers: m.Answers, authorities: m.Authorities}
	for _, r := range m.Additionals {
		if r.Header.Type != dnsmessage.TypeOPT {
			a.additionals = append(a.additionals, r)
		}
	}
	return a
}

// copyResources copies rs with every TTL passed through ttl.
func copyResources(rs []dnsmessage.Resource, ttl func(uint32) uint32) []dnsmessage.Resource {
	if len(rs) == 0 {
		return nil
	}
	out := make([]dnsmessage.Resource, len(rs))
	for i, r := range rs {
		r.Header.TTL = ttl(r.Header.TTL)
		out[i] = r
	}
	return out
}

// withTTL returns a copy of a with every TTL passed through ttl.
func (a *answer) withTTL(ttl func(uint32) uint32) *answer {
	return &answer{rcode: a.rcode, answers: copyResources(a.answers, ttl),
		authorities: copyResources(a.authorities, ttl), additionals: copyResources(a.additionals, ttl)}
}

// elapsedTTL returns a TTL function subtracting the time an entry spent in
// the cache (never below 0).
func elapsedTTL(elapsed time.Duration) func(uint32) uint32 {
	s := uint32(elapsed / time.Second)
	return func(t uint32) uint32 {
		if t <= s {
			return 0
		}
		return t - s
	}
}

func fixedTTL(v uint32) func(uint32) uint32 { return func(uint32) uint32 { return v } }

// reply packs the answer for q. UDP replies larger than the client accepts
// are truncated (TC set, sections dropped) so the client retries over TCP.
func reply(q query, a *answer, udp bool) ([]byte, error) {
	m := dnsmessage.Message{
		Header: dnsmessage.Header{ID: q.id, Response: true, OpCode: q.opcode, RecursionDesired: q.rd,
			RecursionAvailable: true, RCode: a.rcode},
		Questions:   []dnsmessage.Question{q.q},
		Answers:     a.answers,
		Authorities: a.authorities,
		Additionals: a.additionals,
	}
	if q.edns {
		m.Additionals = append(append([]dnsmessage.Resource{}, a.additionals...), optRecord(q.do))
	}
	b, err := m.Pack()
	if err != nil || !udp || len(b) <= udpLimit(q) {
		return b, err
	}
	m.Header.Truncated = true
	m.Answers, m.Authorities, m.Additionals = nil, nil, nil
	if q.edns {
		m.Additionals = []dnsmessage.Resource{optRecord(q.do)}
	}
	return m.Pack()
}

// udpLimit is the largest UDP reply the client accepts (capped at maxUDP).
func udpLimit(q query) int {
	if !q.edns || q.udpSize < 512 {
		return 512
	}
	return min(q.udpSize, maxUDP)
}

// rcodeReply is an empty reply with rcode (errors, REFUSED, NOTIMP).
func rcodeReply(q query, rcode dnsmessage.RCode) []byte {
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: q.id, Response: true, OpCode: q.opcode,
		RecursionDesired: q.rd, RecursionAvailable: true, RCode: rcode}}
	if q.q.Name.Length > 0 {
		m.Questions = []dnsmessage.Question{q.q}
	}
	if q.edns {
		m.Additionals = []dnsmessage.Resource{optRecord(q.do)}
	}
	b, _ := m.Pack()
	return b
}

func optRecord(do bool) dnsmessage.Resource {
	var h dnsmessage.ResourceHeader
	_ = h.SetEDNS0(maxUDP, dnsmessage.RCodeSuccess, do)
	return dnsmessage.Resource{Header: h, Body: &dnsmessage.OPTResource{}}
}

// upstreamQuery packs the query the forwarder sends upstream.
func upstreamQuery(id uint16, q dnsmessage.Question, do bool) ([]byte, error) {
	m := dnsmessage.Message{
		Header:      dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions:   []dnsmessage.Question{q},
		Additionals: []dnsmessage.Resource{optRecord(do)},
	}
	return m.Pack()
}

// probeQuestion is the A question for name (made absolute).
func probeQuestion(name string) (dnsmessage.Question, error) {
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	n, err := dnsmessage.NewName(name)
	if err != nil {
		return dnsmessage.Question{}, err
	}
	return dnsmessage.Question{Name: n, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}, nil
}

// hasType reports whether rs holds a record of type t.
func hasType(rs []dnsmessage.Resource, t dnsmessage.Type) bool {
	for _, r := range rs {
		if r.Header.Type == t {
			return true
		}
	}
	return false
}

// sameQuestion: a reply answers q (names compare case-insensitively).
func sameQuestion(m *dnsmessage.Message, q dnsmessage.Question) bool {
	if len(m.Questions) != 1 {
		return false
	}
	g := m.Questions[0]
	return g.Type == q.Type && g.Class == q.Class && strings.EqualFold(g.Name.String(), q.Name.String())
}
