package main

import (
	"os"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/privdrop"
)

// loadConfig resolves the full configuration: defaults < file < env < flags
// for the root, then every aux profile. args are the remaining command-line
// arguments after the subcommand (parsed into f). withoutSecrets: registry
// cache modes never read the GitHub App key.
func loadConfig(fsParse func([]string) error, f *cliFlags, args []string, withoutSecrets bool) (*config.Resolved, error) {
	return loadWith(fsParse, f, args, withoutSecrets, nil)
}

// loadDocConfig resolves like loadConfig but takes the config document
// itself instead of reading -config (config reload, rfc GHA-029).
func loadDocConfig(fsParse func([]string) error, f *cliFlags, args []string, doc []byte) (*config.Resolved, error) {
	if doc == nil {
		doc = []byte{}
	}
	return loadWith(fsParse, f, args, false, doc)
}

// loadWith: doc nil = read -config; else use doc as its content.
func loadWith(fsParse func([]string) error, f *cliFlags, args []string, withoutSecrets bool, doc []byte) (*config.Resolved, error) {
	args = config.RenameDeprecatedArgs(args)
	if err := config.CheckRemovedArgs(args); err != nil {
		return nil, err
	}
	args, auxFlags, err := config.ExtractAuxArgs(args)
	if err != nil {
		return nil, err
	}
	args, volFlags, err := config.RootVolumeArgs(args)
	if err != nil {
		return nil, err
	}
	_ = fsParse(args)
	if *f.showVersion || *f.printSchema {
		return nil, nil // handled by the caller before any config is read
	}
	cfg, err := loadRoot(f, volFlags, doc)
	if err != nil {
		return nil, err
	}
	auxEnv, err := config.AuxEnv(os.Environ())
	if err != nil {
		return nil, err
	}
	if withoutSecrets {
		return config.ResolveWithoutSecrets(cfg, auxEnv, auxFlags)
	}
	return config.Resolve(cfg, auxEnv, auxFlags)
}

// loadRoot: the root profile from file, env, flags and root volume overrides.
func loadRoot(f *cliFlags, volFlags []config.AuxOverride, doc []byte) (*config.Config, error) {
	if privdrop.IsChild() && config.Handed == nil {
		config.Handed = privdrop.TakeHandoff()
	}
	cfg := config.Default()
	switch {
	case doc != nil:
		if err := config.LoadBytes(cfg, doc, "config"); err != nil {
			return nil, err
		}
	case *f.cfgPath != "":
		if err := config.LoadFile(cfg, *f.cfgPath); err != nil {
			return nil, err
		}
	}
	if err := config.ApplyEnv(cfg, os.LookupEnv); err != nil {
		return nil, err
	}
	if err := f.apply(cfg); err != nil {
		return nil, err
	}
	volEnv, err := config.RootVolumeEnv(os.Environ())
	if err != nil {
		return nil, err
	}
	return cfg, config.ApplyRootVolumes(cfg, volEnv, volFlags)
}
