package clonevol

import (
	"errors"
	"strings"
	"testing"
)

// recExec records commands and answers from a table (prefix -> output).
type recExec struct {
	calls []string
	out   map[string]string
	fail  map[string]bool
}

func (r *recExec) run(name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, c)
	for p, f := range r.fail {
		if f && strings.HasPrefix(c, p) {
			return "", errors.New(c + ": failed")
		}
	}
	for p, o := range r.out {
		if strings.HasPrefix(c, p) {
			return o, nil
		}
	}
	return "", nil
}

const showOut = `base
	Name: 			c1
	UUID: 			x
	Subvolume ID: 		263
	Generation: 		9
`

const qgroupOut = `Qgroupid    Referenced    Exclusive
--------    ----------    ---------
0/5              16384        16384
0/263       4508876800      172032
`

func TestBtrfsSnapshotCommands(t *testing.T) {
	r := &recExec{}
	b := Btrfs{X: r.run}
	_ = b.Snapshot("", "/p/clones/r1", false)
	_ = b.Snapshot("/p/active", "/p/clones/r2", false)
	_ = b.Snapshot("/p/stage/r1", "/p/latest.new", true)
	_ = b.Snapshot("", "/p/empty", true)
	want := []string{
		"btrfs subvolume create /p/clones/r1",
		"btrfs subvolume snapshot /p/active /p/clones/r2",
		"btrfs subvolume snapshot -r /p/stage/r1 /p/latest.new",
		"btrfs subvolume create /p/empty",
		"btrfs property set /p/empty ro true",
	}
	if strings.Join(r.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(r.calls, "\n"))
	}
}

func TestBtrfsSizesAndLimit(t *testing.T) {
	r := &recExec{out: map[string]string{"btrfs subvolume show": showOut, "btrfs qgroup show": qgroupOut,
		"btrfs filesystem du": "     Total   Exclusive  Set shared  Filename\n4317704192  4317704192           0  /p/clones/c1\n"}}
	b := Btrfs{X: r.run}
	tot, err1 := b.Total("/p/clones/c1")
	exc, err2 := b.Exclusive("/p/clones/c1")
	if err1 != nil || err2 != nil || tot != 4317704192 || exc != 172032 {
		t.Fatalf("sizes %d %d %v %v", tot, exc, err1, err2)
	}
	r.calls = nil
	_ = b.Limit("/p/clones/c1", 1<<30)
	_ = b.Limit("/p/clones/c1", 0)
	if !strings.Contains(strings.Join(r.calls, "\n"), "btrfs qgroup limit -e 1073741824 0/263 /p/clones/c1") ||
		!strings.Contains(strings.Join(r.calls, "\n"), "btrfs qgroup limit -e none 0/263 /p/clones/c1") {
		t.Fatalf("limit calls:\n%s", strings.Join(r.calls, "\n"))
	}
}

func TestBtrfsErrors(t *testing.T) {
	b := Btrfs{X: (&recExec{out: map[string]string{"btrfs subvolume show": "nothing useful\n"}}).run}
	if _, err := b.Exclusive("/p/x"); err == nil || !strings.Contains(err.Error(), "no subvolume ID") {
		t.Fatalf("missing id: %v", err)
	}
	b = Btrfs{X: (&recExec{out: map[string]string{"btrfs subvolume show": showOut, "btrfs qgroup show": "0/5 1 1\n"}}).run}
	if _, err := b.Exclusive("/p/x"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing qgroup: %v", err)
	}
	b = Btrfs{X: (&recExec{out: map[string]string{"btrfs filesystem du": "\n"}}).run}
	if _, err := b.Total("/p/x"); err == nil {
		t.Fatal("empty du output")
	}
	b = Btrfs{X: (&recExec{out: map[string]string{"btrfs filesystem du": "Total\nlots of bytes\n"}}).run}
	if _, err := b.Total("/p/x"); err == nil {
		t.Fatal("non-numeric du output")
	}
	b = Btrfs{X: (&recExec{out: map[string]string{"btrfs subvolume show": showOut, "btrfs qgroup show": "0/263 x y\n"}}).run}
	if _, err := b.Exclusive("/p/x"); err == nil || !strings.Contains(err.Error(), "unparsable") {
		t.Fatalf("garbage: %v", err)
	}
	b = Btrfs{X: (&recExec{fail: map[string]bool{"btrfs subvolume show": true}}).run}
	if err := b.Limit("/p/x", 1); err == nil {
		t.Fatal("limit needs the qgroup")
	}
	missing := Btrfs{X: func(string, ...string) (string, error) {
		return "", errors.New("ERROR: Could not statfs: No such file or directory")
	}}
	if err := missing.Delete("/p/gone"); err != nil {
		t.Fatalf("deleting an absent subvolume is fine: %v", err)
	}
	other := Btrfs{X: func(string, ...string) (string, error) { return "", errors.New("busy") }}
	if err := other.Delete("/p/x"); err == nil {
		t.Fatal("other delete errors surface")
	}
}

// Check: a non-btrfs directory is refused with the recipe; quotas are
// enabled when missing (simple quotas first).
func TestBtrfsCheck(t *testing.T) {
	r := &recExec{}
	if err := (Btrfs{X: r.run}).Check(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not on a btrfs filesystem") {
		t.Fatalf("tmpfs/ext4 dir must be refused: %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatal("no btrfs commands on a non-btrfs dir")
	}
	if _, err := (Btrfs{}).Free(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if (Btrfs{}).Name() != "btrfs" {
		t.Fatal("name")
	}
	if _, err := System("true"); err != nil {
		t.Fatal(err)
	}
	if _, err := System("false"); err == nil {
		t.Fatal("System reports failures")
	}
}
