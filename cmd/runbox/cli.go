package main

import (
	"flag"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"

	"github.com/bigbadbyte/runbox/internal/config"
)

// cliFlags are the command-line switches besides the config keys.
type cliFlags struct {
	cfgPath                 *string
	check, killBusy, delete *bool
	printSchema, printCfg   *bool
	stickyReset             *bool
	volumeRollback          *string
	showVersion             *bool
	only                    *string
	apply                   func(*config.Config) error // config keys given as flags
}

func newFlagSet() (*flag.FlagSet, *cliFlags) {
	fs := flag.NewFlagSet(brand.Name, flag.ExitOnError)
	f := &cliFlags{
		cfgPath:     fs.String("config", "", "YAML config file (optional; every key can also be given as a flag below)"),
		check:       fs.Bool("check", false, "validate config, docker, runner network + firewall (installed rules == config), registry cache and GitHub credentials, then exit"),
		killBusy:    fs.Bool("kill-busy-on-exit", false, "on shutdown also remove runners that are running a job"),
		delete:      fs.Bool("delete-scaleset", false, "delete the selected profiles' scale sets from GitHub and exit (requires -profile)"),
		printSchema: fs.Bool("print-schema", false, "print the config JSON Schema and exit"),
		stickyReset: fs.Bool("sticky-reset", false, "drop the kept runner state (runner.sticky) of the selected profiles and exit (requires -profile; a runner that is up keeps its state until removed)"),
		printCfg:    fs.Bool("print-config", false, "print the effective per-profile config and exit"),
		volumeRollback: fs.String("volume-rollback", "", "make the previous base of the named cloned volume (volumes.<name> with source.clone) active again and exit, "+
			"e.g. -volume-rollback dockerdata -profile default (requires -profile; every volume and profile sharing its uri sees it; running runners keep their clones; rfc GHA-032)"),
		showVersion: fs.Bool("version", false, "print version and exit"),
		only:        fs.String("profile", "", "comma-separated profiles to act on (default: all active). Profiles: \"default\" (root) and aux.<name>"),
	}
	f.apply = config.Flags(fs)
	fs.Usage = func() { usage(fs) }
	return fs, f
}

func usage(fs *flag.FlagSet) {
	out := fs.Output()
	fmt.Fprintf(out, "runbox %s: single-use CI runners in sandboxes on one host; GitHub Actions runner scale sets\n"+
		"on Docker (Sysbox by default; runc, host for trusted jobs). Formerly gha-scaleset.\n\n"+
		"Usage: runbox [-config file.yaml] [--<option> value ...] [--aux.<profile>.<option> value ...]\n"+
		"       runbox registry-cache -config file.yaml          registry cache service (runbox-registry-cache.service)\n"+
		"       runbox registry-cache-storage [-owner u] -config f  root: create/grow/mount the cache disk image (runbox-registry-cache-storage.service)\n"+
		"       runbox registry-cache-config -config f -key k    print one resolved registryCache value (scripts)\n"+
		"       runbox dns -config file.yaml                     runner DNS forwarder service (runbox-dns.service, rfc GHA-018)\n"+
		"       runbox dns-config -config f -key k               print one resolved dns value (scripts)\n"+
		"Old names still work in 1.x, with a warning: GHA_SCALESET_* env (rfc RBX-001); gateway, gateway-config,\n"+
		"gateway: in YAML, --gateway.* (< 0.6.0).\n\n"+
		"Every config key is also a flag (--<dotted.key>) and an env variable (RUNBOX_<KEY>,\n"+
		"dots -> underscores). Precedence: defaults < config file < env < flags.\n"+
		"Schema: runbox -print-schema. Effective config: runbox -print-config ...\n"+
		"Exception: config.* (where the config comes from, how often it is re-read) is flags/env only,\n"+
		"never in a config file; with --config.src.type git the file is fetched into -config (rfc GHA-029).\n\n", version)
	fmt.Fprint(out, config.ProfileRulesHelp())
	fmt.Fprint(out, config.ReloadClassesHelp())
	fmt.Fprint(out, "\n"+config.VolumesHelp())
	fmt.Fprint(out, "\n"+config.PlatformHelp())
	fmt.Fprint(out, "\n"+config.RuntimesHelp())
	fmt.Fprint(out, "\nOptions:\n")
	fs.PrintDefaults()
}

// mode is the subcommand: the daemon, or one of the registry cache / DNS modes.
type mode struct {
	dns          bool   // dns: the DNS forwarder service (rfc GHA-018)
	dnsKey       string // dns-config -key: print one resolved value
	cache        bool   // registry-cache (alias gateway): the cache service, or a cache helper below
	storage      bool   // registry-cache-storage: root step creating/mounting the cache disk
	storageOwner string // -owner of registry-cache-storage
	cacheKey     string // registry-cache-config -key: print one resolved value
}

// parseMode strips the subcommand (and its own flags) from args.
//
//	runbox registry-cache [flags]              (alias: gateway)
//	runbox registry-cache-storage [-owner u]   ExecStartPre of the cache unit
//	runbox registry-cache-config -key k        one value for scripts, no secrets
func parseMode(args []string) (mode, []string) {
	m := mode{storageOwner: brand.RegistryCacheUser}
	if len(args) == 0 {
		return m, args
	}
	switch args[0] {
	case "registry-cache", "gateway":
		m.cache, args = true, args[1:]
	case "registry-cache-storage":
		m.cache, m.storage = true, true
		m.storageOwner, args = takeValue(args[1:], "-owner", m.storageOwner)
	case "dns":
		m.dns, args = true, args[1:]
	case "dns-config":
		m.dns = true
		m.dnsKey, args = takeValue(args[1:], "-key", "")
	}
	if len(args) > 0 && (args[0] == "registry-cache-config" || args[0] == "gateway-config") {
		m.cache = true
		m.cacheKey, args = takeValue(args[1:], "-key", "")
	}
	return m, args
}

// takeValue removes "<name> <value>" from args; def if absent.
func takeValue(args []string, name, def string) (string, []string) {
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == name && i+1 < len(args) {
			def = args[i+1]
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	return def, rest
}

func fatalConfig(err error) {
	fmt.Fprintln(os.Stderr, "config:", err)
	os.Exit(2)
}
