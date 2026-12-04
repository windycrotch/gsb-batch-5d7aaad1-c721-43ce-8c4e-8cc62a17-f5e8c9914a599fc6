// docker-credential-gha relays the job's Docker logins to the registry cache
// of a runbox runner (rfc GHA-006), so the cache can check the job's
// access upstream and serve cached private images.
//
// Since rfc GHA-021 it runs as `docker-credential-gha watch` (started by the
// runner entrypoint): Docker keeps logins in its default plain form in the
// runner's ~/.docker/config.json (and, for `container:` jobs, in the job
// container's home), readable by every tool and every container that mounts
// it, and the watcher relays them. It is no longer Docker's "credsStore": a
// config naming a helper broke `docker` in containers that mount the
// runner's config but don't have the helper binary.
//
// The credential helper protocol (`store|get|erase|list`, JSON on stdin,
// https://github.com/docker/docker-credential-helpers) is kept for configs
// written by older runner images.
//
// Registry cache URL and runner token: ~/.config/gha/registry-cache.env (0600, written by the
// image entrypoint). Docker does not pass the job's environment to every helper
// call, so env vars are only a fallback. A missing file means "no registry cache":
// the helper then is just a file store.
//
// Relay failures never fail `docker login`: the job must not break because the
// cache is unavailable. They're logged to ~/.docker/gha-credstore.log.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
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

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "/tmp"
	}
	return h
}

func storePath() string {
	if p := os.Getenv("GHA_CREDSTORE"); p != "" {
		return p
	}
	return filepath.Join(home(), ".docker", "gha-credstore.json")
}

func load() (map[string]entry, error) {
	m := map[string]entry{}
	b, err := os.ReadFile(storePath())
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return m, nil
	}
	return m, json.Unmarshal(b, &m)
}

func save(m map[string]entry) error {
	p := storePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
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
	p := filepath.Join(filepath.Dir(storePath()), "gha-credstore.log")
	// 0644: the watcher runs as root (rfc GHA-030) but the runner user reads
	// this log for debugging. It contains registry usernames, never secrets.
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintf(f, "%s "+format+"\n", append([]any{time.Now().UTC().Format(time.RFC3339)}, a...)...)
		f.Close()
	}
}

// cacheConf returns registry cache URL and runner token ("" if none).
func cacheConf() (string, string) {
	base, tok := "", ""
	b, err := os.ReadFile(filepath.Join(home(), ".config", "gha", "registry-cache.env"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(home(), ".config", "gha", "gateway.env")) // images < 0.6.0
	}
	if err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
			switch k {
			case "RUNBOX_REGISTRY_CACHE_URL", "GHA_REGISTRY_CACHE_URL", "GHA_GATEWAY_URL":
				base = v
			case "RUNBOX_REGISTRY_CACHE_TOKEN", "GHA_REGISTRY_CACHE_TOKEN", "GHA_GATEWAY_TOKEN":
				tok = v
			}
		}
	}
	if base == "" {
		base = firstEnv("RUNBOX_REGISTRY_CACHE_URL", "GHA_REGISTRY_CACHE_URL")
	}
	if tok == "" {
		tok = firstEnv("RUNBOX_REGISTRY_CACHE_TOKEN", "GHA_REGISTRY_CACHE_TOKEN")
	}
	return base, tok
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// credsPath is the relay endpoint; a registry cache of 0.2x serves only
// legacyCredsPath, which relay falls back to on 404 (rfc RBX-001).
const (
	credsPath       = "/_runbox/creds"
	legacyCredsPath = "/_gha/creds"
)

var client = &http.Client{Timeout: 3 * time.Second}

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
	req, err := http.NewRequest(method, strings.TrimRight(base, "/")+path, rd)
	if err != nil {
		return
	}
	req.Header.Set("X-Runner-Token", tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		logf("relay %s %s failed: %v (login is still stored locally)", method, path, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, credsPath) {
		relay(method, legacyCredsPath+strings.TrimPrefix(path, credsPath), body)
		return
	}
	if resp.StatusCode/100 != 2 {
		logf("relay %s %s: registry cache answered %d", method, path, resp.StatusCode)
		return
	}
	logf("relayed %s %s", method, path)
}

// hostOf strips scheme and path: "https://ghcr.io/v2/x" -> "ghcr.io".
func hostOf(server string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(server, "https://"), "http://")
	return strings.SplitN(s, "/", 2)[0]
}

func run(cmd string, in []byte, out io.Writer) error {
	h, ok := commands[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q (watch|store|get|erase|list)", cmd)
	}
	return h(in, out)
}

// commands: the docker credential helper protocol (one entry per command).
var commands = map[string]func(in []byte, out io.Writer) error{
	"store": store,
	"get":   get,
	"erase": erase,
	"list":  list,
	"version": func(_ []byte, out io.Writer) error {
		_, err := fmt.Fprintln(out, "docker-credential-gha (runbox)")
		return err
	},
	"watch": func([]byte, io.Writer) error {
		watchAll(watchedConfigs(), nil) // until the runner container ends
		return nil
	},
}

// store saves a login and relays it to the registry cache.
func store(in []byte, _ io.Writer) error {
	var e entry
	if err := json.Unmarshal(in, &e); err != nil || e.ServerURL == "" {
		return errors.New("store: bad input")
	}
	if err := update(func(m map[string]entry) { m[e.ServerURL] = e }); err != nil {
		return err
	}
	logf("store %s user=%s", hostOf(e.ServerURL), e.Username)
	relay(http.MethodPost, credsPath, map[string]string{"registry": e.ServerURL, "username": e.Username, "secret": e.Secret})
	return nil
}

func get(in []byte, out io.Writer) error {
	key := strings.TrimSpace(string(in))
	m, err := load()
	if err != nil {
		return err
	}
	e, ok := m[key]
	if !ok {
		// docker-credential-helpers convention for "not found"
		fmt.Fprint(out, "credentials not found in native keychain")
		return errNotFound
	}
	return json.NewEncoder(out).Encode(e)
}

// erase drops a login here and at the registry cache.
func erase(in []byte, _ io.Writer) error {
	key := strings.TrimSpace(string(in))
	if err := update(func(m map[string]entry) { delete(m, key) }); err != nil {
		return err
	}
	logf("erase %s", hostOf(key))
	relay(http.MethodDelete, credsPath+"/"+hostOf(key), nil)
	return nil
}

func list(_ []byte, out io.Writer) error {
	m, err := load()
	if err != nil {
		return err
	}
	res := map[string]string{}
	for k, e := range m {
		res[k] = e.Username
	}
	return json.NewEncoder(out).Encode(res)
}

// update changes the stored logins under the file lock.
func update(change func(map[string]entry)) error {
	unlock := lock()
	defer unlock()
	m, err := load()
	if err != nil {
		return err
	}
	change(m)
	return save(m)
}

var errNotFound = errors.New("not found")

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: docker-credential-gha watch|store|get|erase|list")
		os.Exit(1)
	}
	var in []byte
	if os.Args[1] != "list" && os.Args[1] != "version" && os.Args[1] != "watch" {
		in, _ = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	}
	if err := run(os.Args[1], in, os.Stdout); err != nil {
		if !errors.Is(err, errNotFound) {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}
