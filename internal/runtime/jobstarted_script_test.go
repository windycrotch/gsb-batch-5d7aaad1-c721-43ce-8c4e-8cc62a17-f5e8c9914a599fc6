package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runJobStarted runs the runner image's job-started hook against a fake
// mountinfo (GHA_MOUNTINFO_TEST); attachAfter > 0 adds the volume's second
// mount entry after that delay (the daemon attaching it), < 0 never.
func runJobStarted(t *testing.T, mounts string, attachAfter time.Duration, wait string) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	mi := filepath.Join(t.TempDir(), "mountinfo")
	placeholder := "36 25 0:31 /slot /mnt/repo rw,relatime - ext4 /dev/sda1 rw\n"
	if err := os.WriteFile(mi, []byte(placeholder), 0o644); err != nil {
		t.Fatal(err)
	}
	if attachAfter >= 0 {
		go func() {
			time.Sleep(attachAfter)
			f, err := os.OpenFile(mi, os.O_APPEND|os.O_WRONLY, 0)
			if err == nil {
				_, _ = f.WriteString("37 36 0:31 /repo /mnt/repo rw,relatime - ext4 /dev/sda1 rw\n")
				f.Close()
			}
		}()
	}
	cmd := exec.Command("bash", "../../image/job-started.sh")
	cmd.Env = append(os.Environ(), "GHA_MOUNTINFO_TEST="+mi, "GHA_SCALESET_JOB_MOUNTS="+mounts, "RUNNER_VOLUME_WAIT_SECONDS="+wait)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, string(out)
}

// Regression (0.20.0/0.21.0, found 2026-11-20 on ci-host-1): `((i++))` is
// false when i is 0, so under `set -e` the hook exited 1 on its first wait,
// failing every job whose volume wasn't attached at the very first check.
func TestJobStartedHookWaitsForVolume(t *testing.T) {
	code, out := runJobStarted(t, "/mnt/repo", 300*time.Millisecond, "5")
	if code != 0 || !strings.Contains(out, "job volumes ready: /mnt/repo") {
		t.Fatalf("hook exit %d:\n%s", code, out)
	}
}

func TestJobStartedHookAlreadyAttached(t *testing.T) {
	if code, out := runJobStarted(t, "/mnt/repo", 0, "5"); code != 0 {
		t.Fatalf("hook exit %d:\n%s", code, out)
	}
}

func TestJobStartedHookNoVolumes(t *testing.T) {
	if code, out := runJobStarted(t, "", -1, "5"); code != 0 {
		t.Fatalf("no job volumes: exit %d:\n%s", code, out)
	}
}

// A volume that never shows up still fails the job, with the message.
func TestJobStartedHookTimesOut(t *testing.T) {
	start := time.Now()
	code, out := runJobStarted(t, "/mnt/repo", -1, "1")
	if code != 1 || !strings.Contains(out, "job volume(s) not attached within 1s: /mnt/repo") {
		t.Fatalf("timeout: exit %d:\n%s", code, out)
	}
	if d := time.Since(start); d < time.Second {
		t.Fatalf("gave up after %v, before the timeout", d)
	}
}

// runClaim runs the hook with an identity script printing out (rfc GHA-038)
// and returns the phases file it wrote.
func runClaim(t *testing.T, script string) string {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	phases := filepath.Join(dir, "gha-phases")
	ident := filepath.Join(dir, "job-identity")
	if script != "" {
		if err := os.WriteFile(ident, []byte("#!/bin/bash\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "../../image/job-started.sh")
	cmd.Env = append(os.Environ(), "GHA_PHASES_TEST="+phases, "GHA_IDENTITY_TEST="+ident, "GHA_SCALESET_JOB_MOUNTS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hook: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(phases)
	return string(b)
}

// The hook reports the job's identity from the agent's script as one mark
// line, before it starts waiting (the daemon attaches the repo volume on it).
func TestJobStartedHookClaim(t *testing.T) {
	got := runClaim(t, `echo "unusnullus/arx-messnenger 44907476304"`)
	var claim string
	for _, l := range strings.Split(got, "\n") {
		if strings.HasPrefix(l, "job_claim ") {
			claim = l
		}
	}
	f := strings.Fields(claim)
	if len(f) != 4 || f[2] != "unusnullus/arx-messnenger" || f[3] != "44907476304" {
		t.Fatalf("claim line %q in:\n%s", claim, got)
	}
	if !strings.Contains(got, "job_hook ") {
		t.Fatalf("job_hook mark kept:\n%s", got)
	}
}

// No script, a failing one, or output that is not "owner/repo runid": no
// claim line, and the hook still succeeds (the daemon waits for the CI's
// own start message, as before).
func TestJobStartedHookNoClaim(t *testing.T) {
	for name, script := range map[string]string{
		"no script":     "",
		"fails":         "exit 3",
		"empty":         "true",
		"no run id":     `echo "org/repo"`,
		"bad repo":      `echo "org repo 12"`,
		"bad run id":    `echo "org/repo 12x"`,
		"extra fields":  `echo "org/repo 12 more"`,
		"path escape":   `echo "../etc 12"`,
		"spaces inside": `echo "org/re po 12"`,
	} {
		if got := runClaim(t, script); strings.Contains(got, "job_claim") {
			t.Errorf("%s: unexpected claim:\n%s", name, got)
		}
	}
}

// The hook's timing marker (/run/gha-phases) may be missing or not
// writable (the hook run on its own, an image without the entrypoint's
// setup): the hook must still work and print nothing about it (found
// 2026-11-21: "line 11: /run/gha-phases: Permission denied" in job logs).
func TestJobStartedHookMarkerNotWritable(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	phases := filepath.Join(dir, "gha-phases")
	if err := os.WriteFile(phases, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if f, err := os.OpenFile(phases, os.O_APPEND|os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Skip("running as root: can't make the marker unwritable")
	}
	cmd := exec.Command("bash", "../../image/job-started.sh")
	cmd.Env = append(os.Environ(), "GHA_PHASES_TEST="+phases, "GHA_SCALESET_JOB_MOUNTS=")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "Permission denied") || len(out) != 0 {
		t.Fatalf("exit %v, output %q", err, out)
	}
}

// A 1.x daemon sends RUNBOX_JOB_MOUNTS (a 0.2x daemon the old name, which
// runJobStarted uses): the hook waits for those mounts (rfc RBX-001).
func TestJobStartedHookReadsRunboxJobMounts(t *testing.T) {
	mi := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(mi, []byte("36 1 0:30 / / rw - ext4 /dev/sda1 rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "../../image/job-started.sh")
	cmd.Env = append(os.Environ(), "GHA_MOUNTINFO_TEST="+mi, "RUNBOX_JOB_MOUNTS=/mnt/repo", "GHA_SCALESET_JOB_MOUNTS=",
		"RUNNER_VOLUME_WAIT_SECONDS=1", "GHA_PHASES_TEST="+filepath.Join(t.TempDir(), "phases"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "/mnt/repo") || !strings.Contains(string(out), "title=runbox::") {
		t.Fatalf("hook must wait for RUNBOX_JOB_MOUNTS and fail when missing: %v\n%s", err, out)
	}
}
