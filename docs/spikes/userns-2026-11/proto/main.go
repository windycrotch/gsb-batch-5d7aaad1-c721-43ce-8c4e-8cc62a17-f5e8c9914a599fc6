//go:build linux

// Prototype for rfc GHA-026 phase 5: a host runner in its own user
// namespace, without chown-ing the image and without subuid/newuidmap.
//
//   - the child is cloned into new user, mount, pid, uts, ipc, net and
//     cgroup namespaces, with the kernel writing its uid/gid maps
//     (0 -> Base, Size ids) and Credential{0,0} so it is root *inside*
//     (without it, it runs as the unmapped overflow uid 65534 and every
//     mount fails with EPERM - the first prototype's bug);
//   - the parent (host root) then ID-maps the unpacked image (lower) to the
//     child's user namespace (open_tree + mount_setattr MOUNT_ATTR_IDMAP),
//     puts an overlay over it, wires a veth into the child's netns and
//     hands it a delegated cgroup;
//   - the child builds the runner's root (proc, sys, cgroup, /dev, tmpfs,
//     Docker dir), pivots and runs /probe.sh.
//
// Usage (root): proto <dir with lower/ and lower/probe.sh>. Scratch hosts
// only: adds a veth, a NAT rule and a cgroup, all removed on exit.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	base   = 300000
	size   = 65536
	cgroup = "/sys/fs/cgroup/gha-userns-proto"
	vethH  = "gup0"
	vethC  = "gup1"
	hostIP = "10.250.0.1"
	ctrIP  = "10.250.0.2"
	subnet = "10.250.0.0/30"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "child" {
		if err := child(os.Args[2]); err != nil {
			fmt.Println("child FAIL", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 2 {
		fmt.Println("usage: proto <dir>")
		os.Exit(2)
	}
	err := parent(os.Args[1])
	cleanup(os.Args[1])
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
}

func parent(r string) error {
	for _, d := range []string{"upper", "work", "merged", "idlower", "docker"} {
		if err := os.MkdirAll(filepath.Join(r, d), 0o755); err != nil {
			return err
		}
	}
	for _, d := range []string{"upper", "docker"} {
		if err := os.Chown(filepath.Join(r, d), base, base); err != nil {
			return err
		}
	}
	cg, err := delegatedCgroup()
	if err != nil {
		return err
	}
	defer cg.Close()
	rd, wr, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command("/proc/self/exe", "child", r)
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = os.Stdout, os.Stdout, []*os.File{rd}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWUTS |
			syscall.CLONE_NEWIPC | syscall.CLONE_NEWNET | syscall.CLONE_NEWCGROUP,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: base, Size: size}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: base, Size: size}},
		Credential:  &syscall.Credential{Uid: 0, Gid: 0},
		// apt drops to _apt with setgroups(2); Go writes "deny" otherwise.
		GidMappingsEnableSetgroups: true,
		UseCgroupFD:                true,
		CgroupFD:                   int(cg.Fd()),
		Pdeathsig:                  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start child: %w", err)
	}
	rd.Close()
	if err := prepare(r, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	_, _ = wr.Write([]byte("go"))
	wr.Close()
	werr := cmd.Wait()
	report(r)
	return werr
}

// prepare: everything only host root can do, once the child's namespaces exist.
func prepare(r string, pid int) error {
	if err := idmap(filepath.Join(r, "lower"), filepath.Join(r, "idlower"), pid); err != nil {
		return err
	}
	opts := "lowerdir=" + filepath.Join(r, "idlower") + ",upperdir=" + filepath.Join(r, "upper") +
		",workdir=" + filepath.Join(r, "work")
	if err := unix.Mount("overlay", filepath.Join(r, "merged"), "overlay", 0, opts); err != nil {
		return fmt.Errorf("overlay: %w", err)
	}
	fmt.Println("overlay on an ID-mapped lower: ok")
	p := strconv.Itoa(pid)
	return sh([][]string{
		{"ip", "link", "add", vethH, "type", "veth", "peer", "name", vethC},
		{"ip", "link", "set", vethC, "netns", p},
		{"ip", "addr", "add", hostIP + "/30", "dev", vethH},
		{"ip", "link", "set", vethH, "up"},
		{"iptables", "-t", "nat", "-I", "POSTROUTING", "-s", subnet, "-j", "MASQUERADE"},
		{"iptables", "-I", "DOCKER-USER", "-i", vethH, "-j", "ACCEPT"},
		{"iptables", "-I", "DOCKER-USER", "-o", vethH, "-j", "ACCEPT"},
	})
}

func idmap(src, dst string, pid int) error {
	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/user", pid))
	if err != nil {
		return err
	}
	defer ns.Close()
	tree, err := unix.OpenTree(unix.AT_FDCWD, src, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open_tree: %w", err)
	}
	defer unix.Close(tree)
	attr := &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_IDMAP, Userns_fd: uint64(ns.Fd())}
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, attr); err != nil {
		return fmt.Errorf("idmap: %w", err)
	}
	if err := unix.MoveMount(tree, "", unix.AT_FDCWD, dst, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount: %w", err)
	}
	return nil
}

// delegatedCgroup: a cgroup the child's root (host uid base) may manage.
func delegatedCgroup() (*os.File, error) {
	if err := os.Mkdir(cgroup, 0o755); err != nil && !os.IsExist(err) {
		return nil, err
	}
	for _, f := range []string{"", "cgroup.procs", "cgroup.subtree_control", "cgroup.threads"} {
		if err := os.Chown(filepath.Join(cgroup, f), base, base); err != nil {
			return nil, err
		}
	}
	return os.Open(cgroup)
}

