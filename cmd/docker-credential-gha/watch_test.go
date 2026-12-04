package main

import (
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeConfig(t *testing.T, path string, auths map[string]string) {
	t.Helper()
	body := `{"auths":{`
	first := true
	for server, userpass := range auths {
		if !first {
			body += ","
		}
		first = false
		body += `"` + server + `":{"auth":"` + base64.StdEncoding.EncodeToString([]byte(userpass)) + `"}`
	}
	body += `}}`
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil { // docker writes config.json the same way
		t.Fatal(err)
	}
}

func TestReadLogins(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if m, err := readLogins(p); err != nil || len(m) != 0 {
		t.Fatalf("missing file: %v %v", m, err)
	}
	_ = os.WriteFile(p, []byte(`{"auths":{"ghcr.io":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("bot:s3:cret"))+`"},`+
		`"bad.io":{"auth":"%%%"},"token.io":{"identitytoken":"x"}},"credsStore":"desktop"}`), 0o600)
	m, err := readLogins(p)
	if err != nil || len(m) != 1 || m["ghcr.io"] != (login{user: "bot", secret: "s3:cret"}) {
		t.Fatalf("logins %v %v", m, err)
	}
	_ = os.WriteFile(p, []byte(`{"auths":`), 0o600)
	if _, err := readLogins(p); err == nil {
		t.Fatal("half-written file must be an error (retried)")
	}
}

// rfc GHA-021: logins made with Docker's default (plain) store reach the
// registry cache; logouts are dropped there too.
func TestWatchRelaysLoginsAndLogouts(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)
	t.Setenv("DOCKER_CONFIG", "")
	old := watchInterval
	watchInterval = 5 * time.Millisecond
	t.Cleanup(func() { watchInterval = old })
	p := configPath()
	if p != filepath.Join(h, ".docker", "config.json") {
		t.Fatalf("config path %s", p)
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { watchAll([]string{p}, stop); close(done) }()
	waitCreds := func(want map[string]string) {
		t.Helper()
		for i := 0; i < 400; i++ {
			gw.mu.Lock()
			ok := len(gw.creds) == len(want)
			for k, v := range want {
				ok = ok && gw.creds[k] == v
			}
			gw.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		gw.mu.Lock()
		defer gw.mu.Unlock()
		t.Fatalf("cache creds %v, want %v (calls %v)", gw.creds, want, gw.calls)
	}
	writeConfig(t, p, map[string]string{"ghcr.io": "bot:one"})
	waitCreds(map[string]string{"ghcr.io": "bot"})
	writeConfig(t, p, map[string]string{"ghcr.io": "bot:one", "https://index.docker.io/v1/": "me:two"})
	waitCreds(map[string]string{"ghcr.io": "bot", "index.docker.io": "me"})
	writeConfig(t, p, map[string]string{"https://index.docker.io/v1/": "me:two"}) // docker logout ghcr.io
	waitCreds(map[string]string{"index.docker.io": "me"})
	_ = os.Remove(p)
	waitCreds(map[string]string{})
	close(stop)
	<-done
	t.Setenv("DOCKER_CONFIG", "/x")
	if configPath() != "/x/config.json" {
		t.Fatal("DOCKER_CONFIG")
	}
}

// rfc GHA-030: the actions runner's temporary `credentials:` config
// (_work/_temp/.docker_<GUID>/config.json) is relayed while it exists and
// dropped when the runner deletes the directory after the pull.
func TestWatchTempCredentialsField(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)
	t.Setenv("DOCKER_CONFIG", "")
	old := watchInterval
	watchInterval = 5 * time.Millisecond
	t.Cleanup(func() { watchInterval = old })
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { watchAll(watchedConfigs(), stop); close(done) }()
	waitCreds := func(want map[string]string) {
		t.Helper()
		for i := 0; i < 400; i++ {
			gw.mu.Lock()
			ok := len(gw.creds) == len(want)
			for k, v := range want {
				ok = ok && gw.creds[k] == v
			}
			gw.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		gw.mu.Lock()
		defer gw.mu.Unlock()
		t.Fatalf("cache creds %v, want %v (calls %v)", gw.creds, want, gw.calls)
	}
	waitCreds(map[string]string{}) // no temp dirs: nothing relayed
	dir := filepath.Join(h, "_work", "_temp", ".docker_1b6b0a1b-9c2f-4f6e")
	_ = os.MkdirAll(dir, 0o700)
	writeConfig(t, filepath.Join(dir, "config.json"), map[string]string{"ghcr.io": "actor:token"})
	waitCreds(map[string]string{"ghcr.io": "actor"})
	_ = os.RemoveAll(dir) // ContainerRegistryLogout deletes the whole directory
	waitCreds(map[string]string{})
	close(stop)
	<-done
}

// rfc GHA-030: two temp configs (job image A, service image B) share one
// login set. Deleting A after its pull must not drop B's login for the same
// registry; only deleting B removes it.
func TestWatchTempDeletionKeepsOtherConfigsLogin(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)
	t.Setenv("DOCKER_CONFIG", "")
	old := watchInterval
	watchInterval = 5 * time.Millisecond
	t.Cleanup(func() { watchInterval = old })
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { watchAll(watchedConfigs(), stop); close(done) }()
	dirA := filepath.Join(h, "_work", "_temp", ".docker_AAAA")
	dirB := filepath.Join(h, "_work", "_temp", ".docker_BBBB")
	for _, d := range []string{dirA, dirB} {
		_ = os.MkdirAll(d, 0o700)
	}
	creds := func() map[string]string {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		m := map[string]string{}
		for k, v := range gw.creds {
			m[k] = v
		}
		return m
	}
	waitCreds := func(want map[string]string) {
		t.Helper()
		for i := 0; i < 400; i++ {
			got := creds()
			ok := len(got) == len(want)
			for k, v := range want {
				ok = ok && got[k] == v
			}
			if ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("cache creds %v, want %v (calls %v)", creds(), want, gw.calls)
	}
	writeConfig(t, filepath.Join(dirA, "config.json"), map[string]string{"ghcr.io": "actor:token"})
	waitCreds(map[string]string{"ghcr.io": "actor"})
	writeConfig(t, filepath.Join(dirB, "config.json"), map[string]string{"ghcr.io": "actor:token"})
	time.Sleep(30 * time.Millisecond) // let B be seen too
	_ = os.RemoveAll(dirA)            // job image pulled: A's logout must not remove B's login
	waitCreds(map[string]string{"ghcr.io": "actor"})
	_ = os.RemoveAll(dirB) // only now the login is gone
	waitCreds(map[string]string{})
	close(stop)
	<-done
}

// rfc GHA-030: the union spans fixed paths and temp configs. Deleting the
// temp `credentials:` config after the job image's pull must not remove the
// job-home login for the same registry (the container-job failure).
func TestWatchUnionAcrossFixedAndTempConfigs(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)
	t.Setenv("DOCKER_CONFIG", "")
	old := watchInterval
	watchInterval = 5 * time.Millisecond
	t.Cleanup(func() { watchInterval = old })
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { watchAll(watchedConfigs(), stop); close(done) }()
	tmp := filepath.Join(h, "_work", "_temp", ".docker_GUID")
	_ = os.MkdirAll(tmp, 0o700)
	writeConfig(t, filepath.Join(tmp, "config.json"), map[string]string{"ghcr.io": "actor:token"})
	jobHome := filepath.Join(h, "_work", "_temp", "_github_home", ".docker", "config.json")
	_ = os.MkdirAll(filepath.Dir(jobHome), 0o700)
	writeConfig(t, jobHome, map[string]string{"ghcr.io": "actor:token"})
	for i := 0; i < 400; i++ {
		gw.mu.Lock()
		ok := gw.creds["ghcr.io"] == "actor"
		gw.mu.Unlock()
		if ok {
			break
		}
		if i == 399 {
			t.Fatalf("login not relayed: %v", gw.calls)
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = os.RemoveAll(tmp) // the temp config's logout must not drop the job-home login
	for i := 0; i < 100; i++ {
		gw.mu.Lock()
		for _, c := range gw.calls {
			if c == "DELETE /_runbox/creds/ghcr.io" {
				gw.mu.Unlock()
				t.Fatalf("job-home login was deleted with the temp config: %v", gw.calls)
			}
		}
		gw.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	_ = os.Remove(jobHome) // only now it goes away
	deleted := false
	for i := 0; i < 400 && !deleted; i++ {
		gw.mu.Lock()
		for _, c := range gw.calls {
			if c == "DELETE /_runbox/creds/ghcr.io" {
				deleted = true
			}
		}
		gw.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if !deleted {
		t.Fatal("removing the last config with the login was not relayed")
	}
	close(stop)
	<-done
}

func TestWatchContainerJobHome(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)
	t.Setenv("DOCKER_CONFIG", "")
	old := watchInterval
	watchInterval = 5 * time.Millisecond
	t.Cleanup(func() { watchInterval = old })
	paths := watchedConfigs()
	if len(paths) != 2 || paths[1] != filepath.Join(h, "_work", "_temp", "_github_home", ".docker", "config.json") {
		t.Fatalf("paths %v", paths)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { watchAll(paths, stop); close(done) }()
	_ = os.MkdirAll(filepath.Dir(paths[1]), 0o700) // created by the runner when the job starts
	writeConfig(t, paths[1], map[string]string{"ghcr.io": "ctr:pw"})
	for i := 0; i < 400; i++ {
		gw.mu.Lock()
		got := gw.creds["ghcr.io"]
		gw.mu.Unlock()
		if got == "ctr" {
			break
		}
		if i == 399 {
			t.Fatalf("container job login not relayed: %v", gw.calls)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	<-done
}
