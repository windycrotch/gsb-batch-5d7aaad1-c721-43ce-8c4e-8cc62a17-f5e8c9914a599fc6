package main

import (
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

func TestStartMountsApplyModes(t *testing.T) {
	vols := config.VolumesConfig{
		"shared": {HostPath: "/srv/s", MountPath: "/mnt/shared", Mode: "rwx"},
		"tools":  {HostPath: "/opt/t", MountPath: "/opt/tools", Mode: "rx"},
		"ro":     {HostPath: "/opt/r", MountPath: "/mnt/r", Mode: "r"},
		"sock":   {HostPath: "/var/run/docker.sock", MountPath: "/var/run/docker.sock", Mode: "rw", Unsafe: true},
		"rawrw":  {HostPath: "/opt/w", MountPath: "/mnt/w", Mode: "rwx"},
		"off":    {HostPath: "", MountPath: "/mnt/off", Mode: "rx"},
	}
	st := &runtime.FakeStager{}
	ms, err := startMounts(config.Profile{ID: "default", Config: &config.Config{Volumes: vols}}, st)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]runtime.VolumeMount{}
	for _, m := range ms {
		by[m.Target] = m
	}
	if len(ms) != 5 {
		t.Fatalf("want 5 mounts (disabled skipped), got %+v", ms)
	}
	// shared: managed -> nosuid,nodev via staging, rw, env exported
	if m := by["/mnt/shared"]; m.ReadOnly || m.Env != "RUNNER_SHARED_DIR" || st.Flags[m.Source] != (runtime.Flags{NoSuid: true, NoDev: true}) {
		t.Errorf("shared: %+v flags=%+v", m, st.Flags[m.Source])
	}
	// rx: read-only via Docker's own bind option, no staging mount needed
	if m := by["/opt/tools"]; !m.ReadOnly || m.Source != "/opt/t" {
		t.Errorf("rx extra should bind host path read-only directly: %+v", m)
	}
	if m := by["/mnt/r"]; !m.ReadOnly || st.Flags[m.Source] != (runtime.Flags{ReadOnly: true, NoExec: true}) {
		t.Errorf("r extra: %+v flags=%+v", m, st.Flags[m.Source])
	}
	// rw socket: noexec only (exec bits irrelevant), writable so clients can connect
	if m := by["/var/run/docker.sock"]; m.ReadOnly || st.Flags[m.Source] != (runtime.Flags{NoExec: true}) {
		t.Errorf("socket: %+v flags=%+v", m, st.Flags[m.Source])
	}
	// rwx extra: no flags -> host path bound directly, no staging
	if m := by["/mnt/w"]; m.Source != "/opt/w" || m.ReadOnly {
		t.Errorf("rwx extra should bind host path directly: %+v", m)
	}
}

func TestJobVolumesCarryMode(t *testing.T) {
	c := &config.Config{Volumes: config.VolumesConfig{
		"repo":     {HostPath: "/srv/r", MountPath: "/mnt/repo", Mode: "rx"},
		"workflow": {HostPath: "/srv/w", MountPath: "/mnt/workflow", Mode: "rwx"},
	}}
	vs := jobVolumes(c)
	if len(vs) != 2 || !vs[0].ReadOnly || vs[0].NoExec || vs[1].ReadOnly || vs[1].NoExec {
		t.Fatalf("job volume modes: %+v %+v", vs[0], vs[1])
	}
}
