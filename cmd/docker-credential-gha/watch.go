package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// watch relays the runner's Docker logins to the registry cache without
// being Docker's credential store (rfc GHA-021): Docker keeps logins in its
// default plain form ("auths" in ~/.docker/config.json), readable by every
// tool and by containers that mount that config, and this loop sends new or
// changed logins to the registry cache and drops removed ones.
//
// A config with "credsStore"/"credHelpers" set by the job itself holds no
// plain auths: nothing is relayed then (pulls of private images go to the
// registry directly, as without the cache).

// login is one plain Docker login.
type login struct{ user, secret string }

// configPath is the Docker client config the runner's steps use.
func configPath() string {
	if d := os.Getenv("DOCKER_CONFIG"); d != "" {
		return filepath.Join(d, "config.json")
	}
	return filepath.Join(home(), ".docker", "config.json")
}

// watchedConfigs are the Docker configs a job's `docker login` can write:
// the runner's own (steps on the runner), and the job container's home
// (`container:` jobs: the runner mounts _work/_temp/_github_home there as
// /github/home and sets HOME to it).
func watchedConfigs() []string {
	return []string{configPath(), filepath.Join(home(), "_work", "_temp", "_github_home", ".docker", "config.json")}
}

// tempConfigGlob matches the actions runner's temporary `credentials:`
// configs (rfc GHA-030): ContainerOperationProvider.ContainerRegistryLogin
// creates _work/_temp/.docker_<GUID>, does `docker --config <dir> login`,
// pulls with the same --config, then deletes the directory.
func tempConfigGlob() string {
	return filepath.Join(home(), "_work", "_temp", ".docker_*", "config.json")
}

// fileWatch is one watched Docker config's last successfully parsed state
// (kept while a rewrite makes the file briefly unreadable).
type fileWatch struct {
	logins map[string]login
	mod    time.Time
	size   int64
}

// update re-reads the config when it changed. A removed file becomes empty
// (its logins leave the union); other read errors keep the last good state.
func (st *fileWatch) update(p string) {
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		st.logins, st.mod, st.size = nil, time.Time{}, -1
		return
	}
	if err != nil || (fi.ModTime() == st.mod && fi.Size() == st.size) {
		return
	}
	if cur, err := readLogins(p); err == nil {
		st.logins = cur
		st.mod, st.size = fi.ModTime(), fi.Size()
	}
}

// watchAll watches every config until stop is closed and relays their UNION
// as one login set (rfc GHA-030): a registry's credentials are dropped only
// when no watched config provides them anymore. This keeps independent
// writes from deleting each other's logins — the job image's temporary
// `credentials:` config is deleted after its pull, and that logout must not
// wipe the job-home or the next container's login for the same registry.
func watchAll(paths []string, stop <-chan struct{}) {
	states := map[string]*fileWatch{}
	for _, p := range paths {
		states[p] = &fileWatch{size: -1}
	}
	var prev map[string]login
	t := time.NewTicker(watchInterval)
	defer t.Stop()
	for {
		live := append([]string{}, paths...)
		tmp, _ := filepath.Glob(tempConfigGlob())
		live = append(live, tmp...)
		cur := map[string]login{}
		seen := make(map[string]bool, len(live))
		for _, p := range live {
			seen[p] = true
			if states[p] == nil {
				states[p] = &fileWatch{size: -1}
			}
			states[p].update(p)
			for server, l := range states[p].logins {
				cur[server] = l
			}
		}
		for p := range states {
			if !seen[p] {
				delete(states, p)
			}
		}
		prev = relayChanges(prev, cur)
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

// readLogins parses the plain logins of a Docker config ("auths": base64
// user:password). Identity tokens are skipped (the cache needs basic auth).
func readLogins(path string) (map[string]login, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]login{}, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err // half-written file: try again next round
	}
	out := map[string]login{}
	for server, a := range cfg.Auths {
		raw, err := base64.StdEncoding.DecodeString(a.Auth)
		if err != nil {
			continue
		}
		u, p, ok := strings.Cut(string(raw), ":")
		if ok && u != "" {
			out[server] = login{user: u, secret: p}
		}
	}
	return out, nil
}

// relayChanges relays what changed between prev and cur (by registry host);
// returns cur as the new baseline.
func relayChanges(prev, cur map[string]login) map[string]login {
	for server, l := range cur {
		if old, ok := prev[server]; !ok || old != l {
			logf("watch: login %s user=%s", hostOf(server), l.user)
			relay(http.MethodPost, credsPath, map[string]string{"registry": server, "username": l.user, "secret": l.secret})
		}
	}
	for server := range prev {
		if _, ok := cur[server]; !ok {
			logf("watch: logout %s", hostOf(server))
			relay(http.MethodDelete, credsPath+"/"+hostOf(server), nil)
		}
	}
	return cur
}

// watchInterval is how often the configs are checked (a stat; parsed only on
// change). Short, because a job often pulls right after `docker login`: a
// pull before the relay goes to the registry directly (works, not cached).
var watchInterval = 200 * time.Millisecond