// report: what the host sees of files the runner's root wrote.
func report(r string) {
	var st unix.Stat_t
	if unix.Stat(filepath.Join(r, "upper/root/written-by-runner"), &st) == nil {
		fmt.Printf("host view: file written by runner root is owned by %d:%d\n", st.Uid, st.Gid)
	}
	if unix.Stat(filepath.Join(r, "lower/usr/bin/apt"), &st) == nil {
		fmt.Printf("host view: image lower still owned by %d (no chown)\n", st.Uid)
	}
}

func cleanup(r string) {
	_ = unix.Unmount(filepath.Join(r, "merged"), unix.MNT_DETACH)
	_ = unix.Unmount(filepath.Join(r, "idlower"), unix.MNT_DETACH)
	quiet([][]string{
		{"ip", "link", "del", vethH},
		{"iptables", "-t", "nat", "-D", "POSTROUTING", "-s", subnet, "-j", "MASQUERADE"},
		{"iptables", "-D", "DOCKER-USER", "-i", vethH, "-j", "ACCEPT"},
		{"iptables", "-D", "DOCKER-USER", "-o", vethH, "-j", "ACCEPT"},
	})
	removeCgroup(cgroup)
}

// removeCgroup: children first (the nested dockerd's cgroups).
func removeCgroup(d string) {
	es, _ := os.ReadDir(d)
	for _, e := range es {
		if e.IsDir() {
			removeCgroup(filepath.Join(d, e.Name()))
		}
	}
	_ = os.Remove(d)
}

func child(r string) error {
	buf := make([]byte, 2)
	if _, err := os.NewFile(3, "sync").Read(buf); err != nil || string(buf) != "go" {
		return fmt.Errorf("parent did not finish setup: %v", err)
	}
	if err := sh([][]string{
		{"ip", "link", "set", "lo", "up"},
		{"ip", "addr", "add", ctrIP + "/30", "dev", vethC},
		{"ip", "link", "set", vethC, "up"},
		{"ip", "route", "add", "default", "via", hostIP},
	}); err != nil {
		return err
	}
	m := filepath.Join(r, "merged")
	at := func(p string) string { return filepath.Join(m, p) }
	ro := uintptr(unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	steps := []struct {
		name               string
		src, dst, fs, data string
		flags              uintptr
	}{
		{"private", "", "/", "", "", unix.MS_REC | unix.MS_SLAVE},
		{"proc", "proc", at("/proc"), "proc", "", ro},
		// rw: a nested privileged container mounts sysfs rw, and in a user
		// namespace the kernel refuses a mount less restrictive than the
		// visible one. sysfs files are owned by host root (unmapped here),
		// so writes stay denied - the probe's sys:write checks that.
		{"sysfs", "sysfs", at("/sys"), "sysfs", "", ro},
		{"cgroup", "cgroup2", at("/sys/fs/cgroup"), "cgroup2", "", ro},
		{"tmp", "tmpfs", at("/tmp"), "tmpfs", "mode=1777", unix.MS_NOSUID | unix.MS_NODEV},
		{"run", "tmpfs", at("/run"), "tmpfs", "mode=755", unix.MS_NOSUID | unix.MS_NODEV},
		{"dev", "tmpfs", at("/dev"), "tmpfs", "mode=755", unix.MS_NOSUID | unix.MS_NOEXEC},
	}
	for _, s := range steps {
		if err := unix.Mount(s.src, s.dst, s.fs, s.flags, s.data); err != nil {
			return fmt.Errorf("step %s: %w", s.name, err)
		}
	}
	if err := devices(at); err != nil {
		return err
	}
	if err := unix.Mount(filepath.Join(r, "docker"), at("/var/lib/docker"), "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("step docker: %w", err)
	}
	_ = os.Remove(at("/etc/resolv.conf"))
	if err := os.WriteFile(at("/etc/resolv.conf"), []byte("nameserver 1.1.1.1\n"), 0o644); err != nil {
		return fmt.Errorf("resolv.conf: %w", err)
	}
	_ = unix.Sethostname([]byte("userns-proto"))
	if err := pivot(m); err != nil {
		return fmt.Errorf("pivot: %w", err)
	}
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "DEBIAN_FRONTEND=noninteractive"}
	return syscall.Exec("/bin/bash", []string{"bash", "/probe.sh"}, env)
}

// devices: the host runner's minimal /dev (sandbox.Devices + pts, shm, tun).
func devices(at func(string) string) error {
	for _, d := range []string{"null", "zero", "full", "random", "urandom", "tty", "net/tun"} {
		t := at("/dev/" + d)
		_ = os.MkdirAll(filepath.Dir(t), 0o755)
		if f, err := os.Create(t); err == nil {
			f.Close()
		}
		if err := unix.Mount("/dev/"+d, t, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("step dev %s: %w", d, err)
		}
	}
	for _, d := range []string{"pts", "shm"} {
		_ = os.Mkdir(at("/dev/"+d), 0o755)
	}
	if err := unix.Mount("devpts", at("/dev/pts"), "devpts", unix.MS_NOSUID|unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"); err != nil {
		return fmt.Errorf("step devpts: %w", err)
	}
	if err := unix.Mount("shm", at("/dev/shm"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=1777"); err != nil {
		return fmt.Errorf("step shm: %w", err)
	}
	for l, t := range map[string]string{"ptmx": "pts/ptmx", "fd": "/proc/self/fd", "stdin": "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		_ = os.Symlink(t, at("/dev/"+l))
	}
	return nil
}

func pivot(root string) error {
	if err := unix.Chdir(root); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return err
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return err
	}
	return unix.Chdir("/")
}

func sh(cmds [][]string) error {
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %w: %s", c, err, out)
		}
	}
	return nil
}

func quiet(cmds [][]string) {
	for _, c := range cmds {
		_ = exec.Command(c[0], c[1:]...).Run()
	}
}
