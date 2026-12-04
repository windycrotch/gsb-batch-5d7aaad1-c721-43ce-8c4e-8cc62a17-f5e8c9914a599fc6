package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// httpTransport: smart HTTP, protocol v2 (Git-Protocol header), basic auth.
type httpTransport struct {
	base     string // repository URL without trailing slash
	user     string
	password string
	client   *http.Client
}

func (t *httpTransport) do(ctx context.Context, method, url string, body []byte, ctype string) (io.ReadCloser, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("User-Agent", "git/2.0 (gha-configuration)")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
		req.Header.Set("Accept", "application/x-git-upload-pack-result")
	}
	if t.password != "" || t.user != "" {
		req.SetBasicAuth(t.user, t.password)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("git: %s %s: %w", method, t.base, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("git: %s: authentication failed (HTTP %d)", t.base, resp.StatusCode)
		case http.StatusNotFound:
			return nil, fmt.Errorf("git: %s: repository not found (HTTP 404; also when the token can't see it)", t.base)
		}
		return nil, fmt.Errorf("git: %s: HTTP %d", t.base, resp.StatusCode)
	}
	return resp.Body, nil
}

func (t *httpTransport) advertise(ctx context.Context) (io.ReadCloser, error) {
	rc, err := t.do(ctx, http.MethodGet, t.base+"/info/refs?service=git-upload-pack", nil, "")
	if err != nil {
		return nil, err
	}
	// smart HTTP prefixes "# service=git-upload-pack" + flush; v2 servers
	// may or may not (git-http-backend does for v0 only). Skip it if there.
	return skipServiceHeader(rc)
}

func (t *httpTransport) request(ctx context.Context, body []byte) (io.ReadCloser, error) {
	return t.do(ctx, http.MethodPost, t.base+"/git-upload-pack", body, "application/x-git-upload-pack-request")
}

// skipServiceHeader drops a leading "# service=..." pkt-line and its flush.
func skipServiceHeader(rc io.ReadCloser) (io.ReadCloser, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(rc, hdr[:]); err != nil {
		rc.Close()
		return nil, fmt.Errorf("git: capability advertisement: %w", err)
	}
	peek := make([]byte, 0, 64)
	pr := newPktReader(io.MultiReader(bytes.NewReader(hdr[:]), rc))
	kind, b, err := pr.next()
	if err != nil {
		rc.Close()
		return nil, err
	}
	if kind == pktData && strings.HasPrefix(string(b), "# service=") {
		if k, _, err := pr.next(); err != nil || k != pktFlush {
			rc.Close()
			return nil, fmt.Errorf("git: malformed service header")
		}
		return readCloser{io.MultiReader(pr.r), rc}, nil
	}
	// not a header: replay this pkt-line
	peek = append(peek, []byte(fmt.Sprintf("%04x", len(b)+4))...)
	if kind != pktData {
		peek = []byte(fmt.Sprintf("%04x", kind))
	} else {
		peek = append(peek, b...)
	}
	return readCloser{io.MultiReader(bytes.NewReader(peek), pr.r), rc}, nil
}

type readCloser struct {
	io.Reader
	c io.Closer
}

func (r readCloser) Close() error { return r.c.Close() }
