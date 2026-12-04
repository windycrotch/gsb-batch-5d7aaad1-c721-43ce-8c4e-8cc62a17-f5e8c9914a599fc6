package runtime

// Staging mounts apply mount flags (ro, noexec, nosuid, nodev) that Docker's
// bind mounts can't express. A volume's host path is bind-mounted once, with the
// flags, under a private staging directory; containers then bind the staging
// path. Inside a Sysbox container these flags are locked: root in the job can't
// remount them away, not even via a fresh bind (verified on kernel 6.8 + Sysbox
// 0.7.1, 2026-10-30).
//
// Layout: <stageDir>/<profile>/<volume>  (one staging mount per volume per profile)

import "errors"

// ErrUnsupported is returned by host mount operations on operating systems
// other than Linux (see platform.go).
var ErrUnsupported = errors.New("not supported on this operating system (requires Linux)")

// Flags for a staging mount.
type Flags struct {
	ReadOnly, NoExec, NoSuid, NoDev bool
}

// HostStager stages volumes on the host (Linux only; see stage_linux.go).
type HostStager struct{ Dir string }

// Stager prepares staging mounts (fake in tests).
type Stager interface {
	// Stage makes a bind of src at a stable path with flags and returns that path.
	// Idempotent: an existing staging mount of the same src+flags is reused.
	Stage(key, src string, f Flags) (string, error)
}

// Unstager is an optional Stager ability: remove one staging mount (a
// per-runner volume's, released with the runner). Absent = no error.
type Unstager interface {
	Unstage(key string) error
}

// FakeStager records staging requests (tests).
type FakeStager struct {
	Calls    []string
	Flags    map[string]Flags
	Unstaged []string
}

// Unstage implements Unstager.
func (f *FakeStager) Unstage(key string) error {
	f.Unstaged = append(f.Unstaged, key)
	return nil
}

// Stage implements Stager.
func (f *FakeStager) Stage(key, src string, fl Flags) (string, error) {
	if f.Flags == nil {
		f.Flags = map[string]Flags{}
	}
	dst := "/stage/" + key
	f.Calls = append(f.Calls, key+"="+src)
	f.Flags[dst] = fl
	return dst, nil
}
