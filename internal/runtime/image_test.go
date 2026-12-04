package runtime

import (
	"bufio"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

// The actions runner refuses hook scripts whose path doesn't end in .sh, .ps1
// or .js and fails every job with "... is not a valid path to a script".
// Guard the runner image against that (it shipped once without the suffix).
func TestRunnerImageHooksAreValidScriptPaths(t *testing.T) {
	f, err := os.Open("../../image/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	envRE := regexp.MustCompile(`^ENV\s+(ACTIONS_RUNNER_HOOK_[A-Z_]+)[=\s]+(\S+)`)
	copyRE := regexp.MustCompile(`^COPY\s+(?:--\S+\s+)*\S+\s+(\S+)`)
	srcRE := regexp.MustCompile(`^COPY\s+(\S+)\s+\S+$`) // plain COPY <src> <dst> from the build context
	copied := map[string]bool{}
	hooks := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if m := copyRE.FindStringSubmatch(line); m != nil {
			copied[m[1]] = true
		}
		// Build context is the tool root (Makefile, workflows): every COPY source
		// must exist relative to it.
		if m := srcRE.FindStringSubmatch(line); m != nil && !strings.HasPrefix(line, "COPY --") {
			if _, err := os.Stat("../../" + m[1]); err != nil {
				t.Errorf("COPY %s: not found relative to the build context (tool root)", m[1])
			}
		}
		if m := envRE.FindStringSubmatch(line); m != nil {
			hooks[m[1]] = m[2]
		}
	}
	if len(hooks) == 0 {
		t.Fatal("no ACTIONS_RUNNER_HOOK_* in image/Dockerfile; update this test if hooks were removed on purpose")
	}
	for k, p := range hooks {
		switch path.Ext(p) {
		case ".sh", ".ps1", ".js":
		default:
			t.Errorf("%s=%s: the runner only runs hooks ending in .sh, .ps1 or .js", k, p)
		}
		if !copied[p] {
			t.Errorf("%s=%s: no COPY to that path in image/Dockerfile", k, p)
		}
	}
}

// The runner image must ship the registry cache client pieces (rfc GHA-006).
func TestRunnerImageShipsRegistryCacheClient(t *testing.T) {
	b, err := os.ReadFile("../../image/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/usr/local/bin/docker-credential-runbox", "/usr/local/bin/runbox-registries", "./cmd/docker-credential-gha",
		// 0.2x names workflows use (rfc RBX-001)
		"ln -s runbox-registries /usr/local/bin/gha-registries", "ln -s runbox /etc/gha-scaleset",
		"io.bbb.gha-scaleset.contract=", "io.bbb.gha-scaleset.runtimes="} {
		if !strings.Contains(string(b), want) {
			t.Errorf("image/Dockerfile does not install %s", want)
		}
	}
	ep, _ := os.ReadFile("../../image/entrypoint.sh")
	if !strings.Contains(string(ep), "runbox-registries render") || !strings.Contains(string(ep), "unset RUNBOX_REGISTRY_CACHE_TOKEN GHA_REGISTRY_CACHE_TOKEN") {
		t.Error("entrypoint must render registry cache config and drop the token (both names) from the job env")
	}
	if !strings.Contains(string(ep), "docker-credential-runbox watch") {
		t.Error("entrypoint must start the login relay (docker-credential-runbox watch)")
	}
	for _, old := range []string{"GHA_RUNNER_CONFINED", "GHA_RUNNER_DNS", "GHA_REGISTRY_CACHE_URL", "GHA_SCALESET_JOB_MOUNTS"} {
		if !strings.Contains(string(ep), "compat ") || !strings.Contains(string(ep), " "+old) {
			t.Errorf("entrypoint must accept %s from a 0.2x daemon", old)
		}
	}
	// rfc GHA-021: the runner's Docker config must not name a credential
	// helper: containers that mount it (docker:cli, tool images) don't have it
	// and every pull, even of public images, fails.
	gr, _ := os.ReadFile("../../image/runbox-registries.sh")
	if strings.Contains(string(gr), `{"credsStore": "gha"}`) || strings.Contains(string(gr), `. + {"credsStore"`) {
		t.Error("runbox-registries must not set credsStore in the runner's Docker config")
	}
	di, _ := os.ReadFile("../../.dockerignore")
	for _, want := range []string{"!cmd/docker-credential-gha/", "!image/", "!go.mod"} {
		if !strings.Contains(string(di), want) {
			t.Errorf(".dockerignore must include %s", want)
		}
	}
}
