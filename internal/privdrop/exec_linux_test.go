//go:build linux

package privdrop

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// prctlCall is one recorded allThreadsSyscall invocation.
type prctlCall struct{ trap, a1, a2, a3 uintptr }

// fakeSyscalls replaces allThreadsSyscall with a recorder. errFor decides the
// errno returned for a call (nil: always success).
func fakeSyscalls(t *testing.T, errFor func(prctlCall) syscall.Errno) *[]prctlCall {
	t.Helper()
	var calls []prctlCall
	orig := allThreadsSyscall
	allThreadsSyscall = func(trap, a1, a2, a3 uintptr) (uintptr, uintptr, syscall.Errno) {
		c := prctlCall{trap, a1, a2, a3}
		calls = append(calls, c)
		if errFor != nil {
			return 0, 0, errFor(c)
		}
		return 0, 0, 0
	}
	t.Cleanup(func() { allThreadsSyscall = orig })
	return &calls
}

// asRoot makes Exec believe it runs as root.
func asRoot(t *testing.T) {
	t.Helper()
	orig := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = orig })
}

// captured is what Exec handed to startChild, copied before the fake mutates cmd.
type captured struct {
	path   string
	args   []string
	env    []string
	attr   syscall.SysProcAttr
	cred   syscall.Credential
	stdin  any
	stdout any
	stderr any
}

// fakeStart replaces startChild. It records the command and then runs run
// (nil: return startErr without starting anything).
func fakeStart(t *testing.T, startErr error, run func(*exec.Cmd) error) *[]captured {
	t.Helper()
	var got []captured
	orig := startChild
	startChild = func(c *exec.Cmd) error {
		cp := captured{path: c.Path, args: append([]string(nil), c.Args...), env: append([]string(nil), c.Env...),
			stdin: c.Stdin, stdout: c.Stdout, stderr: c.Stderr}
		if c.SysProcAttr != nil {
			cp.attr = *c.SysProcAttr
			cp.attr.AmbientCaps = append([]uintptr(nil), c.SysProcAttr.AmbientCaps...)
			if c.SysProcAttr.Credential != nil {
				cp.cred = *c.SysProcAttr.Credential
				cp.cred.Groups = append([]uint32(nil), c.SysProcAttr.Credential.Groups...)
			}
		}
		got = append(got, cp)
		if run == nil {
			return startErr
		}
		return run(c)
	}
	t.Cleanup(func() { startChild = orig })
	return &got
}

// runShell turns the captured command into a harmless unprivileged shell
// script (no credential change, no ambient caps) and starts it for real.
func runShell(t *testing.T, script string, mutate func(*exec.Cmd)) func(*exec.Cmd) error {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	return func(c *exec.Cmd) error {
		c.Path = sh
		c.Args = []string{"sh", "-c", script}
		c.SysProcAttr = nil
		c.Stdin = nil
		if mutate != nil {
			mutate(c)
		}
		return c.Start()
	}
}

// nonRootUser returns a resolvable user with uid != 0 and its expected ids.
func nonRootUser(t *testing.T) (name string, uid, gid uint32, groups []uint32) {
	t.Helper()
	u, err := user.Current()
	if err != nil || u.Uid == "0" {
		u, err = user.Lookup("nobody")
		if err != nil {
			t.Skip("no non-root user to resolve")
		}
	}
	uid, gid, groups, err = Target(u.Username)
	if err != nil || uid == 0 {
		t.Skipf("cannot resolve %q as non-root: %v", u.Username, err)
	}
	return u.Username, uid, gid, groups
}

func TestIsChild(t *testing.T) {
	t.Setenv(EnvChild, "1")
	if !IsChild() {
		t.Fatal("EnvChild=1 not detected")
	}
	for _, v := range []string{"", "0", "true", "1 "} {
		t.Setenv(EnvChild, v)
		if IsChild() {
			t.Fatalf("EnvChild=%q treated as child", v)
		}
	}
	os.Unsetenv(EnvChild)
	if IsChild() {
		t.Fatal("unset EnvChild treated as child")
	}
}

