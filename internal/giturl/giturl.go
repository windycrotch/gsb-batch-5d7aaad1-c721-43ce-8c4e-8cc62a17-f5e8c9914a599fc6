// Package giturl parses and normalizes repository links before they are used
// for a clone. It is deliberately strict: only HTTPS links to an allowed host
// are accepted, and only plain path components.
package giturl

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// RepoRef is the normalized form of a repository link. Owner is the full
// namespace and may contain slashes for hosts with nested groups, such as
// GitLab. Name is always the last path component.
type RepoRef struct {
	Host  string
	Owner string
	Name  string
	URL   string
}

// Options controls which links Parse accepts.
type Options struct {
	AllowedHosts []string
	AllowPrivate bool
}

// componentPattern matches safe owner, group and repository names. Starting
// with an alphanumeric character also rules out names such as "." and "-repo".
var componentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

var (
	hostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	portPattern = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// BuiltInHosts are the public hosts RepoHerder always allows.
var BuiltInHosts = []string{"github.com", "gitlab.com", "codeberg.org"}

// DefaultHosts are the built-in hosts plus their www forms.
var DefaultHosts = []string{
	"github.com",
	"www.github.com",
	"gitlab.com",
	"www.gitlab.com",
	"codeberg.org",
	"www.codeberg.org",
}

// noNestedGroups lists hosts that only ever use owner/repository paths.
var noNestedGroups = map[string]bool{
	"github.com":   true,
	"codeberg.org": true,
}

// nestedWrappers are path segments added by web UIs when someone copies a link
// from a file or branch view. They must never become part of a namespace.
var nestedWrappers = map[string]bool{
	"tree": true, "blob": true, "src": true, "commits": true, "commit": true,
	"issues": true, "pulls": true, "merge": true, "merge_requests": true,
	"releases": true, "tags": true, "branches": true, "wiki": true,
	"actions": true, "settings": true, "raw": true, "archive": true,
	"edit": true, "new": true, "find": true, "search": true,
}

// publicHosts resolve without a DNS lookup because they are well known.
var publicHosts = map[string]bool{
	"github.com": true, "gitlab.com": true, "codeberg.org": true,
}

// Parse accepts a repository link and returns its canonical form. Defaults are
// used when allowed hosts is empty.
func Parse(raw string, allowedHosts []string) (RepoRef, error) {
	return ParseWithOptions(raw, Options{AllowedHosts: allowedHosts})
}

// ParseWithOptions is Parse with explicit private-host handling.
func ParseWithOptions(raw string, opts Options) (RepoRef, error) {
	if strings.ContainsAny(raw, "\r\n\t") {
		return RepoRef{}, fmt.Errorf("repository URL contains control characters")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return RepoRef{}, fmt.Errorf("repository URL is empty")
	}
	allowedHosts := opts.AllowedHosts
	if len(allowedHosts) == 0 {
		allowedHosts = DefaultHosts
	}

	// Be forgiving when someone pastes "github.com/owner/repo" instead of a
	// full URL, but never infer a scheme other than HTTPS.
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return RepoRef{}, fmt.Errorf("invalid repository URL: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return RepoRef{}, fmt.Errorf("repository URL must use HTTPS")
	}
	if parsed.User != nil {
		return RepoRef{}, fmt.Errorf("repository URL must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return RepoRef{}, fmt.Errorf("repository URL must not contain a query or fragment")
	}
	if strings.Contains(strings.ToLower(parsed.EscapedPath()), "%2f") {
		return RepoRef{}, fmt.Errorf("repository URL must not contain an encoded slash")
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return RepoRef{}, fmt.Errorf("repository URL must contain a host")
	}
	if strings.HasSuffix(host, ".") || !hostPattern.MatchString(host) {
		return RepoRef{}, fmt.Errorf("repository host %q is not supported", host)
	}

	port := parsed.Port()
	if port != "" && !validPort(port) {
		return RepoRef{}, fmt.Errorf("repository URL has an invalid port")
	}

	hostKey := host
	if port != "" {
		hostKey = host + ":" + port
	}
	// www.example.com and example.com are the same place. Use the short form
	// so the same repository cannot be added twice under two hosts.
	if strings.HasPrefix(host, "www.") {
		short := strings.TrimPrefix(host, "www.")
		shortKey := short
		if port != "" {
			shortKey = short + ":" + port
		}
		if hostAllowed(shortKey, allowedHosts) {
			hostKey = shortKey
		}
	}
	if !hostAllowed(hostKey, allowedHosts) {
		return RepoRef{}, fmt.Errorf("repository host %q is not supported", hostKey)
	}
	if err := checkLiteralHost(host, opts.AllowPrivate); err != nil {
		return RepoRef{}, err
	}

	path := strings.Trim(parsed.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return RepoRef{}, fmt.Errorf("repository URL must point to an owner and a repository")
	}
	if len(parts) > 8 {
		return RepoRef{}, fmt.Errorf("repository URL is too deeply nested")
	}
	if noNestedGroups[strings.TrimPrefix(host, "www.")] && len(parts) != 2 {
		return RepoRef{}, fmt.Errorf("repository URL must point to an owner and a repository")
	}
	for index, part := range parts {
		if !validComponent(part) {
			return RepoRef{}, fmt.Errorf("repository owner or name is invalid")
		}
		// The last component is the repository. A wrapper after at least two
		// namespace segments is a copied "repo/tree/main" style link, not a
		// nested group.
		if index >= 2 && index < len(parts)-1 && nestedWrappers[strings.ToLower(part)] {
			return RepoRef{}, fmt.Errorf("repository URL points at a file or branch view, not a repository")
		}
	}

	name := strings.TrimSuffix(parts[len(parts)-1], ".git")
	if !validComponent(name) {
		return RepoRef{}, fmt.Errorf("repository owner or name is invalid")
	}
	owner := strings.Join(parts[:len(parts)-1], "/")

	return RepoRef{
		Host:  hostKey,
		Owner: owner,
		Name:  name,
		URL:   "https://" + hostKey + "/" + owner + "/" + name,
	}, nil
}

func validComponent(value string) bool {
	return value != "." && value != ".." && len(value) <= 100 && componentPattern.MatchString(value)
}

func hostAllowed(host string, allowedHosts []string) bool {
	return ContainsHost(host, allowedHosts)
}

// ContainsHost reports whether host is in the list, case-insensitively.
func ContainsHost(host string, hosts []string) bool {
	for _, allowed := range hosts {
		if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(host)) {
			return true
		}
	}
	return false
}

// UniqueHosts merges lists, trims entries and drops case-insensitive
// duplicates while preserving order.
func UniqueHosts(lists ...[]string) []string {
	seen := make(map[string]bool)
	var hosts []string
	for _, list := range lists {
		for _, host := range list {
			host = strings.ToLower(strings.TrimSpace(host))
			if host == "" || seen[host] {
				continue
			}
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// ValidateHostEntry checks a hostname typed into the web UI. It accepts a
// hostname with an optional port and nothing else: no scheme, path, query or
// user information.
func ValidateHostEntry(raw string, allowPrivate bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("hostname is empty")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("hostname must not contain spaces")
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "/?#@") {
		return "", fmt.Errorf("enter only a hostname, such as git.example.com")
	}
	if strings.Count(raw, ":") > 1 {
		return "", fmt.Errorf("enter a hostname or hostname:port")
	}

	host := raw
	port := ""
	if before, after, found := strings.Cut(raw, ":"); found {
		host, port = before, after
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return "", fmt.Errorf("hostname is empty")
	}
	if strings.HasSuffix(host, ".") || !hostPattern.MatchString(host) || strings.Contains(host, "..") {
		return "", fmt.Errorf("hostname %q is not valid", host)
	}
	if port != "" && !validPort(port) {
		return "", fmt.Errorf("port must be a number between 1 and 65535")
	}
	if err := checkLiteralHost(host, allowPrivate); err != nil {
		return "", err
	}
	if port != "" {
		return host + ":" + port, nil
	}
	return host, nil
}

func validPort(port string) bool {
	if port == "" || !portPattern.MatchString(port) {
		return false
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

func checkLiteralHost(host string, allowPrivate bool) error {
	if allowPrivate {
		return nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("repository host %q is local; set REPOHERDER_ALLOW_PRIVATE_HOSTS=true to allow it", host)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil
	}
	if blockedIP(ip) {
		return fmt.Errorf("repository host resolves to a private or local address; set REPOHERDER_ALLOW_PRIVATE_HOSTS=true to allow it")
	}
	return nil
}

// ResolveHost checks the addresses a hostname currently resolves to. It is
// called when a repository is added so a hostname cannot point at loopback,
// link-local or private space unless the operator opted in. Built-in public
// hosts skip the lookup.
func ResolveHost(host string, allowPrivate bool) error {
	if allowPrivate {
		return nil
	}
	name := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		name = parsedHost
	}
	name = strings.Trim(name, "[]")
	if publicHosts[name] {
		return nil
	}
	if ip := net.ParseIP(name); ip != nil {
		if blockedIP(ip) {
			return fmt.Errorf("repository host resolves to a private or local address; set REPOHERDER_ALLOW_PRIVATE_HOSTS=true to allow it")
		}
		return nil
	}

	addresses, err := lookupIP(name)
	if err != nil {
		// Let git report an unreachable host; a failed lookup cannot connect.
		return nil
	}
	for _, address := range addresses {
		if blockedIP(address) {
			return fmt.Errorf("repository host %q resolves to a private or local address; set REPOHERDER_ALLOW_PRIVATE_HOSTS=true to allow it", name)
		}
	}
	return nil
}

// lookupIP is a variable so tests can avoid real DNS.
var lookupIP = net.LookupIP

func blockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// SetLookupIPForTest replaces the resolver and returns a restore function.
func SetLookupIPForTest(resolver func(string) ([]net.IP, error)) func() {
	previous := lookupIP
	lookupIP = resolver
	return func() { lookupIP = previous }
}
