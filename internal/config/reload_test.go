package config

import (
	"strings"
	"testing"
)

func TestEveryOptionHasReloadClass(t *testing.T) {
	for _, o := range options {
		if ReloadClass(o.key) == "" {
			t.Errorf("%s has no reload class (add it to reloadByPrefix)", o.key)
		}
	}
}

func TestReloadClass(t *testing.T) {
	for k, want := range map[string]string{
		"maxRunners": ReloadProfile, "minRunners": ReloadLive, "runner.timeouts.idle": ReloadLive, "metrics.perRun.enabled": ReloadRestart, "runner.image": ReloadLive,
		"runner.imageAuth.password": ReloadLive, "runner.sandbox.tmpMB": ReloadLive,
		"runner.sandbox.host.userns": ReloadRestart, "runner.resources.max.cpus": ReloadLive,
		"runner.resources.min.cpus": ReloadRestart, "labels": ReloadProfile, "app.clientID": ReloadProfile,
		"volumes.shared.hostPath": ReloadRestart, "runner.namePrefix": ReloadProfile, "runner.resources.max.diskMB": ReloadProfile, "user": ReloadRestart, "registryCache.enabled": ReloadRestart,
		"nope": "",
	} {
		if got := ReloadClass(k); got != want {
			t.Errorf("ReloadClass(%s) = %q, want %q", k, got, want)
		}
	}
	h := ReloadClassesHelp()
	if !strings.Contains(h, "applied live") || !strings.Contains(h, "minRunners") {
		t.Fatal(h)
	}
}
