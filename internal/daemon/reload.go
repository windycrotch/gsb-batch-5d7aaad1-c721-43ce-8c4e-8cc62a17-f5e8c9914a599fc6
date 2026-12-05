package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/client"

	"github.com/mozilla-ai/mcpd/internal/contracts"
	"github.com/mozilla-ai/mcpd/internal/domain"
	"github.com/mozilla-ai/mcpd/internal/runtime"
)

// ReloadError is returned by ReloadServers when a reload could not be applied
// atomically. The forward phase failed (Cause) and the daemon attempted to
// restore the pre-reload state. RolledBack reports whether that restoration
// fully succeeded; when it did not, Unavailable names the servers that could
// not be brought back to a serving state and RollbackErrors carries the
// compensation failures. Callers MUST surface Unavailable to the operator
// instead of treating the reload as silently successful.
type ReloadError struct {
	// Cause is the error that aborted the forward reload phase.
	Cause error

	// RollbackErrors contains errors encountered while restoring the previous state.
	RollbackErrors []error

	// Unavailable lists the configured server names that could not be restored
	// to a registered, serving connection during rollback.
	Unavailable []domain.ServerName

	// RolledBack is true when the pre-reload configuration, client set and
	// health records were fully restored.
	RolledBack bool
}

// Error implements error.
func (e *ReloadError) Error() string {
	var b strings.Builder

	fmt.Fprintf(&b, "server reload failed: %v", e.Cause)

	switch {
	case e.RolledBack && len(e.Unavailable) == 0 && len(e.RollbackErrors) == 0:
		b.WriteString("; previous configuration and state restored")
	case len(e.Unavailable) > 0:
		names := make([]string, 0, len(e.Unavailable))
		for _, name := range e.Unavailable {
			names = append(names, name.String())
		}
		fmt.Fprintf(&b, "; rollback incomplete; servers unavailable: %s", strings.Join(names, ", "))
		if len(e.RollbackErrors) > 0 {
			fmt.Fprintf(&b, "; rollback errors: %v", errors.Join(e.RollbackErrors...))
		}
	default:
		b.WriteString("; rollback incomplete")
		if len(e.RollbackErrors) > 0 {
			fmt.Fprintf(&b, "; rollback errors: %v", errors.Join(e.RollbackErrors...))
		}
	}

	return b.String()
}

// Unwrap exposes the original forward failure so errors.Is/errors.As reach it.
func (e *ReloadError) Unwrap() error {
	return e.Cause
}

// reloadPlan is the categorized diff between the committed configuration and
// the requested one. Action slices are sorted by name key so reload behavior is
// deterministic regardless of map iteration order.
type reloadPlan struct {
	// removed are servers present in the old configuration but absent from the new.
	removed []domain.ServerName

	// toolsUpdated are servers whose only configuration change is the tool whitelist.
	toolsUpdated []*runtime.Server

	// restarted are servers with any other configuration change (connection replaced).
	restarted []*runtime.Server

	// added are servers absent from the old configuration.
	added []*runtime.Server

	// unchangedCount counts servers identical in both configurations.
	unchangedCount int
}

// reloadSnapshot captures the observable pre-reload state needed to restore the
// daemon's public surface after a failed forward phase.
type reloadSnapshot struct {
	// clients maps each old server key to its live connection (may be nil if unregistered).
	clients map[string]client.MCPClient

	// tools maps each old server key to its allowed tool names.
	tools map[string][]domain.ToolName

	// health maps each old server key to its health record copy.
	health map[string]domain.ServerHealth
}

