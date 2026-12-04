package host

import (
	"context"
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
	"strings"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// labelRuntimes: see docker.LabelRuntimes (not imported: tests fake it);
// images up to 0.23.0 carry only the 0.2x name.
var labelRuntimes, legacyLabelRuntimes = brand.Label("runtimes"), brand.LegacyLabel("runtimes")

// Preflight implements runtime.Backend: root, systemd, the image declares
// host, the image can be unpacked (done now, so the first job doesn't wait
// for it).
func (b *Backend) Preflight(ctx context.Context, p runtime.PreflightSpec) error {
	if _, local := b.root.(*Local); local && os.Geteuid() != 0 {
		return errors.New("runtime host: runner starts need root: run the daemon as root (with user: its root parent serves them)")
	}
	if err := b.sys.Check(); err != nil {
		return fmt.Errorf("runtime host: %w", err)
	}
	if b.userns.Enabled {
		if err := CheckSubuid(); err != nil {
			return err
		}
	}
	_, im, err := b.eng()
	if err != nil {
		return err
	}
	if e, ok := im.(interface {
		EnsureImage(context.Context, string, bool, runtime.ImageAuth) error
	}); ok {
		if err := e.EnsureImage(ctx, p.Image, p.Pull, p.Auth); err != nil {
			return err
		}
	}
	info, err := im.InspectImage(ctx, p.Image)
	if err != nil {
		return err
	}
	have := info.Labels[labelRuntimes]
	if have == "" {
		have = info.Labels[legacyLabelRuntimes]
	}
	if !supports(have, Name) {
		return fmt.Errorf("runner image %s supports runtimes %q (label %s), not %q", p.Image, have, labelRuntimes, Name)
	}
	_, _, err = b.rootfs(ctx, im, p.Image)
	return err
}

func supports(list, name string) bool {
	for _, r := range strings.Split(list, ",") {
		if strings.TrimSpace(r) == name {
			return true
		}
	}
	return false
}
