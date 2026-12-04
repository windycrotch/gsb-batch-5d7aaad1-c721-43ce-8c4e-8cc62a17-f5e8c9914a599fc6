package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/privdrop"
)

// dropPrivileges re-runs the daemon as res.User after the root phase,
// keeping only the capabilities per-job volumes and disk images need.
// Returns (exitCode, true) in the parent; (0, false) when not dropping.
func dropPrivileges(res *config.Resolved, log *slog.Logger, cfgPath string, args []string) (int, bool) {
	if res.User == "" || privdrop.IsChild() || os.Geteuid() != 0 {
		return 0, false
	}
	caps := keptCaps(res)
	if !binaryReachable(res.User, log) {
		return 1, true
	}
	log.Info("dropping privileges", "user", res.User, "caps", capNames(caps))
	env, err := handoffEnv(res, cfgPath)
	if err != nil {
		log.Error("read files for the unprivileged daemon", "err", err)
		return 1, true
	}
	// rfc GHA-029 §5: the parent owns the config source and keeps the
	// child's copy current; the child never sees the source or its secret.
	w, onStart := parentWatcher(res, cfgPath, args, log)
	if w != nil {
		env = append(env, envDocFile+"="+w.docFile)
	}
	scrubSourceSecret() // the watcher holds it; the child must never see it
	var serve func(*os.File) error
	if usesHostRuntime(res) {
		// rfc GHA-026 §4: the parent stays root and serves the host
		// runtime's root operations to the dropped daemon over fd 3.
		log.Info("privilege helper: root parent serves the host runtime over an inherited socket")
		serve = hostHelper(res)
	}
	code, err := privdrop.ExecWith(res.User, caps, serve, onStart, env...)
	if err != nil {
		log.Error("privilege drop failed", "err", err)
		return 1, true
	}
	if w != nil && w.restarting() {
		log.Info("restarting for a config change (busy runners keep running and are adopted)")
		return restartCode, true
	}
	return code, true
}

// keptCaps: what the dropped daemon keeps. Cloned volumes also need
// CAP_FOWNER (rfc GHA-032: snapshot root-owned clones).
func keptCaps(res *config.Resolved) []uintptr {
	switch {
	case len(clonePoolDirs(res)) > 0:
		return privdrop.CloneCaps
	case needsVolumeCaps(res):
		return privdrop.VolumeCaps
	}
	return nil
}

// binaryReachable: the dropped user can execute this binary (logs why not).
func binaryReachable(user string, log *slog.Logger) bool {
	self, err := os.Executable()
	if err != nil {
		return true
	}
	if bad := unreachableFor(self, user); bad != "" {
		log.Error("privilege drop impossible: the binary is not reachable for the user (install it e.g. in /usr/local/bin)",
			"user", user, "binary", self, "blocked at", bad)
		return false
	}
	return true
}

// scrubSourceSecret removes the config source secret from this process's
// environment before the child is started (it inherits the environment).
func scrubSourceSecret() {
	for _, n := range config.EnvNames("config.src.secret") {
		_ = os.Unsetenv(n)
	}
}

// handoffEnv: root-only files (config, App keys, registry passwords) read
// here and handed to the dropped child.
func handoffEnv(res *config.Resolved, cfgPath string) ([]string, error) {
	files := []string{cfgPath}
	for _, p := range res.Profiles {
		files = append(files, p.Config.App.PrivateKeyFile, p.Config.Run.ImageAuth.PasswordFile)
	}
	return privdrop.HandoffEnv(dedupe(files))
}

// parentWatcher: the root parent's config watcher (nil when reload is off:
// -check, or the watcher can't start, which only disables reloads).
func parentWatcher(res *config.Resolved, cfgPath string, args []string, log *slog.Logger) (*parentWatch, func(func(os.Signal) error)) {
	_, gid, _, err := privdrop.Target(res.User)
	if err != nil {
		return nil, nil
	}
	w, err := newParentWatch(watchSpec{src: res.ConfigSource, cfgPath: cfgPath, gid: int(gid), resolve: withGateway(docResolver(args), res)},
		res, log.With("component", "config"))
	if err != nil {
		log.Error("config reload disabled", "err", err)
		return nil, nil
	}
	return w, w.onStart(context.Background(), res.ConfigSource)
}
