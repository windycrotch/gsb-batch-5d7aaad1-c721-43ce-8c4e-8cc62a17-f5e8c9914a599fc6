// Overlaying a profile's YAML onto a copy of the root (nulls reset to defaults).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// overlayNode applies one aux YAML mapping onto a profile config. Only keys
// present in the node change (so `minRunners: 0` and `labels: []` override).
func overlayNode(c *Config, n *yaml.Node) error {
	if n.Kind == 0 { // aux: {name: } with nothing under it
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return errors.New("must be a mapping")
	}
	if err := checkRootOnly(n, "", rootOnlyKeys()); err != nil {
		return err
	}
	// Explicit null (`key: ~` / `key: null`) means "do not inherit": reset that
	// key to its zero value. yaml.v3 alone would leave the inherited value in
	// place, so e.g. `app: ~` (switch a profile from the root's App to a token)
	// would silently keep the App.
	if err := clearNulls(c, n); err != nil {
		return err
	}
	b, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	return dec.Decode(c)
}

// clearNulls zeroes the fields of c addressed by null values in n (recursively
// through mappings) and removes those entries from n, so the subsequent decode
// doesn't see them. Supported at every level: `app: ~`, `app: {privateKeyFile: ~}`,
// `labels: ~`, `volumes: {x: ~}` (drops an inherited volume), `runner: ~`.
func clearNulls(c *Config, n *yaml.Node) error {
	var walk func(path []string, m *yaml.Node) error
	walk = func(path []string, m *yaml.Node) error {
		kept := m.Content[:0]
		for i := 0; i+1 < len(m.Content); i += 2 {
			k, v := m.Content[i], m.Content[i+1]
			p := append(append([]string{}, path...), k.Value)
			if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
				if err := zeroPath(c, p); err != nil {
					return err
				}
				continue
			}
			if v.Kind == yaml.MappingNode {
				if err := walk(p, v); err != nil {
					return err
				}
			}
			kept = append(kept, k, v)
		}
		m.Content = kept
		return nil
	}
	return walk(nil, n)
}

// zeroPath resets the config field at a YAML key path to its zero value.
func zeroPath(c *Config, path []string) error {
	key := strings.Join(path, ".")
	if reset, ok := sectionResets[key]; ok {
		reset(c)
		return nil
	}
	if len(path) >= 2 && path[0] == "volumes" {
		return zeroVolume(c, path[1:])
	}
	o, ok := optionByKey(key)
	if !ok {
		return fmt.Errorf("%s: unknown key", key)
	}
	if o.rootOnly {
		return fmt.Errorf("%s is global and can only be set at the root", key)
	}
	return o.set(c, zeroValue(o))
}

// sectionResets: `<section>: ~` in a profile resets the whole section.
var sectionResets = map[string]func(*Config){
	"app":     func(c *Config) { c.App = AppConfig{} },
	"runner":  func(c *Config) { c.Run = RunnerConfig{} },
	"volumes": func(c *Config) { c.Volumes = VolumesConfig{} },
}

// volumeFieldResets: `volumes.<name>.<field>: ~`; defaults (mountPath,
// mode) are re-applied by finalize.
var volumeFieldResets = map[string]func(*Volume){
	"hostPath":  func(v *Volume) { v.HostPath = "" },
	"mountPath": func(v *Volume) { v.MountPath = "" },
	"mode":      func(v *Volume) { v.Mode = "" },
	"unsafe":    func(v *Volume) { v.Unsafe = false },
}

// zeroVolume: volumes.<name>: ~ drops the volume, volumes.<name>.<field>: ~
// resets one field.
func zeroVolume(c *Config, path []string) error {
	if len(path) == 1 {
		delete(c.Volumes, path[0])
		return nil
	}
	x, ok := c.Volumes[path[0]]
	if !ok || len(path) != 2 {
		return nil
	}
	reset, known := volumeFieldResets[path[1]]
	if !known {
		return fmt.Errorf("volumes.%s: unknown field %q", path[0], path[1])
	}
	reset(&x)
	c.Volumes[path[0]] = x
	return nil
}

func zeroValue(o option) string {
	switch o.kind {
	case kInt, kNumber:
		return "0"
	case kDuration:
		return "0s"
	case kBool:
		return "false"
	}
	return "" // strings; lists: "" clears
}

func applyOverrides(c *Config, profile string, ovs []AuxOverride) error {
	for _, o := range ovs {
		if o.Profile != profile {
			continue
		}
		if n, f, ok := parseVolumeKey(o.Key); ok {
			if err := c.Volumes.setVolumeField(n, f, o.Value); err != nil {
				return fmt.Errorf("%s: %w", o.Source, err)
			}
			continue
		}
		opt, _ := optionByKey(o.Key)
		if err := opt.set(c, o.Value); err != nil {
			return fmt.Errorf("%s: %w", o.Source, err)
		}
	}
	return nil
}
