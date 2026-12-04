package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bigbadbyte/runbox/internal/ci"
)

// fakeAPI serves the two REST endpoints RunRef uses plus the App token
// exchange; protected branches and runs are fixed.
func fakeAPI(t *testing.T, tokens *atomic.Int32, noPerm bool) *httptest.Server {
	t.Helper()
	runs := map[string]string{
		"1": `{"head_branch":"main","event":"push","head_repository":{"full_name":"org/app"},"repository":{"full_name":"org/app"}}`,
		"2": `{"head_branch":"feature","event":"push","head_repository":{"full_name":"org/app"},"repository":{"full_name":"org/app"}}`,
		"3": `{"head_branch":"main","event":"pull_request","head_repository":{"full_name":"evil/app"},"repository":{"full_name":"org/app"}}`,
		"4": `{"head_branch":"v1.2.0","event":"push","head_repository":{"full_name":"org/app"},"repository":{"full_name":"org/app"}}`,
		"5": `{"head_branch":"main","event":"pull_request","head_repository":{"full_name":"org/app"},"repository":{"full_name":"org/app"}}`,
		"6": `{"head_branch":"x","event":"pull_request","head_repository":null,"repository":{"full_name":"org/app"}}`,
	}
	branches := map[string]bool{"main": true, "feature": false}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			tokens.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"inst-tok","expires_at":"2099-01-01T00:00:00Z"}`))
			return
		case r.Header.Get("Authorization") != "Bearer inst-tok" && r.Header.Get("Authorization") != "Bearer pat":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case noPerm:
			w.Header().Set("X-Accepted-GitHub-Permissions", "actions=read")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/api/v3/repos/org/app/actions/runs/"); ok {
			if b, ok := runs[id]; ok {
				_, _ = w.Write([]byte(b))
				return
			}
		}
		if b, ok := strings.CutPrefix(r.URL.Path, "/api/v3/repos/org/app/branches/"); ok {
			if p, ok := branches[b]; ok {
				if p {
					_, _ = w.Write([]byte(`{"protected":true}`))
				} else {
					_, _ = w.Write([]byte(`{"protected":false}`))
				}
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func appKey(t *testing.T) string {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func refPool(srv *httptest.Server, creds ci.Credentials) *Pool {
	return &Pool{spec: ci.PoolSpec{URL: srv.URL + "/org", Credentials: creds}}
}

func TestRunRef(t *testing.T) {
	var tokens atomic.Int32
	srv := fakeAPI(t, &tokens, false)
	defer srv.Close()
	prev := restHTTP
	restHTTP = srv.Client()
	t.Cleanup(func() { restHTTP = prev })
	p := refPool(srv, ci.Credentials{AppID: "Iv1.x", InstallationID: 7, PrivateKey: appKey(t)})
	ctx := context.Background()
	for id, want := range map[string]ci.RunRef{
		"1": {Ref: "refs/heads/main", Protected: true},
		"2": {Ref: "refs/heads/feature"},
		"3": {Fork: true},              // fork PR: no ref of this repo, never protected
		"4": {Ref: "refs/tags/v1.2.0"}, // tag push: no such branch
		"5": {},                        // same-repo PR: head branch is not what runs
		"6": {Fork: true},              // head repository unknown (deleted fork): a fork
	} {
		got, err := p.RunRef(ctx, "org", "app", id)
		if err != nil || got != want {
			t.Errorf("run %s: %+v %v, want %+v", id, got, err, want)
		}
	}
	if tokens.Load() != 1 {
		t.Fatalf("installation token cached: minted %d times", tokens.Load())
	}
	if _, err := p.RunRef(ctx, "org", "app", "999"); err == nil {
		t.Fatal("unknown run")
	}
	if _, err := p.RunRef(ctx, "org", "app", ""); err == nil {
		t.Fatal("no run id")
	}
}

// A token without actions:read gets 404s; the error names the permission.
func TestRunRefMissingPermission(t *testing.T) {
	var tokens atomic.Int32
	srv := fakeAPI(t, &tokens, true)
	defer srv.Close()
	prev := restHTTP
	restHTTP = srv.Client()
	t.Cleanup(func() { restHTTP = prev })
	_, err := refPool(srv, ci.Credentials{Token: "pat"}).RunRef(context.Background(), "org", "app", "1")
	if err == nil || !strings.Contains(err.Error(), "needs actions=read") {
		t.Fatalf("permission hint: %v", err)
	}
	if _, err := refPool(srv, ci.Credentials{AppID: "x", PrivateKey: "not a key"}).RunRef(context.Background(), "org", "app", "1"); err == nil {
		t.Fatal("bad key")
	}
	if _, err := refPool(srv, ci.Credentials{}).RunRef(context.Background(), "org", "app", "1"); err == nil {
		t.Fatal("no credentials")
	}
}

func TestAPIBase(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/org":            "https://api.github.com",
		"https://github.com/org/repo":       "https://api.github.com",
		"https://acme.ghe.com/org":          "https://api.acme.ghe.com",
		"https://ghes.example.com/org/repo": "https://ghes.example.com/api/v3",
		"::bad":                             "https://api.github.com",
	} {
		if got := apiBase(in); got != want {
			t.Errorf("apiBase(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestCheckRefAccess(t *testing.T) {
	var tokens atomic.Int32
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/branches") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`{"total_count":1}`))
	}))
	defer ok.Close()
	prev := restHTTP
	t.Cleanup(func() { restHTTP = prev })
	restHTTP = ok.Client()
	if err := refPool(ok, ci.Credentials{Token: "pat"}).CheckRefAccess(context.Background(), "org", "app"); err != nil {
		t.Fatal(err)
	}
	denied := fakeAPI(t, &tokens, true)
	defer denied.Close()
	restHTTP = denied.Client()
	err := refPool(denied, ci.Credentials{Token: "pat"}).CheckRefAccess(context.Background(), "org", "app")
	if err == nil || !strings.Contains(err.Error(), "Actions: Read") || !strings.Contains(err.Error(), "needs actions=read") {
		t.Fatalf("missing permission named: %v", err)
	}
}
