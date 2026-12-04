package docker

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/errdefs"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Sticky runners (rfc GHA-026): a runner with RunnerSpec.Sticky = key
// starts from the image runbox-sticky/<key> (the previous runner's root
// filesystem incl. the work dir, committed when it was removed) if it was
// built on the same runner image, and keeps its own Docker data in the
// named volume runbox-sticky-<key>-docker (Docker data can't be committed:
// nested overlay). Removal commits the container first and keeps the
// volume. Reset: StickyReset.
//
// Not a volume for the work dir: under Sysbox a volume at
// /home/runner/_work makes `docker cp` from the container fail ("mkdir
// .../home/runner/_work: directory not empty", live 2026-11-12), which
// the daemon uses to read the runner's prep phases.

// stickyKey: Docker-safe image/volume name part.
var stickyKey = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,99}$`)

// StickyName maps a key (e.g. an owner "p/ci") to the name part used for
// the image and volumes.
func StickyName(key string) string {
	return strings.ToLower(strings.NewReplacer("/", "_", ":", "_").Replace(key))
}

func stickyImage(key string) string        { return "runbox-sticky/" + StickyName(key) + ":latest" }
func stickyVolume(key, what string) string { return "runbox-sticky-" + StickyName(key) + "-" + what }

// stickyStart: the image to start s from (the kept one when it fits) and
// the mounts that persist.
func (d *Docker) stickyStart(ctx context.Context, s *runtime.RunnerSpec) error {
	if s.Sticky == "" {
		return nil
	}
	if !stickyKey.MatchString(StickyName(s.Sticky)) {
		return fmt.Errorf("sticky key %q: not usable as a Docker name", s.Sticky)
	}
	base, err := d.c.ImageInspect(ctx, s.Image)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", s.Image, err)
	}
	kept, err := d.c.ImageInspect(ctx, stickyImage(s.Sticky))
	switch {
	case err == nil && kept.Config != nil && label(kept.Config.Labels, LabelStickyBase) == base.ID:
		s.Image = stickyImage(s.Sticky)
	case err == nil: // built on another runner image: start over
		if err := d.StickyReset(ctx, s.Sticky); err != nil {
			return err
		}
	case !errdefs.IsNotFound(err):
		return err
	}
	return nil
}

// stickyMounts: Docker data in a named volume (kept on removal).
func stickyMounts(s runtime.RunnerSpec) []mount.Mount {
	if s.Sticky == "" || s.DiskDocker != "" {
		return nil
	}
	return []mount.Mount{{Type: mount.TypeVolume, Source: stickyVolume(s.Sticky, "docker"), Target: "/var/lib/docker"}}
}

// stickyKeep commits a sticky runner's root filesystem before removal. The
// runner's own registration (.runner, .credentials*) is not kept: the next
// runner gets a fresh single-use one.
func (d *Docker) stickyKeep(ctx context.Context, id string, insp container.InspectResponse) error {
	key := label(insp.Config.Labels, LabelSticky)
	if key == "" {
		return nil
	}
	kept := map[string]string{}
	setLabel(kept, LabelStickyBase, label(insp.Config.Labels, LabelStickyBase))
	_, err := d.c.ContainerCommit(ctx, id, container.CommitOptions{
		Reference: stickyImage(key),
		Config:    &container.Config{Labels: kept},
		Pause:     true,
		Changes:   nil,
	})
	if err != nil {
		return fmt.Errorf("keep sticky state of %s: %w", short(id), err)
	}
	return nil
}

// StickyReset drops a key's kept state (image and volumes).
func (d *Docker) StickyReset(ctx context.Context, key string) error {
	if _, err := d.c.ImageRemove(ctx, stickyImage(key), image.RemoveOptions{Force: true, PruneChildren: true}); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("reset sticky %s: %w", key, err)
	}
	for _, w := range []string{"docker", "work"} {
		if err := d.c.VolumeRemove(ctx, stickyVolume(key, w), true); err != nil && !errdefs.IsNotFound(err) {
			return fmt.Errorf("reset sticky %s: %w", key, err)
		}
	}
	return nil
}
