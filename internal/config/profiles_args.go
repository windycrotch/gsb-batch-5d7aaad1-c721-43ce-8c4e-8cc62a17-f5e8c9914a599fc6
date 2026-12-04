// Aux and root-volume overrides from CLI flags and the environment.
package config

import (
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"sort"
	"strings"
)

func parseAuxKey(s string) (profile, key string, err error) {
	rest, ok := strings.CutPrefix(s, "aux.")
	if !ok {
		return "", "", fmt.Errorf("%q: not an aux key", s)
	}
	profile, key, ok = strings.Cut(rest, ".")
	if !ok || key == "" {
		return "", "", fmt.Errorf("%q: want aux.<profile>.<key>", s)
	}
	if err := checkProfileName(profile); err != nil {
		return "", "", err
	}
	if n, f, ok := parseVolumeKey(key); ok {
		if err := (&VolumesConfig{}).setVolumeField(n, f, probeValue(f)); err != nil {
			return "", "", fmt.Errorf("%q: %w", s, err)
		}
		return profile, key, nil
	}
	o, ok := optionByKey(key)
	if !ok {
		return "", "", fmt.Errorf("%q: unknown option %q", s, key)
	}
	if o.rootOnly {
		return "", "", fmt.Errorf("%q: %s is global and can only be set at the root", s, key)
	}
	return profile, key, nil
}

// ExtractAuxArgs pulls --aux.<profile>.<key> value (or =value) out of args and
// returns the remaining args for the regular flag parser.
func ExtractAuxArgs(args []string) ([]string, []AuxOverride, error) {
	var rest []string
	var out []AuxOverride
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name := strings.TrimLeft(a, "-")
		if !strings.HasPrefix(a, "-") || !strings.HasPrefix(name, "aux.") {
			rest = append(rest, a)
			continue
		}
		name, val, hasVal := strings.Cut(name, "=")
		if !hasVal {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag -%s needs a value", name)
			}
			i++
			val = args[i]
		}
		p, k, err := parseAuxKey(name)
		if err != nil {
			return nil, nil, fmt.Errorf("flag: %w", err)
		}
		out = append(out, AuxOverride{Profile: p, Key: k, Value: val, Source: "flag --" + name})
	}
	return rest, out, nil
}

// probeValue is a syntactically valid value used to validate a key early.
func probeValue(field string) string {
	switch field {
	case "mode":
		return "r"
	case "unsafe":
		return "false"
	}
	return "/x"
}

// RootVolumeArgs pulls --volumes.<name>.<field> value out of args (root level).
func RootVolumeArgs(args []string) ([]string, []AuxOverride, error) {
	var rest []string
	var out []AuxOverride
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name := strings.TrimLeft(a, "-")
		if !strings.HasPrefix(a, "-") || !strings.HasPrefix(name, "volumes.") {
			rest = append(rest, a)
			continue
		}
		name, val, hasVal := strings.Cut(name, "=")
		if !hasVal {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag -%s needs a value", name)
			}
			i++
			val = args[i]
		}
		n, f, ok := parseVolumeKey(name)
		if !ok {
			return nil, nil, fmt.Errorf("flag -%s: want --volumes.<name>.<field>", name)
		}
		if err := (&VolumesConfig{}).setVolumeField(n, f, probeValue(f)); err != nil {
			return nil, nil, fmt.Errorf("flag -%s: %w", name, err)
		}
		out = append(out, AuxOverride{Profile: DefaultProfile, Key: name, Value: val, Source: "flag --" + name})
	}
	return rest, out, nil
}

// RootVolumeEnv parses RUNBOX_VOLUMES_<NAME>_<FIELD> (and the 1.x legacy
// GHA_SCALESET_VOLUMES_...).
func RootVolumeEnv(environ []string) ([]AuxOverride, error) {
	environ = legacyEnviron(environ)
	const prefix = brand.EnvPrefix + "VOLUMES_"
	var out []AuxOverride
	var errs []error
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		n, f, ok := parseEnvVolume(rest)
		if !ok {
			errs = append(errs, fmt.Errorf("%s: want %s<NAME>_<HOSTPATH|MOUNTPATH|MODE|UNSAFE>", k, prefix))
			continue
		}
		out = append(out, AuxOverride{Profile: DefaultProfile, Key: "volumes." + n + "." + f, Value: v, Source: "env " + k})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out, errors.Join(errs...)
}

// ApplyRootVolumes applies root-level volume overrides (env first, then flags).
func ApplyRootVolumes(c *Config, env, flags []AuxOverride) error {
	if err := applyOverrides(c, DefaultProfile, env); err != nil {
		return err
	}
	return applyOverrides(c, DefaultProfile, flags)
}

// AuxEnv parses RUNBOX_AUX_<PROFILE>_<KEY>=value entries ("_" in the
// profile part stands for "-"; GHA_SCALESET_AUX_... too in 1.x). The longest
// matching option suffix wins.
func AuxEnv(environ []string) ([]AuxOverride, error) {
	if err := checkRemovedEnv(environ); err != nil {
		return nil, err
	}
	environ = renameDeprecatedAuxEnv(legacyEnviron(environ))
	var out []AuxOverride
	var errs []error
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(k, auxEnvPrefix)
		if !ok {
			continue
		}
		ov, err := auxEnvOverride(k, rest)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ov.Value = v
		out = append(out, ov)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out, errors.Join(errs...)
}

const auxEnvPrefix = brand.EnvPrefix + "AUX_"

// auxEnvOverride parses <PROFILE>_<KEY> (rest of k after the prefix): the
// longest matching option suffix wins, else <PROFILE>_VOLUMES_<NAME>_<FIELD>.
func auxEnvOverride(k, rest string) (AuxOverride, error) {
	best, bestLen := longestEnvSuffix(rest)
	if pi := strings.Index(rest, "_VOLUMES_"); bestLen == 0 && pi > 0 {
		if n, f, ok := parseEnvVolume(rest[pi+len("_VOLUMES_"):]); ok {
			return auxEnvEntry(k, rest[:pi], "volumes."+n+"."+f)
		}
	}
	if bestLen == 0 {
		return AuxOverride{}, fmt.Errorf("%s: no known option suffix (want %s<PROFILE>_<KEY>)", k, auxEnvPrefix)
	}
	return auxEnvEntry(k, rest[:len(rest)-bestLen], best.key)
}

func longestEnvSuffix(rest string) (option, int) {
	var best option
	bestLen := 0
	for _, o := range options {
		suf := "_" + envSuffix(o.key)
		if !o.rootOnly && strings.HasSuffix(rest, suf) && len(rest) > len(suf) && len(suf) > bestLen {
			best, bestLen = o, len(suf)
		}
	}
	return best, bestLen
}

func auxEnvEntry(k, envProfile, key string) (AuxOverride, error) {
	p := strings.ToLower(strings.ReplaceAll(envProfile, "_", "-"))
	if err := checkProfileName(p); err != nil {
		return AuxOverride{}, fmt.Errorf("%s: %w", k, err)
	}
	return AuxOverride{Profile: p, Key: key, Source: "env " + k}, nil
}
