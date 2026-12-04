package dnsfwd

import (
	"context"
	"sort"

	"golang.org/x/net/dns/dnsmessage"
)

// AAAAPolicy decides what a client sees for AAAA (and HTTPS/SVCB ipv6hint)
// on the IPv4-only runner network (rfc GHA-018 §4.2.6). Strategy;
// implementations register by name (Open/Closed: a new mode is a new type).
type AAAAPolicy interface {
	// Filter returns the answer to send for q. a is the cached/upstream
	// answer (never modified). hasA reports whether the name has an A
	// record (resolved through the cache on demand; error = unknown).
	Filter(ctx context.Context, q dnsmessage.Question, a *answer, hasA func(context.Context) (bool, error)) (*answer, bool)
}

// Names of the built-in policies (config runner.dns.aaaa).
const (
	PolicyOnlyIfNoA = "onlyIfNoA"
	PolicyStrip     = "strip"
	PolicyPass      = "pass"
)

var policies = map[string]AAAAPolicy{
	PolicyOnlyIfNoA: onlyIfNoA{},
	PolicyStrip:     strip{},
	PolicyPass:      pass{},
}

// Policy returns a registered policy (nil if unknown).
func Policy(name string) AAAAPolicy { return policies[name] }

// PolicyNames lists the registered policies (config validation, help).
func PolicyNames() []string {
	out := make([]string, 0, len(policies))
	for n := range policies {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// pass changes nothing (the behaviour before GHA-018).
type pass struct{}

func (pass) Filter(_ context.Context, _ dnsmessage.Question, a *answer, _ func(context.Context) (bool, error)) (*answer, bool) {
	return a, false
}

// strip: AAAA is always NODATA, ipv6hint removed (dnsmasq filter-AAAA).
type strip struct{}

func (strip) Filter(_ context.Context, q dnsmessage.Question, a *answer, _ func(context.Context) (bool, error)) (*answer, bool) {
	return filterV6(q, a)
}

// onlyIfNoA: AAAA only for names that have no A record (BIND's
// filter-aaaa-on-v4). A exists -> NODATA; A unknown (lookup failed) ->
// SERVFAIL, never the AAAA alone. IPv6-only names still resolve.
type onlyIfNoA struct{}

func (onlyIfNoA) Filter(ctx context.Context, q dnsmessage.Question, a *answer, hasA func(context.Context) (bool, error)) (*answer, bool) {
	switch q.Type {
	case dnsmessage.TypeHTTPS, dnsmessage.TypeSVCB:
		return filterV6(q, a) // a hint to IPv6 is never useful here
	case dnsmessage.TypeAAAA:
	default:
		return a, false
	}
	if a.rcode != dnsmessage.RCodeSuccess || !hasType(a.answers, dnsmessage.TypeAAAA) {
		return a, false
	}
	ok, err := hasA(ctx)
	switch {
	case err != nil:
		return &answer{rcode: dnsmessage.RCodeServerFailure}, true
	case ok:
		return filterV6(q, a)
	}
	return a, false
}

// filterV6 removes AAAA records (keeping the CNAME chain) and ipv6hint
// params; RRSIGs of the touched set are dropped with it. Reports whether
// anything changed.
func filterV6(q dnsmessage.Question, a *answer) (*answer, bool) {
	switch q.Type {
	case dnsmessage.TypeAAAA:
		if !hasType(a.answers, dnsmessage.TypeAAAA) {
			return a, false
		}
		out := &answer{rcode: a.rcode, authorities: a.authorities, additionals: dropType(a.additionals, dnsmessage.TypeAAAA)}
		out.answers = dropType(a.answers, dnsmessage.TypeAAAA)
		return out, true
	case dnsmessage.TypeHTTPS, dnsmessage.TypeSVCB:
		return dropHints(a)
	}
	return a, false
}

// typeRRSIG is not named in dnsmessage.
const typeRRSIG dnsmessage.Type = 46

func dropType(rs []dnsmessage.Resource, t dnsmessage.Type) []dnsmessage.Resource {
	var out []dnsmessage.Resource
	for _, r := range rs {
		if r.Header.Type != t && r.Header.Type != typeRRSIG {
			out = append(out, r)
		}
	}
	return out
}

// dropHints removes the ipv6hint param from HTTPS/SVCB records.
func dropHints(a *answer) (*answer, bool) {
	changed := false
	out := make([]dnsmessage.Resource, 0, len(a.answers))
	for _, r := range a.answers {
		switch b := r.Body.(type) {
		case *dnsmessage.HTTPSResource:
			if _, ok := b.GetParam(dnsmessage.SVCParamIPv6Hint); ok {
				c := *b
				c.Params = append([]dnsmessage.SVCParam{}, b.Params...)
				c.DeleteParam(dnsmessage.SVCParamIPv6Hint)
				r.Body, changed = &c, true
			}
		case *dnsmessage.SVCBResource:
			if _, ok := b.GetParam(dnsmessage.SVCParamIPv6Hint); ok {
				c := *b
				c.Params = append([]dnsmessage.SVCParam{}, b.Params...)
				c.DeleteParam(dnsmessage.SVCParamIPv6Hint)
				r.Body, changed = &c, true
			}
		}
		if r.Header.Type != typeRRSIG || !changed {
			out = append(out, r)
		}
	}
	if !changed {
		return a, false
	}
	return &answer{rcode: a.rcode, answers: out, authorities: a.authorities, additionals: a.additionals}, true
}
