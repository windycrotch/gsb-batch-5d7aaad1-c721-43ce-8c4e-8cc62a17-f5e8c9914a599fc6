//go:build linux

package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// envStage marks the helper's second stage (inside the new namespaces):
// "2" reads the spec file (root), "2u" (user namespace) reads it from fd 3,
// where the parent writes it once the root is ready: the file is root's
// 0600 (it carries the registration config) and the child's root is an
// unprivileged host uid.
const envStage = brand.EnvPrefix + "HOST_RUNNER_STAGE"

// Helper is the sandbox helper (argv: <self> host-runner-sandbox <spec>),
// the main process of a host runner's systemd unit. Stage 1 joins the
// holder's network namespace (without a user namespace) and re-execs itself
// in new mount, pid, uts, ipc and cgroup namespaces (a new pid namespace
// applies to children only); stage 2 (pid 1 there) builds the root and execs
// the entrypoint. Returns the exit code.
func Helper(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: runbox host-runner-sandbox <spec.json>")
		return 64
	}
	var err error
	if st := os.Getenv(envStage); st == "2" || st == "2u" {
		err = stage2(args[0], st == "2u")
	} else {
		var code int
		code, err = stage1(args[0])
		if err == nil {
			return code
		}
	}
	fmt.Fprintln(os.Stderr, "host runner sandbox:", err)
	return 70
}

func stage1(specPath string) (int, error) {
	goruntime.LockOSThread() // setns applies to this thread; the child inherits it
	pid, err := strconv.Atoi(os.Getenv(EnvNetPid))
	if err != nil || pid <= 0 {
		return 0, errors.New(EnvNetPid + " not set")
	}
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return 0, err
	}
	var s sandbox.Spec
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("spec %s: %w", specPath, err)
	}
	if s.Userns == nil {
		// Join the holder's network namespace (the child inherits it). With a
		// user namespace the child gets its own instead (moveInterface).
		if err := joinNetns(pid); err != nil {
			return 0, err
		}
	}
	cmd, runnerCg, err := childCmd(specPath, s)
	if err != nil {
		return 0, err
	}
	defer runnerCg.Close()
	syncW, err := usernsSetup(cmd, s)
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("enter namespaces: %w", err)
	}
	if err := prepareUsernsRunner(syncW, cmd, s, raw, pid); err != nil {
		return 0, err
	}
	return waitChild(cmd)
}

// joinNetns joins the holder's network namespace.
func joinNetns(pid int) error {
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return fmt.Errorf("network namespace of the holder: %w", err)
	}
	defer ns.Close()
	if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("join the holder's network namespace: %w", err)
	}
	return nil
}

// childCmd: this binary again as stage 2, born in the runner's cgroup leaf.
func childCmd(specPath string, s sandbox.Spec) (*exec.Cmd, *os.File, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	base, stage := 0, "2"
	if s.Userns != nil {
		base, stage = s.Userns.UIDBase, "2u"
	}
	runnerCg, err := leafCgroups(base)
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(self, HelperArg, specPath)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), envStage+"="+stage)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWUTS | syscall.CLONE_NEWIPC | syscall.CLONE_NEWCGROUP,
		Pdeathsig:   syscall.SIGKILL,
		UseCgroupFD: true, CgroupFD: int(runnerCg.Fd()), // born in the runner leaf: its cgroup ns root
	}
	return cmd, runnerCg, nil
}

