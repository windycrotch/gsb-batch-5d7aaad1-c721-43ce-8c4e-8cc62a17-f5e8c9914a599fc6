package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/bigbadbyte/runbox/internal/configuration"
	_ "github.com/bigbadbyte/runbox/internal/configuration/git" // source type "git"

	"github.com/bigbadbyte/runbox/internal/config"
)

// The document source of the process that owns it (rfc GHA-029 §1):
//
//   - config.src.type set (git): a ManagedSource (its url/ref/path may be
//     moved by the fetched document within config.src.origins, after a
//     trial fetch; secret and origins never from it), mirrored to -config
//     (atomic 0600 + -config.src), with the mirror as fallback when the
//     remote is unreachable;
//   - else: the -config file itself (local edits reload too).

// srcKey: where a fetched document may update the source settings. The
// document can't set config.* (refused by the loader), so in practice
// only the bootstrap settings apply; kept for CFG-001 parity.
const srcKey = "config.src"

// ownedDocSource builds the owner's document source.
func ownedDocSource(cs config.ConfigSource, cfgPath string, log *slog.Logger) (configuration.Source, *configuration.ManagedSource, error) {
	s := cs.Src
	if s.Type == "" {
		return fileSource(cfgPath), nil, nil
	}
	if err := cs.ValidateSource(); err != nil {
		return nil, nil, err
	}
	if cfgPath == "" {
		return nil, nil, errors.New("config.src needs -config: the fetched document is mirrored there (start fallback)")
	}
	secret, err := srcSecret(s)
	if err != nil {
		return nil, nil, err
	}
	origins, err := configuration.NewOrigins(s.Origins, s.URL)
	if err != nil {
		return nil, nil, err
	}
	boot := map[string]any{"url": s.URL, "ref": s.Ref, "path": s.Path, "identity": s.Identity, "knownHosts": s.KnownHosts}
	ms := &configuration.ManagedSource{Type: s.Type, Key: srcKey, Bootstrap: boot, Secret: secret, Origins: origins, Log: log}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return nil, nil, fmt.Errorf("config.src: mirror dir: %w", err)
	}
	return &configuration.Mirror{Source: ms, Path: cfgPath, FallbackOnError: true}, ms, nil
}

// srcSecret: the token / key from secretFile or env (never a document).
func srcSecret(s config.SrcConfig) (any, error) {
	if s.SecretFile == "" {
		if s.Secret == "" {
			return nil, nil // public repository
		}
		return s.Secret, nil
	}
	b, err := config.ReadFile(s.SecretFile)
	if err != nil {
		return nil, fmt.Errorf("config.src.secretFile: %w", err)
	}
	return string(b), nil
}

// fetchAtStart (phase 1 bootstrap): with config.src, fetch the document
// once before the config is resolved, so -config holds it. Unreachable
// source: an existing -config (the last good mirror) is used with a WARN;
// without one, the start fails.
func fetchAtStart(ctx context.Context, cs config.ConfigSource, cfgPath string, log *slog.Logger) error {
	if cs.Src.Type == "" {
		return nil
	}
	src, _, err := ownedDocSource(cs, cfgPath, log)
	if err != nil {
		return err
	}
	fctx, cancel := context.WithTimeout(ctx, timeoutOr(cs))
	defer cancel()
	_, ver, err := src.Fetch(fctx)
	if err == nil {
		log.Info("config fetched", "source", src.Name(), "version", ver, "written", cfgPath)
		return nil
	}
	if _, statErr := os.Stat(cfgPath); statErr == nil {
		log.Warn("config source unreachable; starting with the last fetched config", "source", src.Name(), "err", err, "using", cfgPath)
		return nil
	}
	return fmt.Errorf("config source %s: %w (and no earlier copy at %s)", src.Name(), err, cfgPath)
}

func timeoutOr(cs config.ConfigSource) time.Duration {
	if cs.Timeout.Duration > 0 {
		return cs.Timeout.Duration
	}
	return 30 * time.Second
}