// ReloadServers reloads the daemon's MCP servers based on a new configuration.
//
// The reload is a transaction with a rollback terminal state:
//   - The new configuration is validated before any change.
//   - The diff is categorized into add / remove / tools-only / restart / unchanged.
//   - Every forward step is applied in a deterministic order; the first failure
//     aborts the forward phase.
//   - On failure the daemon reconciles its client manager and health tracker back
//     to the pre-reload snapshot: preserved connections stay, tool whitelists are
//     reverted, replaced/new-config connections are torn down and the old
//     configuration is started again, and health records are restored.
//   - d.runtimeServers (the configuration baseline used by the next diff) is only
//     advanced to the new configuration on full success. After a failed reload it
//     stays at the old configuration, so the next reload retries every pending
//     change instead of judging the failed server "unchanged".
//
// If rollback itself cannot restore a server, the returned *ReloadError names
// that server in Unavailable.
func (d *Daemon) ReloadServers(ctx context.Context, newServers []runtime.Server) error {
	d.logger.Info("Starting server reload")

	// Serialize reloads against each other. The cmd layer already gates SIGHUP
	// reloads, but the public entry point must be safe for concurrent callers
	// (tests and any future API trigger).
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()

	// Validate all new servers before making any changes.
	if err := validateReloadServers(newServers); err != nil {
		return err
	}

	// The committed baseline is the configuration the next diff is computed
	// against. Keep the old slice for rollback; never mutate it in place.
	oldServers := slices.Clone(d.runtimeServers)
	oldByKey := serversByNameKey(oldServers)
	newByKey := serversByNameKey(newServers)

	plan := buildReloadPlan(oldByKey, newByKey)
	sortReloadPlan(plan)

	d.logger.Info("Server configuration changes",
		"removed", len(plan.removed),
		"added", len(plan.added),
		"tools_updated", len(plan.toolsUpdated),
		"restarted", len(plan.restarted),
		"unchanged", plan.unchangedCount)

	snapshot := d.captureReloadSnapshot(oldServers)

	tx := &reloadTransaction{
		d:        d,
		ctx:      ctx,
		oldByKey: oldByKey,
		plan:     plan,
		snapshot: snapshot,
	}

	if err := tx.applyForward(); err != nil {
		d.logger.Error("Reload forward phase failed; rolling back to previous configuration", "error", err)

		rollbackErrs, unavailable := tx.rollback()

		reloadErr := &ReloadError{
			Cause:          err,
			RollbackErrors: rollbackErrs,
			Unavailable:    unavailable,
			RolledBack:     len(rollbackErrs) == 0 && len(unavailable) == 0,
		}

		// Always return the baseline to the last known-good configuration. This
		// is the fix for the retry-storm bug: the next reload diffs against the
		// old config and retries the failed transition.
		d.runtimeServers = oldServers

		if reloadErr.RolledBack {
			d.logger.Warn("Reload failed and the previous configuration was restored", "cause", err)
		} else {
			d.logger.Error(
				"Reload failed and rollback was incomplete; some servers are unavailable",
				"cause", err,
				"unavailable", domainNames(unavailable),
				"rollback_errors", errors.Join(rollbackErrs...),
			)
		}

		return reloadErr
	}

	// All steps succeeded: commit the new configuration as the current baseline.
	d.runtimeServers = newServers

	d.logger.Info("Server reload completed successfully")
	return nil
}

// validateReloadServers validates every candidate configuration before the
// reload touches live state.
func validateReloadServers(servers []runtime.Server) error {
	var validateErrs error

	for _, srv := range servers {
		if err := srv.Validate(); err != nil {
			validateErrs = errors.Join(
				validateErrs,
				fmt.Errorf("invalid server configuration '%s': %w", srv.Name(), err),
			)
		}
	}

	if validateErrs != nil {
		return fmt.Errorf("server validation failed: %w", validateErrs)
	}

	return nil
}

