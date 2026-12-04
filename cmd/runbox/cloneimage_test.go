package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
)

func managedProfile(id, uri, size string) config.Profile {
	p := supProfile(id, 1)
	v := cloneVolume(uri)
	v.Source.Clone.Backend = "btrfs"
	v.Source.Clone.Image = config.CloneImage{Size: size}
	p.Config.Volumes = config.VolumesConfig{"dockerdata": v}
	return p
}

func TestCloneImages(t *testing.T) {
	res := &config.Resolved{Profiles: []config.Profile{
		managedProfile("a", "/srv/gha/docker", "100GiB"),
		managedProfile("b", "/srv/gha/docker", "100GiB"), // shared uri: once
		supProfile("plain", 1),
	}}
	ims, err := cloneImages(res)
	if err != nil || len(ims) != 1 {
		t.Fatalf("%v %v", ims, err)
	}
	want := diskimg.Image{File: "/srv/gha/docker.img", Mount: "/srv/gha/docker", SizeMB: 100 << 10, NoExec: true, FS: "btrfs"}
	if ims[0] != want {
		t.Fatalf("%+v", ims[0])
	}
}

// setupCloneImages: mounts the image, reports direct I/O, refuses to hide
// existing data under a new mount, and fails when the mount isn't visible.
func TestSetupCloneImages(t *testing.T) {
	uri := filepath.Join(t.TempDir(), "docker")
	if err := os.MkdirAll(uri, 0o755); err != nil {
		t.Fatal(err)
	}
	res := &config.Resolved{Profiles: []config.Profile{managedProfile("a", uri, "10GiB")}}
	prevE, prevD, prevMI := ensureImage, directIO, mountinfoPath
	t.Cleanup(func() { ensureImage, directIO, mountinfoPath = prevE, prevD, prevMI })
	mi := filepath.Join(t.TempDir(), "mountinfo")
	mountinfoPath = mi
	_ = os.WriteFile(mi, nil, 0o644)
	var got []diskimg.Image
	ensureImage = func(im diskimg.Image) (string, error) {
		got = append(got, im)
		return "created", os.WriteFile(mi, []byte("40 1 0:50 / "+im.Mount+" rw - btrfs /dev/loop3 rw\n"), 0o644)
	}
	directIO = func(string) (bool, error) { return true, nil }
	if err := setupCloneImages(res, discard()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FS != "btrfs" || got[0].Mount != uri {
		t.Fatalf("%+v", got)
	}
	// not mounted afterwards (private mount namespace)
	_ = os.WriteFile(mi, nil, 0o644)
	ensureImage = func(diskimg.Image) (string, error) { return "kept", nil }
	if err := setupCloneImages(res, discard()); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("invisible mount: %v", err)
	}
	ensureImage = func(diskimg.Image) (string, error) { return "", errors.New("mkfs.btrfs: not found") }
	if err := setupCloneImages(res, discard()); err == nil || !strings.Contains(err.Error(), "mkfs.btrfs") {
		t.Fatalf("ensure error: %v", err)
	}
	// existing data in an unmounted uri is never hidden
	_ = os.WriteFile(filepath.Join(uri, "keep"), []byte("x"), 0o644)
	ensureImage = func(diskimg.Image) (string, error) { t.Fatal("must not mount over data"); return "", nil }
	if err := setupCloneImages(res, discard()); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("data under uri: %v", err)
	}
}

// A backend without a managed image fails loudly (config validation
// normally refuses it first).
func TestCloneImagesUnsupportedBackend(t *testing.T) {
	p := managedProfile("a", "/srv/c", "10GiB")
	p.Config.Volumes["dockerdata"].Source.Clone.Backend = "zfs"
	if _, err := cloneImages(&config.Resolved{Profiles: []config.Profile{p}}); err == nil {
		t.Fatal("zfs has no managed image")
	}
}

// image.size is applied live: its reload class, the root shape ignores it
// (no restart), the other image keys still need the root phase.
func TestImageSizeIsLive(t *testing.T) {
	if c := reloadClassOf("profiles.a.volumes.dockerdata.source.clone.image.size"); c != config.ReloadLive {
		t.Fatalf("image.size class %s", c)
	}
	if c := reloadClassOf("profiles.a.volumes.dockerdata.source.clone.image.file"); c != config.ReloadRestart {
		t.Fatalf("image.file class %s", c)
	}
	a := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "10GiB")}}
	b := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "20GiB")}}
	if k := rootShapeChanged(a, b); len(k) != 0 {
		t.Fatalf("size change needs no restart: %v", k)
	}
	c := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "10GiB")}}
	c.Profiles[0].Config.Volumes["dockerdata"].Source.Clone.Image.File = "/srv/other.img"
	if k := rootShapeChanged(a, c); len(k) == 0 {
		t.Fatal("a moved image needs the root phase")
	}
	plain := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "")}}
	if k := rootShapeChanged(plain, a); len(k) == 0 {
		t.Fatal("adding an image needs the root phase")
	}
	if !changedImageSize([]string{"profiles.a.volumes.dockerdata.source.clone.image.size"}) || changedImageSize([]string{"profiles.a.minRunners"}) {
		t.Fatal("changedImageSize")
	}
}

// growCloneImages: grows each managed image; errors are logged, not fatal.
func TestGrowCloneImages(t *testing.T) {
	prev := growImage
	t.Cleanup(func() { growImage = prev })
	var got []diskimg.Image
	growImage = func(im diskimg.Image) (string, error) { got = append(got, im); return "grown", nil }
	res := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "20GiB"), supProfile("plain", 1)}}
	growCloneImages(res, discard())
	if len(got) != 1 || got[0].SizeMB != 20<<10 || got[0].FS != "btrfs" {
		t.Fatalf("%+v", got)
	}
	growImage = func(diskimg.Image) (string, error) { return "", errors.New("shrinking is not supported") }
	growCloneImages(res, discard()) // logged
	bad := managedProfile("a", "/srv/c", "20GiB")
	bad.Config.Volumes["dockerdata"].Source.Clone.Backend = "zfs"
	growCloneImages(&config.Resolved{Profiles: []config.Profile{bad}}, discard()) // logged
}

func TestChownImageWithoutUser(t *testing.T) {
	if err := chownImage(&config.Resolved{}, "/nonexistent"); err != nil {
		t.Fatal("no user: nothing to do")
	}
	if err := chownImage(&config.Resolved{User: "no-such-user-gha"}, "/nonexistent"); err == nil {
		t.Fatal("unknown user")
	}
}

// With user: the root parent decides restarts (restartKeys): a size change
// goes to the child as a reload, not a restart.
func TestParentTreatsImageSizeAsReload(t *testing.T) {
	a := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "10GiB")}}
	b := &config.Resolved{Profiles: []config.Profile{managedProfile("a", "/srv/c", "20GiB")}}
	if k := restartKeys(a, b); len(k) != 0 {
		t.Fatalf("restart keys %v", k)
	}
}
