//go:build linux

// proto2: the host runner's user namespace with the real network topology
// (rfc GHA-026 phase 5). Unlike proto/ (fresh netns + parent-wired veth),
// the runner joins the gha-ci bridge with the holder container's interface:
// the child gets its own network namespace (CLONE_NEWNET, owned by its user
// namespace - dockerd inside needs NET_ADMIN over it, and sysfs needs a
// superblock owned by its userns), and the parent moves the holder's eth0
// into it. The holder still exists for Docker's IPAM, labels and inventory.
//
// Usage (root, scratch host):
//
//	proto2 <dir> <holder pid> <ip> <prefixlen> <gateway>
//
// dir holds lower/ (unpacked runner image) and lower/probe.sh.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	base   = 300000
	size   = 65536
	cgroup = "/sys/fs/cgroup/gha-userns-proto2"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "child" {
		if err := child(os.Args[2]); err != nil {
			fmt.Println("child FAIL", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 6 {
		fmt.Println("usage: proto2 <dir> <holder pid> <ip> <prefixlen> <gateway>")
		os.Exit(2)
	}
	holder, err := strconv.Atoi(os.Args[2])
	if err != nil {
		fmt.Println("bad pid:", err)
		os.Exit(2)
	}
	err = parent(os.Args[1], holder, os.Args[3], os.Args[4], os.Args[5])
	cleanup(os.Args[1])
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
}

func parent(r string, holder int, ip, plen, gw string) error {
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
	if err := os.WriteFile(filepath.Join(r, "net.conf"), []byte(ip+" "+plen+" "+gw+"\n"), 0o644); err != nil {
		return err
	}
	// DNS for the runner: the daemon's forwarder on the runner network's
	// gateway (the holder's resolv.conf points at 127.0.0.11, dead in the
	// child's own netns).
	if err := os.WriteFile(filepath.Join(r, "resolv.conf"), []byte("nameserver "+gw+"\n"), 0o644); err != nil {
		return err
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
	if err := prepare(r, cmd.Process.Pid, holder); err != nil {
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

// prepare: everything only host root can do, once the child's namespaces
// exist: ID-map the image lower, mount the overlay, and move the holder's
// interface into the child's network namespace.
func prepare(r string, pid, holder int) error {
	if err := idmap(filepath.Join(r, "lower"), filepath.Join(r, "idlower"), pid); err != nil {
		return err
	}
	opts := "lowerdir=" + filepath.Join(r, "idlower") + ",upperdir=" + filepath.Join(r, "upper") +
		",workdir=" + filepath.Join(r, "work")
	if err := unix.Mount("overlay", filepath.Join(r, "merged"), "overlay", 0, opts); err != nil {
		return fmt.Errorf("overlay: %w", err)
	}
	fmt.Println("overlay on an ID-mapped lower: ok")
	// Move the holder's eth0 into the child's network namespace (the child
	// owns it, so it has NET_ADMIN over it: dockerd's iptables work). The
	// address is flushed by the move; the child re-adds it from net.conf.
	out, err := exec.Command("nsenter", "-t", strconv.Itoa(holder), "-n",
		"ip", "link", "set", "eth0", "netns", strconv.Itoa(pid)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("move holder eth0: %w: %s", err, out)
	}
	fmt.Println("holder eth0 moved into the child's netns: ok")
	return nil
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
	// Network: the holder's eth0, moved in by the parent; own netns, so the
	// child has NET_ADMIN over it (dockerd's iptables work).
	nc, err := os.ReadFile(filepath.Join(r, "net.conf"))
	if err != nil {
		return err
	}
	f := strings.Fields(string(nc))
	if len(f) != 3 {
		return fmt.Errorf("net.conf: %q", nc)
	}
	if err := sh([][]string{
		{"ip", "link", "set", "lo", "up"},
		{"ip", "addr", "add", f[0] + "/" + f[1], "dev", "eth0"},
		{"ip", "link", "set", "eth0", "up"},
		{"ip", "route", "add", "default", "via", f[2]},
	}); err != nil {
		return fmt.Errorf("net setup: %w", err)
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
		// so writes stay denied - the probe's sys:write checks that. The
		// child's own netns: the sysfs superblock is created by this mount,
		// owned by the child's userns, so nested containers can mount it too.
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
	rc, err := os.ReadFile(filepath.Join(r, "resolv.conf"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(at("/etc/resolv.conf"), rc, 0o644); err != nil {
		return fmt.Errorf("resolv.conf: %w", err)
	}
	_ = unix.Sethostname([]byte("userns-proto2"))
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
