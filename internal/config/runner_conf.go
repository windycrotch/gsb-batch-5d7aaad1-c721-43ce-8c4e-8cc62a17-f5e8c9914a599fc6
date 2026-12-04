package config

// runner.timeouts and runner.sandbox (rfc GHA-026).

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// RunnerSandbox: the runner's filesystem (rfc GHA-026), every runtime.
type RunnerSandbox struct {
	TmpMB     int64           `yaml:"tmpMB"`
	TmpNoexec bool            `yaml:"tmpNoexec"`
	ShmMB     int64           `yaml:"shmMB"`
	ReadOnly  []string        `yaml:"readOnly"`
	Host      HostSandboxConf `yaml:"host"`
}

// ImageAuth (rfc GHA-028): registry credentials the daemon pulls
// runner.image with. Only the daemon uses them; they never reach a runner.
type ImageAuth struct {
	Username     string `yaml:"username"`
	Password     string `yaml:"password"`     // secret: inline or env; after finalize the effective one
	PasswordFile string `yaml:"passwordFile"` // read by root, handed off to a user: child
}

// finalize reads PasswordFile into Password and checks the pair.
func (a *ImageAuth) finalize(skipSecrets bool) error {
	if a.Password != "" && a.PasswordFile != "" {
		return errors.New("runner.imageAuth: set either password or passwordFile, not both " +
			"(a profile inherits the root's; override the other one with \"\" to switch)")
	}
	if a.PasswordFile != "" && !skipSecrets {
		b, err := ReadFile(a.PasswordFile)
		if err != nil {
			return fmt.Errorf("runner.imageAuth.passwordFile: %w", err)
		}
		a.Password = strings.TrimRight(string(b), "\r\n")
	}
	hasSecret := a.Password != "" || a.PasswordFile != ""
	if (a.Username == "") != !hasSecret {
		return errors.New("runner.imageAuth: username and a password (password, passwordFile or env) go together")
	}
	return nil
}

// RunnerSticky (rfc GHA-026 phase 4): the profile's runner keeps its whole
// state (root filesystem, Docker data, work dir) from job to job.
type RunnerSticky struct {
	Enabled bool `yaml:"enabled"`
}

// HostSandboxConf: runtime host only.
type HostSandboxConf struct {
	Dir    string `yaml:"dir"`    // root only
	RunMB  int64  `yaml:"runMB"`  // /run size
	Userns bool   `yaml:"userns"` // root only: runners in a user namespace (rfc GHA-026 §5)
}

// RunnerTimeouts bound a runner's life (rfc GHA-026); 0 = off where noted.
type RunnerTimeouts struct {
	Start     Duration `yaml:"start"`     // created -> its job started (0 = off)
	Job       Duration `yaml:"job"`       // job started -> done
	Idle      Duration `yaml:"idle"`      // never got a job (was runner.idleTimeout)
	Lifetime  Duration `yaml:"lifetime"`  // from creation, hard (was runner.maxLifetime)
	Stop      Duration `yaml:"stop"`      // one removal attempt
	Admission Duration `yaml:"admission"` // waiting for room: warning (was runner.resources.maxWait)
}

// validate: lifetime >= 5m, idle >= 1m; start and job, when set, at
// least 1m and below lifetime; stop >= 1s; admission >= 0.
func (t RunnerTimeouts) validate() []error {
	var errs []error
	if t.Lifetime.Duration < 5*time.Minute || t.Idle.Duration < time.Minute {
		errs = append(errs, errors.New("runner.timeouts: lifetime >= 5m and idle >= 1m"))
	}
	for _, x := range []struct {
		key string
		d   time.Duration
	}{{"start", t.Start.Duration}, {"job", t.Job.Duration}} {
		if x.d != 0 && (x.d < time.Minute || x.d > t.Lifetime.Duration) {
			errs = append(errs, fmt.Errorf("runner.timeouts.%s: 0 (off) or between 1m and lifetime (%s)", x.key, t.Lifetime.Duration))
		}
	}
	if t.Stop.Duration < time.Second {
		errs = append(errs, errors.New("runner.timeouts.stop: >= 1s"))
	}
	if t.Admission.Duration < 0 {
		errs = append(errs, errors.New("runner.timeouts.admission: >= 0"))
	}
	return errs
}

// validate: sizes >= 0, read-only paths absolute and clean, host dir
// absolute and outside the kernel's or a tmpfs' places.
func (sb RunnerSandbox) validate() []error {
	var errs []error
	if sb.TmpMB < 0 || sb.ShmMB < 0 || sb.Host.RunMB < 0 {
		errs = append(errs, errors.New("runner.sandbox: tmpMB, shmMB, host.runMB >= 0"))
	}
	for _, p := range sb.ReadOnly {
		if !cleanAbs(p) || strings.Contains(p, ",") {
			errs = append(errs, fmt.Errorf("runner.sandbox.readOnly: %q is not an absolute, clean path other than /", p))
		}
	}
	return append(errs, validHostDir(sb.Host.Dir)...)
}

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }

func validHostDir(d string) []error {
	if !cleanAbs(d) {
		return []error{fmt.Errorf("runner.sandbox.host.dir: %q is not an absolute, clean path other than /", d)}
	}
	for _, bad := range []string{"/tmp", "/proc", "/sys", "/dev", "/run"} {
		if d == bad || strings.HasPrefix(d, bad+"/") {
			return []error{fmt.Errorf("runner.sandbox.host.dir: %q is under %s", d, bad)}
		}
	}
	return nil
}
