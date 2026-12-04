package privhelper

import (
	"strings"
	"testing"
)

var pol = Policy{Dir: "/var/lib/runbox-host-runners", Slices: map[string]bool{"": true, "runbox-runners-p.slice": true}}

const img = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestValidate(t *testing.T) {
	ok := []Request{
		{Op: OpUnpackImage, ImageID: img},
		{Op: OpPrepareRoot, Runner: "gha-p-1a2b", ImageID: img, ResolvConf: "nameserver 10.0.0.1\n"},
		{Op: OpCleanupRoot, Runner: "gha-p-1a2b"},
		{Op: OpStartUnit, Runner: "gha-p-1a2b", Unit: "runbox-host-runner-0123456789ab", Slice: "runbox-runners-p.slice", NetPid: 4242, MemoryMB: 1024},
		{Op: OpStartUnit, Runner: "r", Unit: "runbox-host-runner-0123456789ab", NetPid: 2},
		{Op: OpStopUnit, Unit: "runbox-host-runner-0123456789ab"},
		{Op: OpUnitActive, Unit: "runbox-host-runner-0123456789ab"},
		{Op: OpReadFile, Runner: "gha-p-1a2b", Path: "/run/gha-phases"},
	}
	for _, r := range ok {
		if err := pol.Validate(r); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := map[string]Request{
		"unknown op":       {Op: "host.exec"},
		"path as runner":   {Op: OpCleanupRoot, Runner: "../../etc"},
		"slash in runner":  {Op: OpCleanupRoot, Runner: "a/b"},
		"uppercase runner": {Op: OpCleanupRoot, Runner: "A"},
		"long runner":      {Op: OpCleanupRoot, Runner: strings.Repeat("a", 64)},
		"bad image":        {Op: OpUnpackImage, ImageID: "../x"},
		"short image":      {Op: OpPrepareRoot, Runner: "r", ImageID: "abc"},
		"any unit":         {Op: OpStopUnit, Unit: "sshd"},
		"unit with suffix": {Op: OpStopUnit, Unit: "runbox-host-runner-0123456789ab.service"},
		"foreign slice":    {Op: OpStartUnit, Runner: "r", Unit: "runbox-host-runner-0123456789ab", Slice: "system.slice", NetPid: 5},
		"pid 1":            {Op: OpStartUnit, Runner: "r", Unit: "runbox-host-runner-0123456789ab", NetPid: 1},
		"negative limit":   {Op: OpStartUnit, Runner: "r", Unit: "runbox-host-runner-0123456789ab", NetPid: 5, MemoryMB: -1},
		"relative read":    {Op: OpReadFile, Runner: "r", Path: "etc/shadow"},
		"unclean read":     {Op: OpReadFile, Runner: "r", Path: "/a/../../etc/shadow"},
		"huge resolv.conf": {Op: OpPrepareRoot, Runner: "r", ImageID: img, ResolvConf: strings.Repeat("x", 5000)},
	}
	for name, r := range bad {
		if err := pol.Validate(r); err == nil {
			t.Errorf("%s accepted: %+v", name, r)
		}
	}
	if pol.RunnerDir("r") != "/var/lib/runbox-host-runners/runners/r" || pol.RootfsDir(img) != "/var/lib/runbox-host-runners/rootfs/"+img {
		t.Fatal("dirs")
	}
}

func TestDecodeStrict(t *testing.T) {
	if _, err := Decode([]byte(`{"op":"host.stopUnit","unit":"x","argv":["sh"]}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	r, err := Decode([]byte(`{"op":"host.stopUnit","unit":"runbox-host-runner-0123456789ab"}`))
	if err != nil || r.Op != OpStopUnit {
		t.Fatal(r, err)
	}
	if _, err := Decode([]byte(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

// FuzzValidate: whatever a compromised daemon sends, an accepted request
// never names a path outside the policy's directories.
func FuzzValidate(f *testing.F) {
	f.Add([]byte(`{"op":"host.cleanupRoot","runner":"gha-p-1"}`))
	f.Add([]byte(`{"op":"host.readFile","runner":"r","path":"/run/x"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := Decode(b)
		if err != nil || pol.Validate(r) != nil {
			return
		}
		if strings.ContainsAny(r.Runner, "/.") || strings.Contains(r.ImageID, "/") || strings.Contains(r.Unit, "/") {
			t.Fatalf("accepted a path-like field: %+v", r)
		}
		if r.Op == OpReadFile && strings.Contains(r.Path, "..") {
			t.Fatalf("accepted a path escaping the runner: %q", r.Path)
		}
	})
}

func TestValidateSticky(t *testing.T) {
	if err := pol.Validate(Request{Op: OpStickyReset, Sticky: "p_ci"}); err != nil {
		t.Fatal(err)
	}
	if err := pol.Validate(Request{Op: OpPrepareRoot, Runner: "r", ImageID: img, Sticky: "p_ci"}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"", "../x", "a/b", "A"} {
		if pol.Validate(Request{Op: OpStickyReset, Sticky: k}) == nil {
			t.Errorf("reset key %q accepted", k)
		}
	}
	if pol.Validate(Request{Op: OpPrepareRoot, Runner: "r", ImageID: img, Sticky: "../x"}) == nil {
		t.Error("prepare with bad sticky key accepted")
	}
	if pol.Validate(Request{Op: OpMakeDirs, Runner: "r"}) != nil {
		t.Error("makeDirs")
	}
}