// buildReloadPlan categorizes the diff between the old and new indexed configs.
func buildReloadPlan(oldByKey, newByKey map[string]*runtime.Server) *reloadPlan {
	plan := &reloadPlan{}

	// Servers to remove: in the old config but not the new.
	// The configured name is collected rather than the key, because it is the
	// name that gets reported through the health and client APIs.
	for key, srv := range oldByKey {
		if _, exists := newByKey[key]; !exists {
			plan.removed = append(plan.removed, srv.Name())
		}
	}

	// Servers to add or modify: in the new config.
	for key, srv := range newByKey {
		oldSrv, exists := oldByKey[key]
		switch {
		case !exists:
			plan.added = append(plan.added, srv)
		case oldSrv.Equals(srv):
			plan.unchangedCount++
		case oldSrv.EqualsExceptTools(srv):
			plan.toolsUpdated = append(plan.toolsUpdated, srv)
		default:
			plan.restarted = append(plan.restarted, srv)
		}
	}

	return plan
}

// sortReloadPlan makes application order deterministic across map iterations.
func sortReloadPlan(plan *reloadPlan) {
	slices.SortFunc(plan.removed, func(a, b domain.ServerName) int {
		return strings.Compare(a.Key(), b.Key())
	})
	sortServersByName(plan.toolsUpdated)
	sortServersByName(plan.restarted)
	sortServersByName(plan.added)
}

func sortServersByName(servers []*runtime.Server) {
	slices.SortFunc(servers, func(a, b *runtime.Server) int {
		return strings.Compare(a.Name().Key(), b.Name().Key())
	})
}

// captureReloadSnapshot records the live client, tool list and health record
// for every server in the committed configuration.
func (d *Daemon) captureReloadSnapshot(oldServers []runtime.Server) *reloadSnapshot {
	snapshot := &reloadSnapshot{
		clients: make(map[string]client.MCPClient, len(oldServers)),
		tools:   make(map[string][]domain.ToolName, len(oldServers)),
		health:  make(map[string]domain.ServerHealth, len(oldServers)),
	}

	var healthRecords map[string]domain.ServerHealth
	if snapshotter, ok := d.healthTracker.(contracts.MCPHealthSnapshotter); ok {
		healthRecords = snapshotter.Snapshot()
	}

	for _, srv := range oldServers {
		key := srv.Name().Key()

		if c, ok := d.clientManager.Client(srv.Name()); ok {
			snapshot.clients[key] = c
		}

		if tools, ok := d.clientManager.Tools(srv.Name()); ok {
			snapshot.tools[key] = slices.Clone(tools)
		}

		if record, ok := healthRecords[key]; ok {
			snapshot.health[key] = record
		} else {
			snapshot.health[key] = domain.ServerHealth{
				Name:   srv.Name(),
				Status: domain.HealthStatusUnknown,
			}
		}
	}

	return snapshot
}

// reloadTransaction carries the state of one reload attempt.
type reloadTransaction struct {
	d        *Daemon
	ctx      context.Context
	oldByKey map[string]*runtime.Server
	plan     *reloadPlan
	snapshot *reloadSnapshot
}

// applyForward performs the new-configuration changes. It stops at the first
// error so rollback has a well-defined, minimal set of applied mutations.
func (tx *reloadTransaction) applyForward() error {
	d := tx.d
	plan := tx.plan

	// 1. Stop removed servers.
	for _, name := range plan.removed {
		d.logger.Info("Stopping removed server", "server", name)
		if err := d.stopMCPServer(name); err != nil {
			d.logger.Error("Failed to stop removed server", "server", name, "error", err)
			return fmt.Errorf("stop-removed %s: %w", name, err)
		}
	}

	// 2. Apply tool whitelist changes in place; the connection is preserved.
	for _, srv := range plan.toolsUpdated {
		if err := d.clientManager.UpdateTools(srv.Name(), srv.AllowedTools()); err != nil {
			d.logger.Error("Failed to update tools", "server", srv.Name(), "error", err)
			return fmt.Errorf("update-tools %s: %w", srv.Name(), err)
		}

		d.logger.Info("Updated tools in place",
			"server", srv.Name(), "tools", srv.Tools)
	}

	// 3. Restart servers with other configuration changes. The stop+start is a
	// single lifecycle handoff so concurrent users never touch a closed client.
	for _, srv := range plan.restarted {
		d.logger.Info("Restarting server due to configuration changes", "server", srv.Name())

		err := d.swapServerConnection(tx.ctx, srv.Name(), func(ctx context.Context) error {
			return d.startServer(ctx, *srv)
		})
		if err != nil {
			d.logger.Error("Failed to restart server", "server", srv.Name(), "error", err)
			return fmt.Errorf("restart %s: %w", srv.Name(), err)
		}
	}

	// 4. Start newly added servers.
	for _, srv := range plan.added {
		d.logger.Info("Starting added server", "server", srv.Name())
		if err := d.startServer(tx.ctx, *srv); err != nil {
			d.logger.Error("Failed to start added server", "server", srv.Name(), "error", err)
			return fmt.Errorf("add %s: %w", srv.Name(), err)
		}
	}

	return nil
}