// prepareUsernsRunner: with a user namespace, the parent (root in the
// initial user namespace) ID-maps the image lower, mounts the overlay root,
// moves the holder's interface into the child's own network namespace,
// records the child's pid for the network metrics (root's file, outside the
// runner's root) and hands the child its spec over the pipe (EOF without a
// spec: setup failed).
func prepareUsernsRunner(syncW *os.File, cmd *exec.Cmd, s sandbox.Spec, raw []byte, holderPid int) error {
	if syncW == nil {
		return nil
	}
	defer syncW.Close()
	for _, f := range cmd.ExtraFiles {
		_ = f.Close() // the child's end; the child has its own copy
	}
	child := cmd.Process.Pid
	fail := func(err error) error {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	if err := parentOverlay(s, child); err != nil {
		return fail(fmt.Errorf("overlay (userns): %w", err))
	}
	if err := moveInterface(s, holderPid, child); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(netpidFile(filepath.Dir(s.Root)), []byte(strconv.Itoa(child)+"\n"), 0o600); err != nil {
		return fail(err)
	}
	if _, err := syncW.Write(raw); err != nil {
		return fail(fmt.Errorf("hand the spec to the runner: %w", err))
	}
	return nil
}

// moveInterface moves the holder's interface into the child's network
// namespace (its address is flushed by the move; the child re-adds it from
// the spec's net fields).
func moveInterface(s sandbox.Spec, holderPid, childPid int) error {
	if s.Net == nil || s.Net.If == "" {
		return errors.New("sandbox spec: userns without net fields")
	}
	out, err := exec.Command("nsenter", "-t", strconv.Itoa(holderPid), "-n",
		"ip", "link", "set", s.Net.If, "netns", strconv.Itoa(childPid)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("move the holder's %s into the runner's netns: %w: %s", s.Net.If, err, out)
	}
	return nil
}

// waitChild forwards signals to the child and returns its exit code.
func waitChild(cmd *exec.Cmd) (int, error) {
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		for s := range sig {
			_ = cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

// leafCgroups splits the unit's cgroup (delegated to it) into two leaves:
// "supervisor" for this process and "runner" for the runner's namespaces,
// so no process stays in the unit's own cgroup. Only then can the runner's
// dockerd enable controllers below its cgroup namespace root (cgroup v2:
// no processes in a cgroup that delegates controllers). Returns the open
// runner leaf (for CLONE_INTO_CGROUP).
func leafCgroups(base int) (*os.File, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	rel := strings.TrimSpace(strings.TrimPrefix(string(b), "0::"))
	unit := filepath.Join("/sys/fs/cgroup", rel)
	for _, leaf := range []string{"supervisor", "runner"} {
		if err := os.Mkdir(filepath.Join(unit, leaf), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("cgroup leaf %s: %w", leaf, err)
		}
	}
	if err := os.WriteFile(filepath.Join(unit, "supervisor", "cgroup.procs"), []byte("0"), 0o644); err != nil {
		return nil, fmt.Errorf("move the helper into its cgroup leaf: %w", err)
	}
	if base > 0 {
		// With a user namespace, the runner's root manages its cgroup
		// subtree; the runner leaf must be owned by the range's base uid
		// (host root is unmapped there).
		runner := filepath.Join(unit, "runner")
		for _, f := range []string{"", "cgroup.procs", "cgroup.subtree_control", "cgroup.threads"} {
			if err := os.Chown(filepath.Join(runner, f), base, base); err != nil {
				return nil, fmt.Errorf("chown runner cgroup: %w", err)
			}
		}
	}
	ctl, err := os.ReadFile(filepath.Join(unit, "cgroup.controllers"))
	if err == nil {
		_ = os.WriteFile(filepath.Join(unit, "cgroup.subtree_control"), []byte(controllers(string(ctl))), 0o644)
	}
	return os.Open(filepath.Join(unit, "runner"))
}

// controllers turns "cpu io memory" into "+cpu +io +memory".
func controllers(list string) string {
	f := strings.Fields(list)
	for i := range f {
		f[i] = "+" + f[i]
	}
	return strings.Join(f, " ")
}

// usernsSetup: with a user namespace, add the mappings to cmd and return
// the spec pipe's write end (fd 3 in the child).
func usernsSetup(cmd *exec.Cmd, s sandbox.Spec) (*os.File, error) {
	u := s.Userns
	if u == nil {
		return nil, nil
	}
	cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET
	cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: u.UIDBase, Size: u.UIDSize}}
	cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: u.UIDBase, Size: u.UIDSize}}
	// Credential{0,0} is required: without it the child runs as the unmapped
	// overflow uid 65534 with no capabilities and every mount fails EPERM.
	// setgroups is allowed for apt (drops to _apt).
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: 0, Gid: 0}
	cmd.SysProcAttr.GidMappingsEnableSetgroups = true
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{rd} // fd 3 in the child (the parent's copy closes with cmd)
	return wr, nil
}