func TestNamesUnknownAndEmpty(t *testing.T) {
	if got := strings.Join(Names(1<<unix.CAP_SETUID|1<<40|1<<63), ","); got != "setuid,cap40,cap63" {
		t.Fatalf("names: %s", got)
	}
	if Names(0) != nil {
		t.Fatal("empty mask must render nothing")
	}
}

func TestTargetNumericAndGroups(t *testing.T) {
	name, uid, gid, groups := nonRootUser(t)
	u, _ := user.Lookup(name)
	if strconv.Itoa(int(uid)) != u.Uid || strconv.Itoa(int(gid)) != u.Gid {
		t.Fatalf("Target(%s) = %d/%d, want %s/%s", name, uid, gid, u.Uid, u.Gid)
	}
	ids, _ := u.GroupIds()
	if len(groups) != len(ids) {
		t.Fatalf("groups %v, want %v", groups, ids)
	}
	uid2, gid2, _, err := Target(u.Uid)
	if err != nil || uid2 != uid || gid2 != gid {
		t.Fatalf("Target(%s) numeric = %d/%d %v", u.Uid, uid2, gid2, err)
	}
	if _, _, _, err := Target("4294967294999"); err == nil {
		t.Fatal("unknown numeric uid accepted")
	}
}

func TestLockDownDropsAllButKeptThenSetsNoNewPrivs(t *testing.T) {
	calls := fakeSyscalls(t, nil)
	keep := []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_CHOWN}
	if err := lockDown(keep); err != nil {
		t.Fatal(err)
	}
	c := *calls
	want := int(unix.CAP_LAST_CAP) + 1 - len(keep) + 1
	if len(c) != want {
		t.Fatalf("%d prctl calls, want %d", len(c), want)
	}
	dropped := map[uintptr]bool{}
	for _, x := range c[:len(c)-1] {
		if x.trap != syscall.SYS_PRCTL || x.a1 != unix.PR_CAPBSET_DROP || x.a3 != 0 {
			t.Fatalf("unexpected call %+v", x)
		}
		dropped[x.a2] = true
	}
	for cap := uintptr(0); cap <= unix.CAP_LAST_CAP; cap++ {
		kept := cap == unix.CAP_SYS_ADMIN || cap == unix.CAP_CHOWN
		if dropped[cap] == kept {
			t.Fatalf("cap %d: dropped=%v kept=%v", cap, dropped[cap], kept)
		}
	}
	last := c[len(c)-1]
	if last != (prctlCall{syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0}) {
		t.Fatalf("last call %+v, want PR_SET_NO_NEW_PRIVS=1", last)
	}
}

func TestLockDownEmptyKeepDropsEverything(t *testing.T) {
	calls := fakeSyscalls(t, nil)
	if err := lockDown(nil); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != int(unix.CAP_LAST_CAP)+2 {
		t.Fatalf("%d calls, want every cap + no_new_privs", len(*calls))
	}
}

func TestLockDownToleratesEINVAL(t *testing.T) {
	// Caps unknown to the running kernel return EINVAL: not an error.
	calls := fakeSyscalls(t, func(c prctlCall) syscall.Errno {
		if c.a1 == unix.PR_CAPBSET_DROP && c.a2 == unix.CAP_LAST_CAP {
			return syscall.EINVAL
		}
		return 0
	})
	if err := lockDown(nil); err != nil {
		t.Fatal(err)
	}
	if last := (*calls)[len(*calls)-1]; last.a1 != unix.PR_SET_NO_NEW_PRIVS {
		t.Fatal("no_new_privs not set after EINVAL")
	}
}

func TestLockDownFailsOnDropError(t *testing.T) {
	calls := fakeSyscalls(t, func(c prctlCall) syscall.Errno {
		if c.a1 == unix.PR_CAPBSET_DROP && c.a2 == unix.CAP_NET_ADMIN {
			return syscall.EPERM
		}
		return 0
	})
	err := lockDown(nil)
	if !errors.Is(err, syscall.EPERM) || !strings.Contains(err.Error(), "capability "+strconv.Itoa(unix.CAP_NET_ADMIN)) {
		t.Fatalf("err = %v", err)
	}
	for _, c := range *calls {
		if c.a1 == unix.PR_SET_NO_NEW_PRIVS || c.a2 > unix.CAP_NET_ADMIN {
			t.Fatalf("continued after failure: %+v", c)
		}
	}
}

