package sandbox

import (
	"strings"
	"testing"
)

func spec() Spec {
	return Spec{
		Root: "/var/lib/gha/r1/merged", Hostname: "r1", Argv: []string{"/usr/bin/tini", "--", "/e"},
		Binds: []Bind{
			{Source: "/srv/r1/docker", Target: "/var/lib/docker"},
			{Source: "/srv/tools", Target: "/opt/tools", ReadOnly: true},
			{Source: "/srv/repos/.slots/r1", Target: "/mnt/repo", Slave: true},
		},
	}
}

func TestPlanOrderAndContent(t *testing.T) {
	steps, err := Plan(spec())
	if err != nil {
		t.Fatal(err)
	}
	if steps[0].Kind != Propagate || steps[0].Target != "/" || steps[0].Flags != FlagRec|FlagSlave {
		t.Fatalf("first step must make / rslave: %+v", steps[0])
	}
	if last := steps[len(steps)-1]; last.Kind != Pivot || last.Target != "/var/lib/gha/r1/merged" {
		t.Fatalf("last step must pivot into the root: %+v", last)
	}
	idx := map[string]int{}
	var ro, slave, blockDev bool
	for i, s := range steps {
		if s.Kind == Mount && s.FSType != "" {
			idx[s.FSType+":"+strings.TrimPrefix(s.Target, "/var/lib/gha/r1/merged")] = i
		}
		if s.Kind == Remount && s.Target == "/var/lib/gha/r1/merged/opt/tools" {
			ro = true
		}
		if s.Kind == Propagate && s.Target == "/var/lib/gha/r1/merged/mnt/repo" {
			slave = true
		}
		if s.Kind == Mount && strings.HasPrefix(s.Source, "/dev/") && !strings.Contains("/dev/null /dev/zero /dev/full /dev/random /dev/urandom /dev/tty /dev/net/tun", s.Source) {
			blockDev = true
		}
	}
	if !ro || !slave || blockDev {
		t.Fatalf("ro=%v slave=%v unexpected device=%v", ro, slave, blockDev)
	}
	if steps[idx["sysfs:/sys"]].Flags&FlagRdonly == 0 {
		t.Fatal("/sys must be read-only")
	}
	// only in a user namespace is /sys rw (host-wide files: owner unmapped)
	us := spec()
	us.Userns = &UsernsSpec{UIDBase: 1 << 20, UIDSize: 65536}
	usteps, _ := Plan(us)
	for _, s := range usteps {
		if s.FSType == "sysfs" && s.Flags&FlagRdonly != 0 {
			t.Fatal("userns: /sys rw (nested privileged containers mount it rw)")
		}
	}
	if idx["cgroup2:/sys/fs/cgroup"] < idx["sysfs:/sys"] || idx["devpts:/dev/pts"] < idx["tmpfs:/dev"] {
		t.Fatal("kernel filesystems out of order")
	}
	if steps[idx["proc:/proc"]].Flags != FlagNosuid|FlagNodev|FlagNoexec {
		t.Fatal("proc flags")
	}
}

func TestPlanRejects(t *testing.T) {
	for name, mod := range map[string]func(*Spec){
		"root /":           func(s *Spec) { s.Root = "/" },
		"relative root":    func(s *Spec) { s.Root = "r" },
		"unclean root":     func(s *Spec) { s.Root = "/a/../b" },
		"no argv":          func(s *Spec) { s.Argv = nil },
		"relative source":  func(s *Spec) { s.Binds[0].Source = "x" },
		"target /":         func(s *Spec) { s.Binds[0].Target = "/" },
		"unclean target":   func(s *Spec) { s.Binds[0].Target = "/a/../../etc" },
		"target under dev": func(s *Spec) { s.Binds[0].Target = "/dev/sda" },
		"target is proc":   func(s *Spec) { s.Binds[0].Target = "/proc" },
	} {
		s := spec()
		mod(&s)
		if _, err := Plan(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOptionalTun(t *testing.T) {
	steps, _ := Plan(spec())
	for i, s := range steps {
		if s.Source == "/dev/net/tun" && s.Kind == Mount {
			if i < 1 || steps[i-1].Kind != Optional {
				t.Fatal("tun bind must be optional (absent under Sysbox)")
			}
		}
	}
}

func TestPlanSandboxOptions(t *testing.T) {
	s := spec()
	s.TmpMB, s.TmpNoexec, s.ShmMB, s.RunMB, s.ReadOnly = 1024, true, 128, 64, []string{"/etc/ssl"}
	steps, err := Plan(s)
	if err != nil {
		t.Fatal(err)
	}
	r := "/var/lib/gha/r1/merged"
	var tmp, shm, run Step
	ro := false
	for i, st := range steps {
		switch {
		case st.Kind == Mount && st.Target == r+"/tmp":
			tmp = st
		case st.Kind == Mount && st.Target == r+"/dev/shm":
			shm = st
		case st.Kind == Mount && st.Target == r+"/run":
			run = st
		case st.Kind == Remount && st.Target == r+"/etc/ssl":
			ro = steps[i-1].Kind == Optional // missing path in the image: skipped, not fatal
		}
	}
	if tmp.Data != "mode=1777,size=1024m" || tmp.Flags&FlagNoexec == 0 || shm.Data != "mode=1777,size=128m" || run.Data != "mode=755,size=64m" || !ro {
		t.Fatalf("tmp %+v shm %+v run %+v ro %v", tmp, shm, run, ro)
	}
	if last := steps[len(steps)-1]; last.Kind != Pivot {
		t.Fatal("pivot must stay last")
	}
	s.ReadOnly = []string{"etc"}
	if _, err := Plan(s); err == nil {
		t.Fatal("relative read-only path accepted")
	}
}
