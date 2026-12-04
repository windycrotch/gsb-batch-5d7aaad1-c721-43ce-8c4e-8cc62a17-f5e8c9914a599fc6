package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/configuration"
)

// Source fetches one file at a ref from a git repository (configuration
// source type "git"). Settings: url, ref (default: the remote's HEAD), path,
// identity (HTTPS user / SSH user), secret (HTTPS token or SSH private key,
// PEM), secretFile, knownHosts (SSH, required).
type Source struct {
	URL, Ref, Path string
	Identity       string
	Secret         string // never logged
	KnownHosts     string // SSH known_hosts file
	HTTPClient     *http.Client
}

func init() {
	configuration.RegisterSource("git", func(s map[string]any) (configuration.Source, error) { return FromSettings(s) })
}

// FromSettings builds a Source from configuration settings.
func FromSettings(s map[string]any) (*Source, error) {
	str := func(k string) string { v, _ := s[k].(string); return v }
	src := &Source{URL: str("url"), Ref: str("ref"), Path: str("path"), Identity: str("identity"),
		Secret: str("secret"), KnownHosts: str("knownHosts")}
	if f := str("secretFile"); f != "" && src.Secret == "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("git source: secretFile: %w", err)
		}
		src.Secret = strings.TrimRight(string(b), "\r\n")
		if strings.Contains(src.Secret, "PRIVATE KEY") {
			src.Secret += "\n"
		}
	}
	if src.URL == "" || src.Path == "" {
		return nil, errors.New("git source: url and path are required")
	}
	if _, err := configuration.NormalizeURL(src.URL); err != nil {
		return nil, err
	}
	return src, nil
}

// Name: the normalized URL, ref and path (no secret).
func (s *Source) Name() string {
	u, _ := configuration.NormalizeURL(s.URL)
	ref := s.Ref
	if ref == "" {
		ref = "HEAD"
	}
	return "git:" + u + "@" + ref + ":" + s.Path
}

// Fetch returns the file and the commit id it came from.
func (s *Source) Fetch(ctx context.Context) ([]byte, string, error) {
	t, err := s.transport()
	if err != nil {
		return nil, "", err
	}
	f := &fetcher{t: t}
	doc, commit, err := f.fetchFile(ctx, s.Ref, s.Path)
	if err != nil {
		return nil, "", s.scrub(err)
	}
	return doc, commit, nil
}

func (s *Source) transport() (transport, error) {
	norm, err := configuration.NormalizeURL(s.URL)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(norm, "https://"), strings.HasPrefix(norm, "http://"):
		c := s.HTTPClient
		if c == nil {
			c = &http.Client{Timeout: 60 * time.Second}
		}
		user := s.Identity
		if user == "" && s.Secret != "" {
			user = "x-access-token"
		}
		return &httpTransport{base: strings.TrimSuffix(httpBase(s.URL), "/"), user: user, password: s.Secret, client: c}, nil
	case strings.HasPrefix(norm, "ssh://"):
		return newSSHTransport(norm, s.Identity, s.Secret, s.KnownHosts)
	}
	return nil, fmt.Errorf("git source: unsupported url %s", norm)
}

// httpBase: the URL without credentials, query or fragment.
func httpBase(raw string) string {
	n, err := configuration.NormalizeURL(raw)
	if err != nil {
		return raw
	}
	if i := strings.Index(n, "://"); i >= 0 {
		rest := n[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 && at < strings.Index(rest+"/", "/") {
			rest = rest[at+1:]
		}
		return n[:i+3] + rest
	}
	return n
}

// scrub removes the secret from an error message (defence in depth).
func (s *Source) scrub(err error) error {
	if s.Secret == "" || !strings.Contains(err.Error(), s.Secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), s.Secret, "***"))
}