func TestLockDownFailsOnNoNewPrivsError(t *testing.T) {
	fakeSyscalls(t, func(c prctlCall) syscall.Errno {
		if c.a1 == unix.PR_SET_NO_NEW_PRIVS {
			return syscall.EINVAL // EINVAL is only tolerated for CAPBSET_DROP
		}
		return 0
	})
	if err := lockDown(nil); !errors.Is(err, syscall.EINVAL) || !strings.Contains(err.Error(), "no_new_privs") {
		t.Fatalf("err = %v", err)
	}
}

func TestBoundingMatchesProc(t *testing.T) {
	got, err := Bounding()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Skip("no /proc")
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "CapBnd:"); ok {
			want, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("Bounding = %#x, /proc says %#x", got, want)
			}
			return
		}
	}
	t.Skip("no CapBnd in /proc/self/status")
}

func TestExecRefusesWhenEuidNotRoot(t *testing.T) {
	orig := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = orig })
	calls := fakeSyscalls(t, nil)
	starts := fakeStart(t, nil, nil)
	if _, err := Exec("nobody", VolumeCaps); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v", err)
	}
	if len(*calls) != 0 || len(*starts) != 0 {
		t.Fatal("locked down or started without root")
	}
}

func TestExecRefusesRootTarget(t *testing.T) {
	asRoot(t)
	calls := fakeSyscalls(t, nil)
	starts := fakeStart(t, nil, nil)
	for _, name := range []string{"root", "0"} {
		if _, err := Exec(name, nil); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("Exec(%q) err = %v", name, err)
		}
	}
	if len(*calls) != 0 || len(*starts) != 0 {
		t.Fatal("locked down or started for root target")
	}
}

func TestExecUnknownUser(t *testing.T) {
	asRoot(t)
	calls := fakeSyscalls(t, nil)
	starts := fakeStart(t, nil, nil)
	if _, err := Exec("no-such-user-gha", nil); err == nil || !strings.Contains(err.Error(), "no-such-user-gha") {
		t.Fatalf("err = %v", err)
	}
	if len(*calls) != 0 || len(*starts) != 0 {
		t.Fatal("locked down or started for unknown user")
	}
}

func TestExecExecutableError(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	calls := fakeSyscalls(t, nil)
	starts := fakeStart(t, nil, nil)
	orig := executable
	boom := errors.New("no /proc/self/exe")
	executable = func() (string, error) { return "", boom }
	t.Cleanup(func() { executable = orig })
	if _, err := Exec(name, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if len(*calls) != 0 || len(*starts) != 0 {
		t.Fatal("locked down or started without executable")
	}
}

func TestExecLockDownFailureDoesNotStart(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	fakeSyscalls(t, func(prctlCall) syscall.Errno { return syscall.EPERM })
	starts := fakeStart(t, nil, nil)
	if _, err := Exec(name, VolumeCaps); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("err = %v", err)
	}
	if len(*starts) != 0 {
		t.Fatal("child started although lockDown failed")
	}
}

