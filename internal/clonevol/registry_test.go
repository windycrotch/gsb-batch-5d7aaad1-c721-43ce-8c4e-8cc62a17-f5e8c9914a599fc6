package clonevol

import (
	"strings"
	"testing"
)

func TestRegistry(t *testing.T) {
	if got := strings.Join(Names(), ","); got != "btrfs,zfs" {
		t.Fatalf("names: %s", got)
	}
	for _, n := range Names() {
		b, err := New(n, func(string, ...string) (string, error) { return "", nil })
		if err != nil || b.Name() != n {
			t.Fatalf("%s: %v %v", n, b, err)
		}
		if i, ok := Lookup(n); !ok || i.Summary == "" {
			t.Fatalf("%s: info %+v", n, i)
		}
	}
	if i, _ := Lookup("btrfs"); i.ImageFS != "btrfs" {
		t.Fatal("btrfs can live on a managed image")
	}
	if i, _ := Lookup("zfs"); i.ImageFS != "" {
		t.Fatal("zfs has no managed image")
	}
	if _, err := New("ceph", nil); err == nil || !strings.Contains(err.Error(), "have: btrfs, zfs") {
		t.Fatalf("unknown: %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate registration must panic")
		}
	}()
	Register(Info{Name: "btrfs"}, nil)
}