// rollback reconciles the daemon's public state back to the pre-reload snapshot.
// It never panics and never silently drops a failure: every compensation error
// and every server that could not be restored is returned for the caller.
func (tx *reloadTransaction) rollback() ([]error, []domain.ServerName) {
	d := tx.d

	var rollbackErrs []error
	var unavailable []domain.ServerName

	// Restore every server that existed before the reload, in sorted key order.
	oldKeys := make([]string, 0, len(tx.oldByKey))
	for key := range tx.oldByKey {
		oldKeys = append(oldKeys, key)
	}
	slices.Sort(oldKeys)

	for _, key := range oldKeys {
		oldSrv := tx.oldByKey[key]
		name := oldSrv.Name()
		snap := tx.snapshot

		current, registered := d.clientManager.Client(name)
		pinnedOldConnection := registered && current == snap.clients[key]

		switch {
		case pinnedOldConnection:
			// The original connection is still serving (unchanged server or a
			// tools-only update). Revert the tool whitelist to the snapshot.
			oldTools := snap.tools[key]
			if currentTools, ok := d.clientManager.Tools(name); ok && !sameToolNames(currentTools, oldTools) {
				if err := d.clientManager.UpdateTools(name, oldTools); err != nil {
					rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback update-tools %s: %w", name, err))
				}
			}

		default:
			// The old connection was stopped/replaced, or a new-config restart
			// client is currently registered. Tear down whatever is live and
			// bring the OLD configuration back.
			if registered {
				if err := d.stopMCPServer(name); err != nil {
					rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback stop %s: %w", name, err))
				}
			}

			if err := d.withServerLifecycle(name, func() error {
				return d.startServer(tx.ctx, *oldSrv)
			}); err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback restore %s: %w", name, err))
				unavailable = append(unavailable, name)
				// Do not restore a health record for a server that is not serving.
				continue
			}
		}

		// Put the captured health record back so the health query surface matches
		// the pre-reload usable state. The background loop refreshes it on the
		// next tick.
		if restorer, ok := d.healthTracker.(contracts.MCPHealthSnapshotter); ok {
			restorer.Restore(snap.health[key])
		} else {
			d.healthTracker.Add(name)
		}
	}

	// Tear down servers that the failed forward phase successfully added under
	// names that did not exist before the reload. They have no old snapshot.
	for _, srv := range tx.plan.added {
		name := srv.Name()
		if _, ok := d.clientManager.Client(name); !ok {
			continue
		}

		if err := d.stopMCPServer(name); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback remove added %s: %w", name, err))
			unavailable = append(unavailable, name)
		}
	}

	return rollbackErrs, unavailable
}

// sameToolNames reports whether two allowed-tool lists contain the same names
// in the same order. The manager stores the configured order, and rollback
// restores the captured slice verbatim.
func sameToolNames(a, b []domain.ToolName) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

// domainNames converts server names to plain strings for logging.
func domainNames(names []domain.ServerName) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name.String())
	}

	return out
}
