package config

import (
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Deprecated config keys (see renames): accepted with a warning for a few
// releases, then removed (removed.go names the replacement).

var (
	deprecMu    sync.Mutex
	deprecNotes []string
)

func deprecated(format string, a ...any) {
	deprecMu.Lock()
	defer deprecMu.Unlock()
	n := fmt.Sprintf(format, a...)
	for _, x := range deprecNotes {
		if x == n {
			return
		}
	}
	deprecNotes = append(deprecNotes, n)
}

// Deprecations returns (and clears) the deprecation notes collected while
// loading, for the caller to log as warnings.
func Deprecations() []string {
	deprecMu.Lock()
	defer deprecMu.Unlock()
	out := deprecNotes
	deprecNotes = nil
	return out
}

// renames: deprecated config keys (dotted, as flags) -> their replacement.
// Accepted with a warning in YAML (root and aux profiles), flags
// (--<old>, --aux.<p>.<old>) and env (RUNBOX_<OLD>, ..._AUX_<P>_<OLD>);
// setting both the old and the new key is an error. A prefix entry (old
// ends with ".") renames a whole subtree.
var renames = []struct{ old, new, until string }{
	{"gateway.", "registryCache.", "0.7.0"},                             // 0.6.0
	{"runner.maxLifetime", "runner.timeouts.lifetime", "0.18.0"},        // rfc GHA-026
	{"runner.idleTimeout", "runner.timeouts.idle", "0.18.0"},            // rfc GHA-026
	{"runner.resources.maxWait", "runner.timeouts.admission", "0.18.0"}, // rfc GHA-026
}

// renameKey maps a dotted key to its replacement ("" = not deprecated).
func renameKey(key string) (string, string) {
	for _, r := range renames {
		if strings.HasSuffix(r.old, ".") && strings.HasPrefix(key, r.old) {
			return r.new + strings.TrimPrefix(key, r.old), r.until
		}
		if key == r.old {
			return r.new, r.until
		}
	}
	return "", ""
}

// renameDeprecatedYAML moves deprecated keys to their new place in the
// root and in every aux profile.
func renameDeprecatedYAML(b []byte, path string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return b, nil // the real decoder reports the error
	}
	root := doc.Content[0]
	changed, err := renameIn(root, path, "")
	if err != nil {
		return nil, err
	}
	err = eachAuxProfile(root, func(pm *yaml.Node, w string) error {
		c, err := renameIn(pm, path, w)
		changed = changed || c
		return err
	})
	if err != nil || !changed {
		return b, err
	}
	return yaml.Marshal(&doc)
}

// renameIn applies every rename to the profile mapping m.
func renameIn(m *yaml.Node, path, where string) (bool, error) {
	changed := false
	for _, r := range renames {
		oldP, newP := splitKey(r.old), splitKey(r.new)
		parent := lookup(m, oldP[:len(oldP)-1])
		if parent == nil {
			continue
		}
		k := indexOf(parent, oldP[len(oldP)-1])
		if k < 0 {
			continue
		}
		val := parent.Content[k+1]
		dst := lookup(m, newP[:len(newP)-1])
		if dst != nil && indexOf(dst, newP[len(newP)-1]) >= 0 {
			return false, fmt.Errorf("%s: both %s%s and %s%s set; keep only %s%s", path, where, strings.TrimSuffix(r.old, "."),
				where, strings.TrimSuffix(r.new, "."), where, strings.TrimSuffix(r.new, "."))
		}
		parent.Content = append(parent.Content[:k], parent.Content[k+2:]...)
		ensure(m, newP[:len(newP)-1]).Content = append(ensure(m, newP[:len(newP)-1]).Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: newP[len(newP)-1]}, val)
		deprecated("%s: %s%s is deprecated, use %s%s (accepted until %s)", path, where, strings.TrimSuffix(r.old, "."),
			where, strings.TrimSuffix(r.new, "."), r.until)
		changed = true
	}
	return changed, nil
}

// splitKey: "runner.timeouts.idle" -> [runner timeouts idle]; a prefix
// ("gateway.") is one segment.
func splitKey(k string) []string { return strings.Split(strings.TrimSuffix(k, "."), ".") }