func TestExecBuildsChildCommand(t *testing.T) {
	name, uid, gid, groups := nonRootUser(t)
	asRoot(t)
	t.Setenv("GHA_TEST_PARENT_VAR", "kept")
	calls := fakeSyscalls(t, nil)
	boom := errors.New("start failed")
	starts := fakeStart(t, boom, nil)
	caps := []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_SYS_PTRACE}
	extra := []string{"GHA_SCALESET_FILE_0=/etc/x|eA==", "OTHER=1"}

	code, err := Exec(name, caps, extra...)
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "start as "+name) || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if len(*starts) != 1 {
		t.Fatalf("%d starts", len(*starts))
	}
	got := (*starts)[0]

	self, _ := os.Executable()
	if got.path != self || got.args[0] != self || !reflect.DeepEqual(got.args[1:], os.Args[1:]) {
		t.Fatalf("path=%q args=%q, want %q %q", got.path, got.args, self, os.Args[1:])
	}
	if got.cred.Uid != uid || got.cred.Gid != gid || !reflect.DeepEqual(got.cred.Groups, groups) {
		t.Fatalf("credential %+v, want uid=%d gid=%d groups=%v", got.cred, uid, gid, groups)
	}
	if got.cred.NoSetGroups {
		t.Fatal("NoSetGroups set: parent's root groups would leak")
	}
	if !reflect.DeepEqual(got.attr.AmbientCaps, caps) {
		t.Fatalf("ambient %v, want %v", got.attr.AmbientCaps, caps)
	}
	if got.attr.Setpgid {
		t.Fatal("Setpgid must stay false")
	}
	if got.stdin != os.Stdin || got.stdout != os.Stdout || got.stderr != os.Stderr {
		t.Fatal("stdio not inherited")
	}
	// Env: parent env, then the child marker, then the extra (handoff) vars.
	n := len(got.env)
	if n < 3 || got.env[n-3] != EnvChild+"=1" || !reflect.DeepEqual(got.env[n-2:], extra) {
		t.Fatalf("env tail %q", got.env[max(0, n-3):])
	}
	if !reflect.DeepEqual(got.env[:n-3], os.Environ()) {
		t.Fatal("parent environment not passed through")
	}
	// lockDown ran (before start) with the same caps kept.
	c := *calls
	if len(c) != int(unix.CAP_LAST_CAP)+1-len(caps)+1 || c[len(c)-1].a1 != unix.PR_SET_NO_NEW_PRIVS {
		t.Fatalf("lockDown calls: %d", len(c))
	}
	for _, x := range c {
		if x.a1 == unix.PR_CAPBSET_DROP && (x.a2 == unix.CAP_SYS_ADMIN || x.a2 == unix.CAP_SYS_PTRACE) {
			t.Fatalf("kept cap %d dropped from bounding set", x.a2)
		}
	}
}

func TestExecLockDownBeforeStart(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	calls := fakeSyscalls(t, nil)
	var callsAtStart int
	fakeStart(t, nil, func(*exec.Cmd) error {
		callsAtStart = len(*calls)
		return errors.New("stop")
	})
	_, _ = Exec(name, nil)
	if callsAtStart != int(unix.CAP_LAST_CAP)+2 {
		t.Fatalf("%d prctl calls before start, want full lockDown", callsAtStart)
	}
}

func TestExecReturnsChildExitCode(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	fakeSyscalls(t, nil)
	for _, tc := range []struct {
		script string
		code   int
	}{{"exit 0", 0}, {"exit 7", 7}, {"exit 1", 1}} {
		fakeStart(t, nil, runShell(t, tc.script, nil))
		code, err := Exec(name, nil)
		if err != nil || code != tc.code {
			t.Fatalf("%s: code=%d err=%v", tc.script, code, err)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestExecWaitErrorIsReported(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	fakeSyscalls(t, nil)
	fakeStart(t, nil, runShell(t, "echo hi", func(c *exec.Cmd) { c.Stdout = failWriter{} }))
	code, err := Exec(name, nil)
	if err == nil || code != 1 {
		t.Fatalf("code=%d err=%v, want 1 and the wait error", code, err)
	}
}

func TestExecForwardsSignals(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	fakeSyscalls(t, nil)
	// Keep this test process alive if SIGHUP lands before Exec's Notify.
	guard := make(chan os.Signal, 16)
	signal.Notify(guard, syscall.SIGHUP)
	defer signal.Stop(guard)

	ready := filepath.Join(t.TempDir(), "ready")
	script := "trap 'exit 42' HUP; : > " + ready + "; while :; do sleep 0.05; done"
	fakeStart(t, nil, runShell(t, script, nil))

	type res struct {
		code int
		err  error
	}
	done := make(chan res, 1)
	go func() {
		code, err := Exec(name, nil)
		done <- res{code, err}
	}()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case r := <-done:
			if r.err != nil || r.code != 42 {
				t.Fatalf("code=%d err=%v, want 42 from forwarded SIGHUP", r.code, r.err)
			}
			return
		case <-tick.C:
			if _, err := os.Stat(ready); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
			}
		case <-deadline:
			t.Fatal("child did not exit after SIGHUP")
		}
	}
}

