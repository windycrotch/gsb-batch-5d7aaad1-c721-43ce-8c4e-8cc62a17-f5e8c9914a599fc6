package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

// checkVolumeDirs: every configured volume's host dir must exist; warn
// about weaker isolation (no nosuid/nodev off Linux, unsafe volumes).
func checkVolumeDirs(p config.Profile) error {
	if err := checkClonePools(p); err != nil {
		return err
	}
	for _, name := range config.PredefinedVolumes {
		v := p.Volumes.Get(name)
		if v.HostPath == "" {
			continue
		}
		if st, err := os.Stat(v.HostPath); err != nil || !st.IsDir() {
			return fmt.Errorf("volumes.%s.hostPath %s must be an existing directory (owned by %d:%d)", name, v.HostPath, runtime.RunnerUID, runtime.RunnerGID)
		}
	}
	if caps := config.HostCapabilities(); !caps.StagedMounts && p.Volumes.Shared().HostPath != "" {
		slog.Warn("volumes.shared is mounted WITHOUT nosuid,nodev on this OS (Linux-only hardening)", "os", caps.OS, "profile", p.ID)
	}
	for _, x := range p.Volumes.Extra() {
		if _, err := os.Stat(x.HostPath); err != nil {
			return fmt.Errorf("volumes.%s.hostPath: %w", x.Name, err)
		}
		if x.Unsafe {
			slog.Warn("UNSAFE volume: runners get host access through it", "profile", p.ID, "volume", x.Name,
				"hostPath", x.HostPath, "mountPath", x.MountPath, "mode", x.Mode)
		}
	}
	return nil
}
