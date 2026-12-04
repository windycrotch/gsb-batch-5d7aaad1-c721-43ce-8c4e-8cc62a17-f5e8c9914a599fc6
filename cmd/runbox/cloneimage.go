package main

// Daemon-managed image for a cloned volume (rfc GHA-032, QUESTIONS Q9):
// with volumes.<name>.source.clone.image.size, the root phase creates a
// sparse image file, formats it with the backend's file system (btrfs) and
// loop-mounts it at uri (direct I/O, discard=async), for hosts without a
// spare disk. A raised image.size grows it on config reload, in the
// running daemon (growCloneImages); shrinking is refused (internal/diskimg).

import (
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/bigbadbyte/runbox/internal/clonevol"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
	"github.com/bigbadbyte/runbox/internal/privdrop"
)

// cloneImages: the managed images of all profiles' cloned volumes (each
// uri once).
func cloneImages(res *config.Resolved) ([]diskimg.Image, error) {
	var out []diskimg.Image
	seen := map[string]bool{}
	for _, p := range res.Profiles {
		for _, x := range p.Config.Volumes.Clones() {
			cs := x.Source.Clone
			if !cs.Managed() || seen[cs.URI] {
				continue
			}
			seen[cs.URI] = true
			im, err := cloneImage(x.Name, cs)
			if err != nil {
				return nil, err
			}
			out = append(out, im)
		}
	}
	return out, nil
}

// cloneImage: one volume's managed image.
func cloneImage(vol string, cs *config.CloneSource) (diskimg.Image, error) {
	size, err := config.ParseSize(cs.Image.Size)
	if err != nil {
		return diskimg.Image{}, err
	}
	info, ok := clonevol.Lookup(cs.Backend)
	if !ok || info.ImageFS == "" { // config validation refuses this first
		return diskimg.Image{}, fmt.Errorf("volumes.%s.source.clone.image: backend %q has no managed image", vol, cs.Backend)
	}
	return diskimg.Image{File: cs.ImageFile(), Mount: cs.URI, SizeMB: (size + 1<<20 - 1) >> 20,
		Preallocate: cs.Image.Preallocate, NoExec: true, FS: info.ImageFS}, nil
}

// ensureImage, growImage and directIO are diskimg's (variables for tests).
var (
	ensureImage = func(im diskimg.Image) (string, error) { return diskimg.Ensure(diskimg.System, im) }
	growImage   = func(im diskimg.Image) (string, error) { return diskimg.Grow(diskimg.System, im) }
	directIO    = diskimg.DirectIO
)

// setupCloneImages (root phase): create/grow and mount every managed
// image. A uri that already holds data on the host file system (not a
// mount yet) is refused rather than hidden under the new mount.
func setupCloneImages(res *config.Resolved, log *slog.Logger) error {
	ims, err := cloneImages(res)
	if err != nil {
		return err
	}
	for _, im := range ims {
		if !isMountpoint(im.Mount) {
			if ents, _ := os.ReadDir(im.Mount); len(ents) > 0 {
				return fmt.Errorf("cloned volume uri %s is not empty and not a mount: refusing to mount the image over it (move its contents away or use another uri)", im.Mount)
			}
		}
		action, err := ensureImage(im)
		if err != nil {
			return fmt.Errorf("cloned volume image %s: %w", im.File, err)
		}
		if !isMountpoint(im.Mount) {
			return errors.New(im.File + " is not mounted at " + im.Mount + " after setup (runbox.service must not use mount-namespace sandboxing)")
		}
		if err := chownImage(res, im.File); err != nil { // the dropped daemon grows it on reload
			return fmt.Errorf("cloned volume image %s: %w", im.File, err)
		}
		dio, derr := directIO(im.Mount)
		log.Info("cloned volume: "+im.FS+" image "+action, "image", im.File, "uri", im.Mount, "sizeMB", im.SizeMB, "directIO", dio)
		if !dio {
			log.Warn("cloned volume image without direct I/O (writes are cached twice, slower); the kernel refused it for this backing file system", "uri", im.Mount, "err", derr)
		}
	}
	return nil
}

// chownImage gives the image file to user: (0600), so the dropped daemon
// can extend it when image.size is raised (growCloneImages). No user: =
// the daemon stays root.
func chownImage(res *config.Resolved, file string) error {
	if res.User == "" {
		return nil
	}
	uid, gid, _, err := privdrop.Target(res.User)
	if err != nil {
		return err
	}
	if err := os.Chmod(file, 0o600); err != nil {
		return err
	}
	return os.Chown(file, int(uid), int(gid))
}

// growCloneImages (config reload, rfc GHA-029 class live): a raised
// image.size grows the mounted image online, in the running (dropped)
// daemon: it keeps CAP_SYS_ADMIN for a cloned volume (loop capacity,
// btrfs resize), and setupCloneImages gave it the image file. Shrinking is refused and logged; the image keeps
// its size. Images that are new or moved need the root phase (restart).
func growCloneImages(res *config.Resolved, log *slog.Logger) {
	ims, err := cloneImages(res)
	if err != nil {
		log.Error("cloned volume image: grow", "err", err)
		return
	}
	for _, im := range ims {
		action, err := growImage(im)
		switch {
		case err != nil:
			log.Error("cloned volume image: not grown; it keeps its size", "image", im.File, "sizeMB", im.SizeMB, "err", err)
		case action == "grown":
			log.Info("cloned volume image grown online", "image", im.File, "uri", im.Mount, "sizeMB", im.SizeMB)
		}
	}
}
