package localapi_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/testnet"
)

func get(t *testing.T, info localapi.Info, path, token, host string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+info.Addr+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func infoOf(t *testing.T, l *testnet.Live) localapi.Info {
	t.Helper()
	info, err := localapi.ReadInfo(filepath.Join(l.Dir, localapi.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// The web page is the launcher's: this listener serves the API only.
func TestNothingButTheAPIIsServed(t *testing.T) {
	nw := testnet.New(t)
	info := infoOf(t, nw.Founder)
	for _, p := range []string{"/", "/app.js", "/app.css", "/dashboard"} {
		if resp, _ := get(t, info, p, "", ""); resp.StatusCode != 404 {
			t.Errorf("%s: %d, want 404", p, resp.StatusCode)
		}
	}
	if resp, _ := get(t, info, "/", "", "evil.example:80"); resp.StatusCode != 403 {
		t.Fatalf("rebound host: %d", resp.StatusCode)
	}
}

func TestAPIStillNeedsTheTokenAndEveryAnswerHasSecurityHeaders(t *testing.T) {
	nw := testnet.New(t)
	info := infoOf(t, nw.Founder)
	for _, p := range []string{"/local/v1/status", "/local/v1/stream", "/local/v1/tasks"} {
		if resp, _ := get(t, info, p, "", ""); resp.StatusCode != 401 {
			t.Errorf("%s without a token: %d", p, resp.StatusCode)
		}
	}
	cases := []struct {
		name, path, token, host string
		want                    int
	}{
		{"root", "/", "", "", 404}, {"api", "/local/v1/status", info.Token, "", 200},
		{"401", "/local/v1/status", "", "", 401}, {"403", "/local/v1/status", info.Token, "evil.example:1", 403}, {"404", "/nope", "", "", 404},
	}
	for _, c := range cases {
		resp, _ := get(t, info, c.path, c.token, c.host)
		if resp.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d", c.name, resp.StatusCode, c.want)
		}
		h := resp.Header
		if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers %v", c.name, h)
		}
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "unsafe-inline") {
			t.Errorf("%s: CSP %q", c.name, csp)
		}
	}
}

func TestStreamDeliversAnEventAfterAPost(t *testing.T) {
	nw := testnet.New(t)
	info := infoOf(t, nw.Founder)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+info.Addr+localapi.Prefix+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+info.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %v", resp.StatusCode, resp.Header)
	}
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	waitFor := func(substr string) {
		t.Helper()
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("the stream ended before %q", substr)
				}
				if strings.Contains(l, substr) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no %q on the stream", substr)
			}
		}
	}
	waitFor(": connected")
	if _, err := nw.Founder.Client.Post(context.Background(), localapi.NewTask{TaskSpec: specOf("streamed", "")}); err != nil {
		t.Fatal(err)
	}
	waitFor(`"kind":"posted"`)
}

// An open stream must end when the server shuts down, not after the grace
// period of the HTTP server.
func TestAnOpenStreamEndsWhenTheServerStops(t *testing.T) {
	nw := testnet.New(t)
	dir := t.TempDir()
	srv, err := localapi.Listen(nw.Founder.Node, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	info, err := localapi.ReadInfo(filepath.Join(dir, localapi.FileName))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://"+info.Addr+localapi.Prefix+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+info.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stop()
	ended := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(ended) }()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream was still open 2 s after the server was told to stop")
	}
	<-served
}