// parentOverlay: the parent (host root) ID-maps the image lower to the
// child's user namespace and mounts the overlay root. The child sees the
// mount through the shared mount propagation (the host's root is shared).
func parentOverlay(s sandbox.Spec, pid int) error {
	dir := filepath.Dir(s.Root)
	lower, err := os.ReadFile(filepath.Join(dir, "lower"))
	if err != nil {
		return fmt.Errorf("lower path: %w", err)
	}
	lowerPath := strings.TrimSpace(string(lower))
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/user", pid))
	if err != nil {
		return err
	}
	defer ns.Close()
	tree, err := unix.OpenTree(unix.AT_FDCWD, lowerPath, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open_tree %s: %w", lowerPath, err)
	}
	defer unix.Close(tree)
	attr := &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_IDMAP, Userns_fd: uint64(ns.Fd())}
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, attr); err != nil {
		return fmt.Errorf("idmap %s: %w", lowerPath, err)
	}
	idLower := filepath.Join(dir, "idlower")
	if err := os.MkdirAll(idLower, 0o700); err != nil {
		return err
	}
	if err := unix.MoveMount(tree, "", unix.AT_FDCWD, idLower, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount: %w", err)
	}
	opts := "lowerdir=" + idLower + ",upperdir=" + filepath.Join(dir, "upper") +
		",workdir=" + filepath.Join(dir, "work")
	if err := unix.Mount("overlay", s.Root, "overlay", 0, opts); err != nil {
		return fmt.Errorf("overlay: %w", err)
	}
	return nil
}

// stage2 builds the root and execs the entrypoint. fromPipe (user
// namespace): the spec comes from the parent on fd 3, after it set up the
// root and the network.
func stage2(specPath string, fromPipe bool) error {
	var b []byte
	var err error
	if fromPipe {
		f := os.NewFile(3, "spec")
		b, err = io.ReadAll(io.LimitReader(f, 1<<20))
		f.Close()
		if err == nil && len(b) == 0 {
			err = errors.New("parent did not finish the setup")
		}
	} else {
		b, err = os.ReadFile(specPath)
	}
	if err != nil {
		return err
	}
	var s sandbox.Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("spec %s: %w", specPath, err)
	}
	if fromPipe {
		if err := usernsChildSetup(s); err != nil {
			return err
		}
	}
	return sandbox.Enter(s)
}

// usernsChildSetup: the network the parent moved in, resolv.conf and
// hostname in the overlay the parent mounted.
func usernsChildSetup(s sandbox.Spec) error {
	if err := netSetup(s); err != nil {
		return err
	}
	if s.ResolvConf != "" {
		_ = os.WriteFile(filepath.Join(s.Root, "etc", "resolv.conf"), []byte(s.ResolvConf), 0o644)
	}
	return os.WriteFile(filepath.Join(s.Root, "etc", "hostname"), []byte(s.Hostname+"\n"), 0o644)
}

// netSetup configures the interface the parent moved into this network
// namespace (the holder's): own namespace, so the runner has NET_ADMIN over
// it (its dockerd's iptables work; sysfs gets a superblock owned by this
// user namespace).
func netSetup(s sandbox.Spec) error {
	if s.Net == nil || s.Net.If == "" {
		return errors.New("sandbox spec: userns without net fields")
	}
	cmds := [][]string{
		{"ip", "link", "set", "lo", "up"},
		{"ip", "addr", "add", s.Net.IP + "/" + strconv.Itoa(s.Net.PrefixLen), "dev", s.Net.If},
		{"ip", "link", "set", s.Net.If, "up"},
		{"ip", "route", "add", "default", "via", s.Net.GW},
	}
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("net setup %v: %w: %s", c, err, out)
		}
	}
	return nil
}
