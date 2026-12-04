package server

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// get fetches a URL and returns the status code and body.
func get(t testing.TB, url string) (int, string, error) {
	t.Helper()

	resp, err := http.Get(url) // #nosec G107
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}

	return resp.StatusCode, string(body), nil
}

func TestRulesHotReload(t *testing.T) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))

	mockSrv, err := setupMockServer(t)
	if err != nil {
		t.Errorf("failed to setup mock server: %v", err)
		return
	}
	mockAddr := mockSrv.Address()
	mockAuthorizedKeyStr := marshalAuthorizedKey(mockSrv.Signer().PublicKey())

	t.Run("bad_authorized_keys_keeps_rules_and_degrades", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionCfg := bastionSrv.Config()
		bastionMetrics := bastionSrv.Metrics()

		healthSrv, err := setupHealthServer(t, bastionSrv)
		if err != nil {
			t.Errorf("failed to setup health server: %v", err)
			return
		}
		healthURL := fmt.Sprintf("http://%s", healthSrv.Address())

		// Initially ready with version 1 of both rule files
		status, body, err := get(t, healthURL+"/readyz")
		if err != nil {
			t.Errorf("failed to request /readyz: %v", err)
			return
		}
		if status != http.StatusOK {
			t.Errorf("expected /readyz status 200, got %d: %s", status, body)
			return
		}
		if !strings.Contains(body, "authorized_keys version 1") || !strings.Contains(body, "known_hosts version 1") {
			t.Errorf("expected /readyz to report rule versions, got %q", body)
			return
		}

		// The authorized key works before any reload
		if _, err := connectToServer(t, cli, bastionSrv); err != nil {
			t.Errorf("failed to connect to server: %v", err)
			return
		}

		// Break the authorized_keys file by replacing it with a directory,
		// which makes the reload fail with a read error
		authorizedKeysFile := bastionCfg.AuthorizedKeysFile
		if err := os.Remove(authorizedKeysFile); err != nil {
			t.Error(err)
			return
		}
		if err := os.Mkdir(authorizedKeysFile, 0700); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if n := bastionMetrics.AuthorizedKeysReloadsErrorTotal.Load(); n < 1 {
				return fmt.Errorf("expected at least 1 authorized_keys reload error, got %d", n)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		// The failed reload must not bump the version nor replace the rules
		if v := bastionMetrics.AuthorizedKeysRulesVersion.Load(); v != 1 {
			t.Errorf("expected authorized_keys rules version to stay 1, got %d", v)
			return
		}

		// Readiness is degraded while the last reload failed
		status, body, err = get(t, healthURL+"/readyz")
		if err != nil {
			t.Errorf("failed to request /readyz: %v", err)
			return
		}
		if status != http.StatusServiceUnavailable {
			t.Errorf("expected /readyz status 503, got %d: %s", status, body)
			return
		}
		if !strings.Contains(body, "authorized_keys") || !strings.Contains(body, "stale") {
			t.Errorf("expected /readyz to report stale authorized_keys rules, got %q", body)
			return
		}

		// Metrics reflect the degraded state
		_, body, err = get(t, healthURL+"/metrics")
		if err != nil {
			t.Errorf("failed to request /metrics: %v", err)
			return
		}
		for _, want := range []string{
			`cardea_rules_version{file="authorized_keys"} 1`,
			`cardea_rules_last_reload_success{file="authorized_keys"} 0`,
			`cardea_rules_reloads_total{file="authorized_keys",result="error"} 1`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("expected /metrics to contain %q", want)
				return
			}
		}

		// The previous rules are still in effect
		if _, err := connectToServer(t, cli, bastionSrv); err != nil {
			t.Errorf("expected previous rules to still authorize the key, got error: %v", err)
			return
		}

		// Restore a valid file, readiness recovers and the version advances
		if err := os.Remove(authorizedKeysFile); err != nil {
			t.Error(err)
			return
		}
		authorizedKeysContent := fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr)
		if err := os.WriteFile(authorizedKeysFile, []byte(authorizedKeysContent), 0600); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if v := bastionMetrics.AuthorizedKeysRulesVersion.Load(); v != 2 {
				return fmt.Errorf("expected authorized_keys rules version 2, got %d", v)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		status, body, err = get(t, healthURL+"/readyz")
		if err != nil {
			t.Errorf("failed to request /readyz: %v", err)
			return
		}
		if status != http.StatusOK {
			t.Errorf("expected /readyz status 200 after recovery, got %d: %s", status, body)
			return
		}
		if !strings.Contains(body, "authorized_keys version 2") {
			t.Errorf("expected /readyz to report authorized_keys version 2, got %q", body)
			return
		}

		if _, err := connectToServer(t, cli, bastionSrv); err != nil {
			t.Errorf("failed to connect to server after recovery: %v", err)
			return
		}
	})

	t.Run("bad_known_hosts_keeps_rules_and_degrades", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionCfg := bastionSrv.Config()
		bastionMetrics := bastionSrv.Metrics()

		healthSrv, err := setupHealthServer(t, bastionSrv)
		if err != nil {
			t.Errorf("failed to setup health server: %v", err)
			return
		}
		healthURL := fmt.Sprintf("http://%s", healthSrv.Address())

		// Write a malformed known_hosts file
		if err := os.WriteFile(bastionCfg.KnownHostsFile, []byte("not-a-valid-known-hosts-line\n"), 0600); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if n := bastionMetrics.KnownHostsReloadsErrorTotal.Load(); n < 1 {
				return fmt.Errorf("expected at least 1 known_hosts reload error, got %d", n)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		if v := bastionMetrics.KnownHostsRulesVersion.Load(); v != 1 {
			t.Errorf("expected known_hosts rules version to stay 1, got %d", v)
			return
		}

		status, body, err := get(t, healthURL+"/readyz")
		if err != nil {
			t.Errorf("failed to request /readyz: %v", err)
			return
		}
		if status != http.StatusServiceUnavailable {
			t.Errorf("expected /readyz status 503, got %d: %s", status, body)
			return
		}
		if !strings.Contains(body, "known_hosts") {
			t.Errorf("expected /readyz to report stale known_hosts rules, got %q", body)
			return
		}

		// Restore a valid file, readiness recovers
		if err := os.WriteFile(bastionCfg.KnownHostsFile, []byte(fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr)), 0600); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if v := bastionMetrics.KnownHostsRulesVersion.Load(); v != 2 {
				return fmt.Errorf("expected known_hosts rules version 2, got %d", v)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		status, body, err = get(t, healthURL+"/readyz")
		if err != nil {
			t.Errorf("failed to request /readyz: %v", err)
			return
		}
		if status != http.StatusOK {
			t.Errorf("expected /readyz status 200 after recovery, got %d: %s", status, body)
			return
		}
	})

	t.Run("revoked_key_rejects_new_sessions_and_drains", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s",permitopen="*:*" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.DrainGracePeriod = 5 * time.Second
				return nil
			},
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionCfg := bastionSrv.Config()
		bastionMetrics := bastionSrv.Metrics()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Errorf("failed to connect to server: %v", err)
			return
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Errorf("failed to create shell session: %v", err)
			return
		}

		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Errorf("failed to wait for initial prompt: %v", err)
			return
		}

		// Revoke the key
		if err := os.WriteFile(bastionCfg.AuthorizedKeysFile, []byte(""), 0600); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if v := bastionMetrics.AuthorizedKeysRulesVersion.Load(); v != 2 {
				return fmt.Errorf("expected authorized_keys rules version 2, got %d", v)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		// New connections with the revoked key are rejected
		if _, err := connectToServer(t, cli, bastionSrv); err == nil {
			t.Error("expected new connection with revoked key to fail, but it succeeded")
			return
		}

		// New sessions on the revoked connection are rejected
		if newSession, err := bastionConn.NewSession(); err == nil {
			_ = newSession.Close()
			t.Error("expected new session on revoked connection to fail, but it succeeded")
			return
		}

		// New forwarding channels on the revoked connection are rejected
		if forwardConn, err := bastionConn.Dial("tcp", mockAddr.String()); err == nil {
			_ = forwardConn.Close()
			t.Error("expected new forward on revoked connection to fail, but it succeeded")
			return
		}

		// The in-flight session is still usable within the grace period
		if response, err := executeShellCommand(t, stdin, stdout, "echo still-alive"); err != nil {
			t.Errorf("expected in-flight session to survive the reload, got error: %v", err)
			return
		} else if !strings.Contains(response, "still-alive") {
			t.Errorf("expected in-flight session response to contain echoed command, got: %q", response)
			return
		}

		// Finish the in-flight session, the connection is then drained and closed
		if _, err := stdin.Write([]byte("exit 0\r")); err != nil {
			t.Errorf("failed to write exit command: %v", err)
			return
		}
		if err := waitForCleanExit(2*time.Second, t, session); err != nil {
			t.Errorf("session did not close as expected: %v", err)
			return
		}

		if err := waitFor(5*time.Second, func() error {
			if n := bastionMetrics.ConnectionsDrainedTotal.Load(); n != 1 {
				return fmt.Errorf("expected cardea_connections_drained_total 1, got %d", n)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		// The server closes the drained connection before the grace period expires
		done := make(chan error, 1)
		go func() {
			done <- bastionConn.Wait()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("expected drained connection to be closed by the server")
			return
		}

		if n := bastionMetrics.ConnectionsForceClosedTotal.Load(); n != 0 {
			t.Errorf("expected no forcefully closed connections, got %d", n)
			return
		}
	})

	t.Run("revoked_key_force_closed_after_grace", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.DrainGracePeriod = 500 * time.Millisecond
				return nil
			},
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionCfg := bastionSrv.Config()
		bastionMetrics := bastionSrv.Metrics()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Errorf("failed to connect to server: %v", err)
			return
		}

		session, _, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Errorf("failed to create shell session: %v", err)
			return
		}

		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Errorf("failed to wait for initial prompt: %v", err)
			return
		}

		// Revoke the key and keep the session open past the grace period
		if err := os.WriteFile(bastionCfg.AuthorizedKeysFile, []byte(""), 0600); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(30*time.Second, func() error {
			if v := bastionMetrics.AuthorizedKeysRulesVersion.Load(); v != 2 {
				return fmt.Errorf("expected authorized_keys rules version 2, got %d", v)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		if err := waitFor(10*time.Second, func() error {
			if n := bastionMetrics.ConnectionsForceClosedTotal.Load(); n != 1 {
				return fmt.Errorf("expected cardea_connections_force_closed_total 1, got %d", n)
			}
			return nil
		}); err != nil {
			t.Error(err)
			return
		}

		// The lingering session is terminated
		if err := waitForSessionEnd(5*time.Second, t, session); err != nil {
			t.Error(err)
			return
		}
	})

	t.Run("shutdown_drains_sessions", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.DrainGracePeriod = 5 * time.Second
				return nil
			},
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionMetrics := bastionSrv.Metrics()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Errorf("failed to connect to server: %v", err)
			return
		}

		session, stdin, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Errorf("failed to create shell session: %v", err)
			return
		}

		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Errorf("failed to wait for initial prompt: %v", err)
			return
		}

		stopped := make(chan error, 1)
		go func() {
			stopped <- bastionSrv.Stop()
		}()

		// New connections are rejected while stopping
		if newConn, err := ssh.Dial("tcp", bastionSrv.Address().String(), cli); err == nil {
			_ = newConn.Close()
			t.Error("expected new connection to fail while the server is stopping")
			return
		}

		// The in-flight session is still usable during the drain
		if response, err := executeShellCommand(t, stdin, stdout, "echo draining"); err != nil {
			t.Errorf("expected in-flight session to survive the shutdown drain, got error: %v", err)
			return
		} else if !strings.Contains(response, "draining") {
			t.Errorf("expected in-flight session response to contain echoed command, got: %q", response)
			return
		}

		// Finish the session, the shutdown completes within the grace period
		if _, err := stdin.Write([]byte("exit 0\r")); err != nil {
			t.Errorf("failed to write exit command: %v", err)
			return
		}
		if err := waitForCleanExit(2*time.Second, t, session); err != nil {
			t.Errorf("session did not close as expected: %v", err)
			return
		}

		select {
		case err := <-stopped:
			if err != nil {
				t.Errorf("failed to stop server: %v", err)
				return
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop within the grace period after the session ended")
			return
		}

		if n := bastionMetrics.ConnectionsForceClosedTotal.Load(); n != 0 {
			t.Errorf("expected no forcefully closed connections, got %d", n)
			return
		}
	})

	t.Run("shutdown_force_closes_after_grace", func(t *testing.T) {
		cli, cliPublicKey, err := setupClient(t)
		if err != nil {
			t.Errorf("failed to setup client: %v", err)
			return
		}
		cli.User = fmt.Sprintf("alice@%s", mockAddr)
		cliAuthorizedKeyStr := marshalAuthorizedKey(cliPublicKey)

		bastionSrv, err := setupBastionServer(t,
			fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, cliAuthorizedKeyStr),
			fmt.Sprintf("%s %s", mockAddr, mockAuthorizedKeyStr),
			func(srv *Server) error {
				srv.config.DrainGracePeriod = 500 * time.Millisecond
				return nil
			},
		)
		if err != nil {
			t.Errorf("failed to setup bastion server: %v", err)
			return
		}
		bastionMetrics := bastionSrv.Metrics()

		bastionConn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Errorf("failed to connect to server: %v", err)
			return
		}

		session, _, stdout, err := createShellSession(t, bastionConn)
		if err != nil {
			t.Errorf("failed to create shell session: %v", err)
			return
		}

		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Errorf("failed to wait for initial prompt: %v", err)
			return
		}

		// Stop the server while the session is still open
		if err := bastionSrv.Stop(); err != nil {
			t.Errorf("failed to stop server: %v", err)
			return
		}

		// The lingering session was forcefully closed after the grace period
		if n := bastionMetrics.ConnectionsForceClosedTotal.Load(); n != 1 {
			t.Errorf("expected cardea_connections_force_closed_total 1, got %d", n)
			return
		}

		if err := waitForSessionEnd(5*time.Second, t, session); err != nil {
			t.Error(err)
			return
		}
	})
}
