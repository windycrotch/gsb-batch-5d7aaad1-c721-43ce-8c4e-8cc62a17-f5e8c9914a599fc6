// docker-credential-gha: SPIKE prototype of the GHA-006 credential relay.
//
// A Docker credential helper (store/get/erase/list) that keeps credentials
// locally like a plain file store (so the job's own direct pulls keep working)
// and relays them to the registry gateway for this runner on store/erase.
//
// Env (set by the runner image entrypoint, not visible to... the job can read
// it, which is fine: the token only lets it hand its OWN creds to the gateway):
//
//	GHA_GATEWAY_URL     e.g. http://10.213.0.1:5500
//	GHA_GATEWAY_TOKEN   this runner's token
//	GHA_CREDSTORE       local store file (default ~/.docker/gha-credstore.json)
//
// Relay failures never fail `docker login` (the job must not break because the
// cache is down); they're logged to stderr and to $GHA_CREDSTORE.log.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type entry struct {
	ServerURL string `json:"ServerURL"`
	Username  string `json:"Username"`
	Secret    string `json:"Secret"`
}

func storePath() string {
	if p := os.Getenv("GHA_CREDSTORE"); p != "" {
		return p
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".docker", "gha-credstore.json")
}

func load() map[string]entry {
	m := map[string]entry{}
	b, err := os.ReadFile(storePath())
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func save(m map[string]entry) error {
	p := storePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func lock() func() {
	f, err := os.OpenFile(storePath()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }
}

func logf(format string, a ...any) {
	msg := fmt.Sprintf("docker-credential-gha: "+format, a...)
	fmt.Fprintln(os.Stderr, msg)
	if f, err := os.OpenFile(storePath()+".log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), msg)
		f.Close()
	}
}

// cacheConf returns the gateway URL and runner token: env first, else
// ~/.config/gha/gateway.env (written by the entrypoint, mode 0600). Docker
// invokes credential helpers with the caller's environment, which the runner
// worker does not always pass through, so the file is the reliable source.
func cacheConf() (string, string) {
	base, tok := os.Getenv("GHA_GATEWAY_URL"), os.Getenv("GHA_GATEWAY_TOKEN")
	if base != "" && tok != "" {
		return base, tok
	}
	h, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(h, ".config", "gha", "gateway.env"))
	if err != nil {
		return "", ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "GHA_GATEWAY_URL":
			base = v
		case "GHA_GATEWAY_TOKEN":
			tok = v
		}
	}
	return base, tok
}

func relay(method, path string, body any) {
	base, tok := cacheConf()
	if base == "" || tok == "" {
		return
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, strings.TrimRight(base, "/")+path, rd)
	req.Header.Set("X-Runner-Token", tok)
	req.Header.Set("Content-Type", "application/json")
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		logf("relay %s %s failed: %v (login still stored locally)", method, path, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		logf("relay %s %s: gateway answered %d", method, path, resp.StatusCode)
		return
	}
	logf("relayed %s %s", method, path)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: docker-credential-gha store|get|erase|list")
		os.Exit(1)
	}
	in, _ := io.ReadAll(os.Stdin)
	switch os.Args[1] {
	case "store":
		var e entry
		if err := json.Unmarshal(in, &e); err != nil || e.ServerURL == "" {
			fmt.Fprintln(os.Stderr, "bad input")
			os.Exit(1)
		}
		unlock := lock()
		m := load()
		m[e.ServerURL] = e
		err := save(m)
		unlock()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		logf("store %s user=%s", e.ServerURL, e.Username)
		relay(http.MethodPost, "/_gw/creds", map[string]string{"registry": e.ServerURL, "username": e.Username, "secret": e.Secret})
	case "get":
		key := strings.TrimSpace(string(in))
		m := load()
		e, ok := m[key]
		if !ok {
			fmt.Print("credentials not found in native keychain")
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(e)
	case "erase":
		key := strings.TrimSpace(string(in))
		unlock := lock()
		m := load()
		delete(m, key)
		_ = save(m)
		unlock()
		logf("erase %s", key)
		relay(http.MethodDelete, "/_gw/creds/"+strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://"), nil)
	case "list":
		m := load()
		out := map[string]string{}
		for k, e := range m {
			out[k] = e.Username
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)
	default:
		os.Exit(1)
	}
}
