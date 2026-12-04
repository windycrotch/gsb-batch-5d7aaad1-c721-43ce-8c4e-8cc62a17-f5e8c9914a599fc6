package configuration

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// NormalizeURL is the form origins are matched against (rfc CFG-001 §6):
// lowercase scheme and host, default port dropped, "user@host:path" (scp
// form) rewritten to "ssh://user@host/path", no password, no query or
// fragment, no trailing slash. Unsupported schemes are an error.
func NormalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if m := scpForm.FindStringSubmatch(s); m != nil {
		s = "ssh://" + m[1] + "@" + m[2] + "/" + strings.TrimPrefix(m[3], "/")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("source url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if defaultPorts[scheme] == "" {
		return "", fmt.Errorf("source url %q: scheme must be https or ssh", redact(raw))
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("source url %q: no host", redact(raw))
	}
	if port := u.Port(); port != "" && port != defaultPorts[scheme] {
		host = net.JoinHostPort(host, port)
	}
	user := ""
	if u.User != nil && u.User.Username() != "" {
		user = u.User.Username() + "@"
	}
	return scheme + "://" + user + host + strings.TrimSuffix(u.EscapedPath(), "/"), nil
}

var defaultPorts = map[string]string{"https": "443", "ssh": "22", "http": "80"}

var scpForm = regexp.MustCompile(`^([A-Za-z0-9._-]+)@([A-Za-z0-9.-]+):([^/].*|/.*)$`)

// redact drops a password from a URL for messages.
func redact(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			u.User = url.User(u.User.Username())
			return u.String()
		}
	}
	return raw
}

// Origins is a set of allowed source URLs: regular expressions matched,
// implicitly anchored (^…$), against NormalizeURL of a candidate.
type Origins struct{ res []*regexp.Regexp }

// NewOrigins compiles patterns; none = exactly bootstrap. The bootstrap URL
// itself must be allowed.
func NewOrigins(patterns []string, bootstrap string) (Origins, error) {
	norm, err := NormalizeURL(bootstrap)
	if err != nil {
		return Origins{}, err
	}
	if len(patterns) == 0 {
		patterns = []string{regexp.QuoteMeta(norm)}
	}
	var o Origins
	for _, p := range patterns {
		re, err := regexp.Compile(`^(?:` + p + `)$`)
		if err != nil {
			return Origins{}, fmt.Errorf("origin %q: %w", p, err)
		}
		o.res = append(o.res, re)
	}
	if !o.Allows(bootstrap) {
		return Origins{}, fmt.Errorf("source url %s is not allowed by the origins", norm)
	}
	return o, nil
}

// Allows reports whether raw (normalized) matches an origin.
func (o Origins) Allows(raw string) bool {
	n, err := NormalizeURL(raw)
	if err != nil {
		return false
	}
	for _, re := range o.res {
		if re.MatchString(n) {
			return true
		}
	}
	return false
}

// ErrOrigin: a document tried to move the source outside the origins.
var ErrOrigin = errors.New("configuration: source url not allowed by the origins")
