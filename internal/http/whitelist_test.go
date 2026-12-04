package http

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// writeWhitelistConfig writes a complete, valid service configuration with
// the given white-list entries to path.
func writeWhitelistConfig(t *testing.T, path string, entries []string) {
	t.Helper()
	list := "[]"
	if len(entries) > 0 {
		list = "["
		for i, e := range entries {
			if i > 0 {
				list += ", "
			}
			list += fmt.Sprintf("%q", e)
		}
		list += "]"
	}
	content := fmt.Sprintf(`---
signing-method: RS256
proxy: direct
repository: local
http:
  host: 127.0.0.1
  port: 8080
  rate:
    tps: 100
    size: 100
    white-list: %s
secret:
  private-path: secrets/privkey.pem
  public-path: secrets/cert.pem
logger:
  level: INFO
  format: PLAIN
runtime:
  whitelist-reload-interval: 10ms
  rate-bucket-idle-ttl: 1s
  rate-bucket-sweep-interval: 10ms
  shutdown-drain-timeout: 1s
`, list)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config %s: %v", path, err)
	}
}

// waitFor polls condition until it returns true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s: %s", timeout, msg)
}

// TestWhiteListManager_ReloadSwitchAndFailureRetention covers the core
// hot-reload contract: successful reload atomically replaces the list;
// malformed YAML, invalid entries and missing files keep the old list.
func TestWhiteListManager_ReloadSwitchAndFailureRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service_config.yml")

	initial, err := NewIPWhiteList([]string{"10.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewWhiteListManager(initial)

	// Initial state.
	if !manager.Allowed("10.0.0.1") {
		t.Fatal("initial list should allow 10.0.0.1")
	}
	if manager.Allowed("10.0.0.2") {
		t.Fatal("initial list should deny 10.0.0.2")
	}
	initialPtr := manager.Current()

	// Reload to a new valid list: atomic switch takes effect immediately.
	writeWhitelistConfig(t, path, []string{"10.0.0.2", "192.168.0.0/16"})
	newWL, err := manager.ReloadFromFile(path)
	if err != nil {
		t.Fatalf("successful reload failed: %v", err)
	}
	if manager.Current() == initialPtr {
		t.Fatal("active snapshot pointer should change after successful reload")
	}
	if newWL == nil {
		t.Fatal("reload should return the new white list")
	}
	if manager.Allowed("10.0.0.1") {
		t.Error("old entry must no longer be allowed after switch")
	}
	if !manager.Allowed("10.0.0.2") {
		t.Error("new exact entry must be allowed immediately after switch")
	}
	if !manager.Allowed("192.168.9.9") {
		t.Error("new CIDR entry must match immediately after switch")
	}

	// Malformed YAML: error returned, previous list retained.
	if err := os.WriteFile(path, []byte("http: [unclosed\n  rate: {{{\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeBadParse := manager.Current()
	if _, err := manager.ReloadFromFile(path); err == nil {
		t.Error("expected parse error for malformed YAML")
	}
	if manager.Current() != beforeBadParse {
		t.Error("failed YAML parse must retain the previous white list pointer")
	}
	if !manager.Allowed("10.0.0.2") || manager.Allowed("10.0.0.1") {
		t.Error("previous white list must keep serving after parse failure")
	}

	// Valid YAML but an invalid IP entry: construction failure keeps old.
	writeWhitelistConfig(t, path, []string{"999.1.1.1"})
	if _, err := manager.ReloadFromFile(path); err == nil {
		t.Error("expected error for invalid IP in reloaded config")
	}
	if manager.Current() != beforeBadParse {
		t.Error("invalid-entry reload must retain the previous white list")
	}
	if !manager.Allowed("192.168.9.9") {
		t.Error("previous CIDR list must still serve after invalid-entry failure")
	}

	// Missing file: error and retention.
	missing := filepath.Join(dir, "does-not-exist.yml")
	if _, err := manager.ReloadFromFile(missing); err == nil {
		t.Error("expected error for missing config file")
	}
	if manager.Current() != beforeBadParse {
		t.Error("missing-file reload must retain the previous white list")
	}

	// Recover with a valid list including allow-any.
	writeWhitelistConfig(t, path, []string{"0.0.0.0/0"})
	if _, err := manager.ReloadFromFile(path); err != nil {
		t.Fatalf("recovery reload failed: %v", err)
	}
	if !manager.Allowed("203.0.113.99") {
		t.Error("allow-any list should permit every address")
	}
}

// TestWhiteListManager_ConcurrentReloads hammers reloads and reads in
// parallel; under -race this verifies the atomic pointer is race-free and
// readers never observe a partially built list.
func TestWhiteListManager_ConcurrentReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service_config.yml")
	writeWhitelistConfig(t, path, []string{"10.0.0.1"})

	initial, err := NewIPWhiteList([]string{"10.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewWhiteListManager(initial)

	const iterations = 200
	var wg sync.WaitGroup

	// Reloader: alternate two valid configurations.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if i%2 == 0 {
				writeWhitelistConfig(t, path, []string{"10.0.0.1"})
			} else {
				writeWhitelistConfig(t, path, []string{"10.0.0.2", "172.16.0.0/12"})
			}
			_, _ = manager.ReloadFromFile(path)
		}
	}()

	// Readers: every read must return a non-nil snapshot and a boolean.
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ips := []string{"10.0.0.1", "10.0.0.2", "172.31.255.1", "8.8.8.8"}
			for i := 0; i < iterations; i++ {
				wl := manager.Current()
				if wl == nil {
					t.Error("nil white-list snapshot observed")
					return
				}
				_ = wl.isAllowed(ips[i%len(ips)])
			}
		}()
	}
	wg.Wait()
}

// TestWhiteListReloader_PollingLoop verifies the background poller picks up
// file changes, logs-and-keeps-old on bad content, and recovers when the
// file becomes valid again.
func TestWhiteListReloader_PollingLoop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service_config.yml")
	writeWhitelistConfig(t, path, []string{"10.0.0.1"})

	manager := NewWhiteListManager(mustNewWL(t, []string{"10.0.0.1"}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go manager.RunReloader(ctx, path, 15*time.Millisecond)

	// The poller starts from the file content; give it a tick to confirm.
	waitFor(t, time.Second, func() bool { return manager.Allowed("10.0.0.1") },
		"initial list should be active")

	// Corrupt the file: the loop must keep the old list and keep running.
	if err := os.WriteFile(path, []byte("this is: not: valid: yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond) // several poll ticks
	if !manager.Allowed("10.0.0.1") {
		t.Fatal("old white list must remain active after a bad reload")
	}
	if manager.Allowed("10.0.0.2") {
		t.Fatal("corrupt config must not change the active list")
	}

	// Restore a valid but different list: the poller switches atomically.
	writeWhitelistConfig(t, path, []string{"10.0.0.2"})
	waitFor(t, 2*time.Second, func() bool {
		return manager.Allowed("10.0.0.2") && !manager.Allowed("10.0.0.1")
	}, "poller did not switch to the restored white list")

	// Cancel stops the loop.
	cancel()
}

func mustNewWL(t *testing.T, entries []string) *IPWhiteList {
	t.Helper()
	wl, err := NewIPWhiteList(entries)
	if err != nil {
		t.Fatal(err)
	}
	return wl
}