// rfc GHA-026: the child of a serving (root) parent locks itself down: the
// same bounding-set drops as lockDown, setpcap out of ambient, capset to
// the kept set, then no_new_privs. Not for Exec's children.
func TestLockDownChild(t *testing.T) {
	calls := fakeSyscalls(t, nil)
	t.Setenv(EnvChild, "")
	t.Setenv(EnvKeepCaps, "21,0")
	if err := LockDownChild(); err != nil || len(*calls) != 0 {
		t.Fatalf("not a child: must do nothing: %v %v", err, *calls)
	}
	t.Setenv(EnvChild, "1")
	if err := LockDownChild(); err != nil {
		t.Fatal(err)
	}
	c := *calls
	if _, still := os.LookupEnv(EnvKeepCaps); still {
		t.Fatal("marker left in the environment (would reach runners)")
	}
	drops := 0
	for _, x := range c {
		if x.trap == syscall.SYS_PRCTL && x.a1 == unix.PR_CAPBSET_DROP {
			if x.a2 == unix.CAP_SYS_ADMIN || x.a2 == unix.CAP_CHOWN {
				t.Fatalf("kept cap %d dropped", x.a2)
			}
			drops++
		}
	}
	if drops != int(unix.CAP_LAST_CAP)+1-2 {
		t.Fatalf("%d drops", drops)
	}
	n := len(c)
	if c[n-3] != (prctlCall{syscall.SYS_PRCTL, unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_LOWER, unix.CAP_SETPCAP}) ||
		c[n-2].trap != unix.SYS_CAPSET || c[n-1] != (prctlCall{syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0}) {
		t.Fatalf("tail %+v", c[n-3:])
	}
	// Exec's child (no marker): nothing
	*calls = nil
	if err := LockDownChild(); err != nil || len(*calls) != 0 {
		t.Fatalf("second call: %v %v", err, *calls)
	}
	if capList([]uintptr{21, 0}) != "21,0" {
		t.Fatal("capList")
	}
}

// ExecServe: the parent does NOT lock itself down (it stays root to serve),
// the child gets the keep-caps marker, setpcap for its own lock-down,
// Pdeathsig and the socket as fd 3. Plain Exec has none of that (above).
func TestExecServeBuildsServingChild(t *testing.T) {
	name, _, _, _ := nonRootUser(t)
	asRoot(t)
	calls := fakeSyscalls(t, nil)
	var extraFiles int
	starts := fakeStart(t, nil, runShell(t, "exit 0", func(c *exec.Cmd) { extraFiles = len(c.ExtraFiles) }))
	served := make(chan bool, 1)
	code, err := ExecServe(name, []uintptr{unix.CAP_CHOWN}, func(f *os.File) error {
		served <- f != nil
		_, _ = f.Read(make([]byte, 1)) // until the child's end closes (it exits)
		return nil
	})
	if err != nil || code != 0 {
		t.Fatalf("ExecServe = %d, %v", code, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("parent locked itself down: %v", *calls)
	}
	got := (*starts)[0]
	if got.attr.Pdeathsig != syscall.SIGKILL || extraFiles != 1 {
		t.Fatalf("pdeathsig %v, extra files %d", got.attr.Pdeathsig, extraFiles)
	}
	if !reflect.DeepEqual(got.attr.AmbientCaps, []uintptr{unix.CAP_CHOWN, unix.CAP_SETPCAP}) {
		t.Fatalf("ambient %v", got.attr.AmbientCaps)
	}
	if !strings.Contains(strings.Join(got.env, " "), EnvKeepCaps+"=0") {
		t.Fatalf("no keep-caps marker in %v", got.env)
	}
	if !<-served {
		t.Fatal("serve not called with the parent's end")
	}
}