// lookup walks mapping keys segs from m (nil if one is missing or not a
// mapping).
func lookup(m *yaml.Node, segs []string) *yaml.Node {
	for _, sg := range segs {
		i := indexOf(m, sg)
		if i < 0 || m.Content[i+1].Kind != yaml.MappingNode {
			return nil
		}
		m = m.Content[i+1]
	}
	return m
}

// ensure walks mapping keys, creating missing mappings.
func ensure(m *yaml.Node, segs []string) *yaml.Node {
	for _, sg := range segs {
		i := indexOf(m, sg)
		if i < 0 {
			m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: sg}, &yaml.Node{Kind: yaml.MappingNode})
			i = len(m.Content) - 2
		}
		m = m.Content[i+1]
	}
	return m
}

func indexOf(m *yaml.Node, key string) int {
	if m == nil || m.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// renameDeprecatedArgs maps deprecated flags (also --aux.<p>.<key>) to the
// new name.
func renameDeprecatedArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = a
		if a == "--" {
			copy(out[i:], args[i:])
			break
		}
		dash := a[:len(a)-len(strings.TrimLeft(a, "-"))]
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if dash == "" {
			continue
		}
		pre := ""
		if p, rest, ok := strings.Cut(strings.TrimPrefix(name, "aux."), "."); strings.HasPrefix(name, "aux.") && ok {
			pre, name = "aux."+p+".", rest
		}
		nk, _ := renameKey(name)
		if nk == "" {
			continue
		}
		out[i] = dash + pre + nk
		if hasVal {
			out[i] += "=" + val
		}
		deprecated("flag %s%s%s is deprecated, use %s%s%s", dash, pre, name, dash, pre, nk)
	}
	return out
}

// RenameDeprecatedArgs is renameDeprecatedArgs for cmd/runbox (before
// the flag set parses).
func RenameDeprecatedArgs(args []string) []string { return renameDeprecatedArgs(args) }

// deprecatedEnv: a lookup of a new key's env name also finds the
// deprecated name (the new one wins if both are set).
func deprecatedEnv(getenv func(string) (string, bool)) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if v, ok := getenv(name); ok {
			return v, ok
		}
		for _, r := range renames {
			newE, oldE := brand.EnvPrefix+envName(r.new), brand.EnvPrefix+envName(r.old)
			if strings.HasSuffix(r.old, ".") && strings.HasPrefix(name, newE) {
				old := oldE + strings.TrimPrefix(name, newE)
				if v, ok := getenv(old); ok {
					deprecated("env %s is deprecated, use %s", old, name)
					return v, ok
				}
			} else if name == newE {
				if v, ok := getenv(oldE); ok {
					deprecated("env %s is deprecated, use %s", oldE, name)
					return v, ok
				}
			}
		}
		return "", false
	}
}

// renameDeprecatedAuxEnv maps RUNBOX_AUX_<P>_<OLD> to the new name.
func renameDeprecatedAuxEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, auxEnvPrefix) {
			for _, r := range renames {
				oldE, newE := "_"+envName(r.old), "_"+envName(r.new)
				if strings.HasSuffix(r.old, ".") && strings.Contains(k, oldE) || strings.HasSuffix(k, oldE) {
					nk := strings.Replace(k, oldE, newE, 1)
					deprecated("env %s is deprecated, use %s", k, nk)
					kv = nk + "=" + v
					break
				}
			}
		}
		out = append(out, kv)
	}
	return out
}

// eachAuxProfile calls f for every profile mapping under aux: in m (a root
// mapping), with the key prefix "aux.<name>.".
func eachAuxProfile(m *yaml.Node, f func(profile *yaml.Node, where string) error) error {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if v := m.Content[i+1]; m.Content[i].Value == "aux" && v.Kind == yaml.MappingNode {
			for j := 0; j+1 < len(v.Content); j += 2 {
				if err := f(v.Content[j+1], "aux."+v.Content[j].Value+"."); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func hasKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return true
		}
	}
	return false
}
