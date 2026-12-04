package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Nested container roles (rfc GHA-012).
const (
	RoleJob     = "job"     // the workflow's `container:`
	RoleService = "service" // `services:`
	RoleAction  = "action"  // `uses: docker://...` / Docker container actions (run by the runner)
	RoleStep    = "step"    // started by a step: docker run, compose, buildx, ...
)

// Nested is a container started on a runner's private dockerd.
type Nested struct {
	ID      string
	Name    string
	Image   string
	Role    string
	Service string // service alias (role service), else ""
	Running bool
}

// actions/runner labels its containers with a key of the first 6 hex chars
// of sha256(.runner) (DockerCommandManager.DockerInstanceLabel), and runs
// the job container with entrypoint `tail -f /dev/null`.
var reRunnerLabel = regexp.MustCompile(`^[0-9a-f]{6}$`)

type dockerConfigV2 struct {
	Name   string
	Config struct {
		Image      string
		Labels     map[string]string
		Entrypoint []string
		Cmd        []string
	}
	Path            string
	Args            []string
	State           struct{ Running bool }
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases []string
		}
	}
}

// ListNested reads the nested containers from a runner's private Docker
// data dir (its /var/lib/docker on the host), without talking to it.
func ListNested(dockerDir string) ([]Nested, error) {
	ents, err := os.ReadDir(filepath.Join(dockerDir, "containers"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Nested
	for _, e := range ents {
		if !e.IsDir() || len(e.Name()) != 64 {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dockerDir, "containers", e.Name(), "config.v2.json"))
		if err != nil {
			continue // being created / removed
		}
		var c dockerConfigV2
		if json.Unmarshal(b, &c) != nil {
			continue
		}
		n := Nested{ID: e.Name(), Name: strings.TrimPrefix(c.Name, "/"), Image: NormImage(c.Config.Image), Running: c.State.Running}
		n.Role, n.Service = classify(n.Name, c)
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// classify tells a nested container's role: step (not started by the
// runner), job (tail -f /dev/null), service (has a network alias) or action.
func classify(name string, c dockerConfigV2) (role, service string) {
	if !startedByRunner(c) {
		return RoleStep, ""
	}
	cmd := append(append([]string{}, c.Config.Entrypoint...), c.Config.Cmd...)
	if len(cmd) == 0 {
		cmd = append([]string{c.Path}, c.Args...)
	}
	if len(cmd) >= 3 && filepath.Base(cmd[0]) == "tail" && cmd[1] == "-f" && cmd[2] == "/dev/null" {
		return RoleJob, ""
	}
	if a := serviceAlias(name, c); a != "" {
		return RoleService, a
	}
	return RoleAction, ""
}

// startedByRunner reports whether the container carries a runner label.
func startedByRunner(c dockerConfigV2) bool {
	for k := range c.Config.Labels {
		if reRunnerLabel.MatchString(k) {
			return true
		}
	}
	return false
}

// serviceAlias returns the container's service alias ("" = none).
// Services join the job network with --network-alias <alias> (the key
// under `services:`); job and action containers have no alias. Names
// are "<32-hex id>_<image>_<6 hex>" for all of them, so the alias is
// the only reliable signal (observed with actions/runner 2.338.1).
func serviceAlias(name string, c dockerConfigV2) string {
	for _, n := range c.NetworkSettings.Networks {
		for _, a := range n.Aliases {
			if a != "" && !strings.HasPrefix(name, a) {
				return a
			}
		}
	}
	return ""
}

// NormImage shortens image references for labels: docker.io/library/ and
// docker.io/ stripped, digests cut to 12 hex chars.
func NormImage(img string) string {
	img = strings.TrimPrefix(img, "docker.io/library/")
	img = strings.TrimPrefix(img, "docker.io/")
	if i := strings.Index(img, "@sha256:"); i >= 0 && len(img) > i+8+12 {
		img = img[:i+8+12]
	}
	if strings.HasPrefix(img, "sha256:") && len(img) > 7+12 {
		img = img[:7+12]
	}
	return img
}

// NestedCgroupDir is the cgroup of a nested container under its runner's.
func (r *Reader) NestedCgroupDir(runnerID, nestedID string) string {
	return filepath.Join(r.CgroupDir(runnerID), "docker", nestedID)
}
