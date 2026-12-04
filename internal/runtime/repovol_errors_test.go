package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// errMounter fails the configured operations (testutil.FakeMounter can't be
// used here: testutil imports this package).
type errMounter struct{ shared, attach, detach error }

func (m errMounter) EnsureShared(string) error                            { return m.shared }
func (m errMounter) AttachIDMapped(string, string, int, bool, bool) error { return m.attach }
func (m errMounter) Detach(string) error                                  { return m.detach }

func TestPrepareSlotErrors(t *testing.T) {
	v := &JobVolume{Kind: "repo", Base: t.TempDir(), M: errMounter{shared: errors.New("EPERM")}}
	if _, err := v.PrepareSlot("r1"); err == nil || !strings.Contains(err.Error(), "shared mount") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(SlotDir(v.Base, "r1")); !os.IsNotExist(err) {
		t.Fatal("slot created although the root could not be made shared")
	}

	blocker := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(blocker, nil, 0o600)
	v = &JobVolume{Base: blocker, M: errMounter{}}
	if _, err := v.PrepareSlot("r1"); err == nil {
		t.Fatal("slot root under a file accepted")
	}

	v = &JobVolume{Base: t.TempDir(), M: errMounter{}}
	if err := os.MkdirAll(filepath.Join(v.Base, slotsDir), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SlotDir(v.Base, "r1"), nil, 0o600); err != nil { // slot path taken by a file
		t.Fatal(err)
	}
	if _, err := v.PrepareSlot("r1"); err != nil {
		// os.Mkdir returns ErrExist for the file, which PrepareSlot tolerates
		t.Fatalf("existing slot path: %v", err)
	}
}

func TestAttachErrors(t *testing.T) {
	v := &JobVolume{Base: t.TempDir(), M: errMounter{attach: errors.New("EPERM")}}
	if _, err := v.Attach("r1", []string{"o", "r"}, 1); err == nil || !strings.Contains(err.Error(), "attach "+filepath.Join(v.Base, "o", "r")) {
		t.Fatalf("err = %v", err)
	}
	blocker := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(blocker, nil, 0o600)
	v = &JobVolume{Base: blocker, M: errMounter{}}
	if _, err := v.Attach("r1", []string{"o", "r"}, 1); err == nil {
		t.Fatal("key dir under a file accepted")
	}
}

func TestReleaseErrors(t *testing.T) {
	v := &JobVolume{Base: t.TempDir(), M: errMounter{detach: errors.New("busy")}}
	if err := v.Release("r1"); err == nil || err.Error() != "busy" {
		t.Fatalf("err = %v", err)
	}
	v.M = errMounter{}
	slot := SlotDir(v.Base, "r1")
	if err := os.MkdirAll(filepath.Join(slot, "leftover"), 0o750); err != nil { // non-empty: not removable
		t.Fatal(err)
	}
	if err := v.Release("r1"); err == nil {
		t.Fatal("remove error swallowed")
	}
}

func TestSlots(t *testing.T) {
	v := &JobVolume{Base: t.TempDir(), M: errMounter{}}
	if s, err := v.Slots(); err != nil || s != nil {
		t.Fatalf("no slot tree: %v %v", s, err)
	}
	root := filepath.Join(v.Base, slotsDir)
	_ = os.MkdirAll(filepath.Join(root, "r1"), 0o750)
	_ = os.WriteFile(filepath.Join(root, "stray-file"), nil, 0o600)
	if s, err := v.Slots(); err != nil || !reflect.DeepEqual(s, []string{"r1"}) {
		t.Fatalf("%v %v", s, err)
	}
	v.Base = filepath.Join(root, "stray-file") // .slots below a file: ENOTDIR
	if _, err := v.Slots(); err == nil {
		t.Fatal("read error swallowed")
	}
}

func TestFakeStager(t *testing.T) {
	var f FakeStager
	p, err := f.Stage("gloss-cache", "/srv/cache", Flags{ReadOnly: true, NoExec: true})
	if err != nil || p != "/stage/gloss-cache" {
		t.Fatalf("%q %v", p, err)
	}
	if !reflect.DeepEqual(f.Calls, []string{"gloss-cache=/srv/cache"}) || f.Flags[p] != (Flags{ReadOnly: true, NoExec: true}) {
		t.Fatalf("%+v", f)
	}
}
