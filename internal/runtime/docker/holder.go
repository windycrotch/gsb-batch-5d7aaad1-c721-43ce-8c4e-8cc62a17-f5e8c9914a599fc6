package docker

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Network holders (rfc GHA-017, runtime host): a host runner has no
// container, but it needs what Docker gives a runner container: an address
// on the runner network (Docker's IPAM, so it never collides), the
// network's firewall, the ownership labels (inventory, adoption, Remove's
// owner check) and the runner budget count. A holder is a tiny container
// that only sleeps; the host runner joins its network namespace.

// holderCmd keeps the holder alive; the runner image has coreutils.
var holderCmd = []string{"/bin/sleep", "infinity"}

// StartHolder creates and starts the network holder of host runner s,
// labelled like a runner container started by backend. dockerDir (the
// runner's own Docker data on the host) is bound read-only into it so the
// resource metrics find it like a container runner's (config.v2.json).
func (d *Docker) StartHolder(ctx context.Context, backend string, s runtime.RunnerSpec, dockerDir string) (string, error) {
	cfg := containerConfig(s)
	setLabel(cfg.Labels, LabelRuntime, backend)
	cfg.Entrypoint, cfg.Cmd, cfg.Env = holderCmd, nil, nil
	pids := int64(8)
	hc := &container.HostConfig{
		NetworkMode:    container.NetworkMode(s.Network),
		CapDrop:        []string{"ALL"},
		ReadonlyRootfs: true,
		SecurityOpt:    []string{"no-new-privileges"},
		DNS:            s.DNS,
		Resources:      container.Resources{Memory: 32 << 20, PidsLimit: &pids},
		RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyDisabled},
		LogConfig:      container.LogConfig{Type: "none"},
	}
	if dockerDir != "" {
		hc.Mounts = []mount.Mount{{Type: mount.TypeBind, Source: dockerDir, Target: "/var/lib/docker", ReadOnly: true}}
	}
	created, err := d.c.ContainerCreate(ctx, cfg, hc, nil, nil, s.Name)
	if err != nil {
		return "", fmt.Errorf("create holder %s: %w", s.Name, err)
	}
	if err := d.c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = d.Remove(context.WithoutCancel(ctx), created.ID, s.Owner)
		return "", fmt.Errorf("start holder %s: %w", s.Name, err)
	}
	return created.ID, nil
}

// RunnerName returns a managed container's runner name ("" if it isn't one).
func (d *Docker) RunnerName(ctx context.Context, id string) (string, error) {
	insp, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		return "", err
	}
	if insp.Config == nil || !managed(insp.Config.Labels) {
		return "", nil
	}
	return label(insp.Config.Labels, LabelRunner), nil
}

// ResolvConf returns the resolv.conf Docker wrote for container id (the
// host runner uses its holder's: same DNS as a runner container).
func (d *Docker) ResolvConf(ctx context.Context, id string) ([]byte, error) {
	insp, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	if insp.ContainerJSONBase == nil || insp.ResolvConfPath == "" {
		return nil, fmt.Errorf("container %s has no resolv.conf", short(id))
	}
	return os.ReadFile(insp.ResolvConfPath)
}

// ImageInfo is what the host runtime needs of a runner image.
type ImageInfo struct {
	ID         string   // image id (content address): the rootfs cache key
	Env        []string // the image's environment (PATH, ...)
	Entrypoint []string
	Labels     map[string]string
}

// InspectImage returns img's id, environment, entrypoint and labels.
func (d *Docker) InspectImage(ctx context.Context, img string) (ImageInfo, error) {
	insp, err := d.c.ImageInspect(ctx, img)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("inspect %s: %w", img, err)
	}
	info := ImageInfo{ID: insp.ID}
	if insp.Config != nil {
		info.Env, info.Entrypoint, info.Labels = insp.Config.Env, insp.Config.Entrypoint, insp.Config.Labels
	}
	return info, nil
}

// ExportImage streams img's flattened root filesystem (tar) to w, via a
// created (never started) container that is removed afterwards.
func (d *Docker) ExportImage(ctx context.Context, img string, w io.Writer) error {
	created, err := d.c.ContainerCreate(ctx, &container.Config{Image: img, Entrypoint: holderCmd}, &container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	if err != nil {
		return fmt.Errorf("create export container for %s: %w", img, err)
	}
	defer func() {
		_ = d.c.ContainerRemove(context.WithoutCancel(ctx), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()
	rc, err := d.c.ContainerExport(ctx, created.ID)
	if err != nil {
		return fmt.Errorf("export %s: %w", img, err)
	}
	defer rc.Close()
	if _, err := io.Copy(w, rc); err != nil {
		return fmt.Errorf("export %s: %w", img, err)
	}
	return nil
}
