//go:build linux

package privdrop

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTargetResolvesUser(t *testing.T) {
	uid, gid, _, err := Target("root")
	if err != nil || uid != 0 || gid != 0 {
		t.Fatalf("root: %d %d %v", uid, gid, err)
	}
	if _, _, _, err := Target("0"); err != nil {
		t.Fatalf("numeric uid: %v", err)
	}
	if _, _, _, err := Target("no-such-user-gha"); err == nil {
		t.Fatal("unknown user accepted")
	}
}

func TestNames(t *testing.T) {
	m := uint64(1)<<unix.CAP_SYS_ADMIN | 1<<unix.CAP_CHOWN
	if got := strings.Join(Names(m), ","); got != "chown,sys_admin" {
		t.Fatalf("names: %s", got)
	}
}

func TestExecRefusesWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	if _, err := Exec("nobody", nil); err == nil {
		t.Fatal("must refuse when not root")
	}
}

func TestCurrent(t *testing.T) {
	if _, err := Current(); err != nil {
		t.Fatal(err)
	}
}

func TestHandoff(t *testing.T) {
	d := t.TempDir()
	p := d + "/app.pem"
	_ = os.WriteFile(p, []byte("-----BEGIN KEY-----\nsecret\n"), 0o600)
	env, err := HandoffEnv([]string{"", p})
	if err != nil || len(env) != 1 {
		t.Fatal(env, err)
	}
	k, v, _ := strings.Cut(env[0], "=")
	t.Setenv(k, v)
	got := TakeHandoff()
	if string(got[p]) != "-----BEGIN KEY-----\nsecret\n" {
		t.Fatalf("handoff: %q", got[p])
	}
	if _, set := os.LookupEnv(k); set {
		t.Fatal("handoff env not removed")
	}
	if _, err := HandoffEnv([]string{d + "/missing"}); err == nil {
		t.Fatal("missing file accepted")
	}
}
