// Package privhelper is the root side of the daemon's privilege separation
// (rfc GHA-026 §4). With `user:` the root parent keeps root and serves the
// unprivileged daemon over a socket pair it created before starting it (fd
// 3 in the child). No socket file, no listener, no extra user or unit: only
// the child holds the other end.
//
// The command set is closed and small. Every request is one fixed struct;
// the helper validates every field and builds every path itself from a
// runner name (never a path from the child), so a compromised daemon can
// ask for nothing beyond "mount/unmount this runner's overlay, start/stop
// this runner's unit" for runners named like runners.
package privhelper

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Op is a request kind.
type Op string

// The closed command set (the host runtime's root operations).
const (
	// OpUnpackImage: unpack the image export tar arriving on the passed fd
	// (SCM_RIGHTS) into rootfs/<ImageID> (ownership and setuid bits kept;
	// paths confined to the target). The helper never talks to Docker.
	OpUnpackImage Op = "host.unpackImage"
	// OpPrepareRoot: the runner's directory and overlay root on rootfs/<ImageID>,
	// plus /etc/resolv.conf, /etc/hostname and the sandbox spec inside it
	// (all given as data, written by the helper to paths it builds).
	OpPrepareRoot Op = "host.prepareRoot"
	OpMakeDirs    Op = "host.makeDirs"    // the runner's directory tree (before its holder)
	OpCleanupRoot Op = "host.cleanupRoot" // unmount and delete the runner's directory (sticky: keep its state)
	OpStickyReset Op = "host.stickyReset" // drop a sticky key's kept state
	OpStartUnit   Op = "host.startUnit"   // the runner's systemd service
	OpStopUnit    Op = "host.stopUnit"
	OpUnitActive  Op = "host.unitActive"
	OpReadFile    Op = "host.readFile" // small file from the runner's root (prep phases)
	OpNetPid      Op = "host.netPid"   // the pid holding a userns runner's network namespace
)

// Request is one command. Only the fields of its Op are used.
type Request struct {
	Op         Op      `json:"op"`
	Runner     string  `json:"runner"`               // runner name
	ImageID    string  `json:"imageID,omitempty"`    // Unpack/PrepareRoot: rootfs/<id>
	ResolvConf string  `json:"resolvConf,omitempty"` // PrepareRoot
	Sticky     string  `json:"sticky,omitempty"`     // PrepareRoot, StickyReset: the key
	Spec       []byte  `json:"spec,omitempty"`       // PrepareRoot: the sandbox spec (JSON), validated by the helper
	Path       string  `json:"path,omitempty"`       // ReadFile: absolute path inside the runner
	Unit       string  `json:"unit,omitempty"`       // unit ops: runbox-host-runner-<12 hex> (gha- for 0.2x runners)
	Slice      string  `json:"slice,omitempty"`      // StartUnit: one of the slices the root phase created
	NetPid     int     `json:"netPid,omitempty"`     // StartUnit: the runner's holder
	CPUs       float64 `json:"cpus,omitempty"`       // StartUnit limits
	MemoryMB   int64   `json:"memoryMB,omitempty"`
	Pids       int64   `json:"pids,omitempty"`
	Shares     int64   `json:"shares,omitempty"`
	LowMB      int64   `json:"lowMB,omitempty"`
}

// Response: OK, or the error text; Active for OpUnitActive, Data for
// OpReadFile, Pid for OpNetPid.
type Response struct {
	Err    string `json:"err,omitempty"`
	Active bool   `json:"active,omitempty"`
	Data   []byte `json:"data,omitempty"`
	Pid    int    `json:"pid,omitempty"`
}

// Limits on what a request may carry.
var (
	runnerName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	unitName   = regexp.MustCompile(`^(runbox|gha)-host-runner-[0-9a-f]{12}$`) // gha-: runners started by 0.2x
	imageID    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	stickyKey  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,99}$`)
)

// Policy is what the root parent knows independently of the child: where
// host runners live and which slices it created.
type Policy struct {
	Dir    string          // the host runtime's directory (host.Dir)
	Slices map[string]bool // slices the root phase created ("" = system.slice allowed)
}

// Validate checks a request against the policy; it never touches the system.
func (p Policy) Validate(r Request) error {
	check, ok := map[Op]func(Policy, Request) error{
		OpUnpackImage: validUnpack, OpPrepareRoot: validPrepare, OpCleanupRoot: validRunner, OpMakeDirs: validRunner, OpStickyReset: validSticky,
		OpReadFile: validRead, OpStartUnit: validStart, OpStopUnit: validUnit, OpUnitActive: validUnit, OpNetPid: validRunner,
	}[r.Op]
	if !ok {
		return fmt.Errorf("unknown op %q", r.Op)
	}
	return check(p, r)
}

func validUnpack(_ Policy, r Request) error {
	if !imageID.MatchString(r.ImageID) {
		return fmt.Errorf("image id %q: not an image id", r.ImageID)
	}
	return nil
}

func validSticky(_ Policy, r Request) error {
	if !stickyKey.MatchString(r.Sticky) {
		return fmt.Errorf("sticky key %q", r.Sticky)
	}
	return nil
}

func validRunner(_ Policy, r Request) error {
	if !runnerName.MatchString(r.Runner) {
		return fmt.Errorf("runner %q: not a runner name", r.Runner)
	}
	return nil
}

func validPrepare(p Policy, r Request) error {
	if err := validRunner(p, r); err != nil {
		return err
	}
	if !imageID.MatchString(r.ImageID) || len(r.ResolvConf) > 4096 || len(r.Spec) > 1<<20 || (r.Sticky != "" && !stickyKey.MatchString(r.Sticky)) {
		return errors.New("prepare: bad image id, resolv.conf, spec or sticky key")
	}
	return nil
}

func validRead(p Policy, r Request) error {
	if err := validRunner(p, r); err != nil {
		return err
	}
	if !filepath.IsAbs(r.Path) || filepath.Clean(r.Path) != r.Path || r.Path == "/" {
		return fmt.Errorf("read: path %q", r.Path)
	}
	return nil
}

func validUnit(_ Policy, r Request) error {
	if !unitName.MatchString(r.Unit) {
		return fmt.Errorf("unit %q: not a runner unit", r.Unit)
	}
	return nil
}

func validStart(p Policy, r Request) error {
	if !runnerName.MatchString(r.Runner) || !unitName.MatchString(r.Unit) {
		return fmt.Errorf("runner %q / unit %q: not a runner", r.Runner, r.Unit)
	}
	if !p.Slices[r.Slice] {
		return fmt.Errorf("slice %q: not a runner slice", r.Slice)
	}
	if r.NetPid <= 1 || r.CPUs < 0 || r.MemoryMB < 0 || r.Pids < 0 || r.Shares < 0 || r.LowMB < 0 {
		return errors.New("start: bad pid or limits")
	}
	return nil
}

// RunnerDir is the runner's directory under the policy's Dir.
func (p Policy) RunnerDir(runner string) string { return filepath.Join(p.Dir, "runners", runner) }

// RootfsDir is an unpacked image under the policy's Dir.
func (p Policy) RootfsDir(id string) string { return filepath.Join(p.Dir, "rootfs", id) }

// Encode / Decode one message (one SEQPACKET datagram).
func Encode(v any) ([]byte, error) { return json.Marshal(v) }

// Decode a request strictly (unknown fields are refused).
func Decode(b []byte) (Request, error) {
	var r Request
	err := decodeStrict(b, &r)
	return r, err
}

func decodeStrict(b []byte, v any) error {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	return d.Decode(v)
}
