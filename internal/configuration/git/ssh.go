package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshTransport: one SSH session per request, running
// "git-upload-pack '<path>'" with GIT_PROTOCOL=version=2. Key auth only;
// the host key must be in knownHosts (no trust on first use).
type sshTransport struct {
	addr, user, path string
	cfg              *ssh.ClientConfig
	dial             func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newSSHTransport(normURL, identity, key, knownHostsFile string) (*sshTransport, error) {
	u, err := url.Parse(normURL)
	if err != nil {
		return nil, err
	}
	if knownHostsFile == "" {
		return nil, errors.New("git source: ssh needs knownHosts (a known_hosts file; no trust on first use)")
	}
	if key == "" {
		return nil, errors.New("git source: ssh needs a private key (secret or secretFile)")
	}
	signer, err := ssh.ParsePrivateKey([]byte(key))
	if err != nil {
		return nil, errors.New("git source: ssh private key: cannot parse (passphrase-protected keys are not supported)")
	}
	hk, err := knownhosts.New(knownHostsFile)
	if err != nil {
		return nil, fmt.Errorf("git source: knownHosts: %w", err)
	}
	user := identity
	if user == "" {
		user = u.User.Username()
	}
	if user == "" {
		user = "git"
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "22")
	}
	return &sshTransport{
		addr: addr, user: user, path: strings.TrimPrefix(u.Path, "/"),
		cfg: &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: hk, Timeout: 30 * time.Second},
		dial: (&net.Dialer{}).DialContext,
	}, nil
}

func (t *sshTransport) advertise(ctx context.Context) (io.ReadCloser, error) { return t.run(ctx, nil) }

func (t *sshTransport) request(ctx context.Context, body []byte) (io.ReadCloser, error) {
	return t.run(ctx, body)
}

// run opens a session; with body nil it returns the advertisement, else it
// skips the advertisement, sends body and returns the response.
func (t *sshTransport) run(ctx context.Context, body []byte) (io.ReadCloser, error) {
	conn, err := t.dial(ctx, "tcp", t.addr)
	if err != nil {
		return nil, fmt.Errorf("git: ssh %s: %w", t.addr, err)
	}
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, t.addr, t.cfg)
	if err != nil {
		conn.Close()
		return nil, sshError(t.addr, err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	sess, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("git: ssh %s: session: %w", t.addr, err)
	}
	_ = sess.Setenv("GIT_PROTOCOL", "version=2") // servers that refuse env fall back to v0: caught by handshake
	stdin, _ := sess.StdinPipe()
	stdout, _ := sess.StdoutPipe()
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	if err := sess.Start("git-upload-pack '" + strings.ReplaceAll(t.path, "'", `'\''`) + "'"); err != nil {
		client.Close()
		return nil, fmt.Errorf("git: ssh %s: %w", t.addr, err)
	}
	closer := &sshCloser{sess: sess, client: client, stderr: &stderr}
	pr := newPktReader(stdout)
	if body == nil {
		return readCloser{&errOnEOF{r: pr.r, stderr: &stderr}, closer}, nil
	}
	if _, err := pr.lines(); err != nil { // the advertisement, again
		closer.Close()
		return nil, withStderr(fmt.Errorf("git: ssh %s: %w", t.addr, err), &stderr)
	}
	if _, err := stdin.Write(body); err != nil {
		closer.Close()
		return nil, err
	}
	return readCloser{&errOnEOF{r: pr.r, stderr: &stderr}, closer}, nil
}

type sshCloser struct {
	sess   *ssh.Session
	client *ssh.Client
	stderr *bytes.Buffer
}

func (c *sshCloser) Close() error {
	c.sess.Close()
	return c.client.Close()
}

// errOnEOF: an early EOF carries the server's stderr (e.g. "repository not found").
type errOnEOF struct {
	r      io.Reader
	stderr *bytes.Buffer
}

func (e *errOnEOF) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF && n == 0 && e.stderr.Len() > 0 {
		return 0, fmt.Errorf("git: server: %s", strings.TrimSpace(e.stderr.String()))
	}
	return n, err
}

func withStderr(err error, stderr *bytes.Buffer) error {
	if s := strings.TrimSpace(stderr.String()); s != "" {
		return fmt.Errorf("%w (%s)", err, s)
	}
	return err
}

func sshError(addr string, err error) error {
	var ke *knownhosts.KeyError
	if errors.As(err, &ke) {
		if len(ke.Want) == 0 {
			return fmt.Errorf("git: ssh %s: host not in knownHosts", addr)
		}
		return fmt.Errorf("git: ssh %s: HOST KEY MISMATCH (knownHosts has a different key)", addr)
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return fmt.Errorf("git: ssh %s: authentication failed (key not accepted)", addr)
	}
	return fmt.Errorf("git: ssh %s: %w", addr, err)
}
