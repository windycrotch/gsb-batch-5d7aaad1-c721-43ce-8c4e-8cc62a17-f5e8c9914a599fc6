package config

import (
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"strings"

	"gopkg.in/yaml.v3"
)

// Removed keys (0.11.0, rfc GHA-011): the per-runner limits moved under
// runner.resources.max. They are rejected everywhere (YAML, flags, env)
// with the replacement named, instead of the generic "unknown key".
var removedRunnerKeys = map[string]string{
	"cpus":        "runner.resources.max.cpus",
	"memoryMB":    "runner.resources.max.memoryMB",
	"pidsLimit":   "runner.resources.max.pids",
	"diskMB":      "runner.resources.max.diskMB",
	"ioReadMBps":  "runner.resources.max.ioReadMBps",
	"ioWriteMBps": "runner.resources.max.ioWriteMBps",
	"ioWeight":    "runner.resources.min.cpus (io.weight now follows the CPU guarantee)",
}

// checkRemovedYAML rejects removed keys under runner: (root and aux profiles).
func checkRemovedYAML(b []byte, path string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil // the real decoder reports it
	}
	root := doc.Content[0]
	errs := removedUnderRunner(root, "")
	_ = eachAuxProfile(root, func(pm *yaml.Node, where string) error {
		errs = append(errs, removedUnderRunner(pm, where)...)
		return nil
	})
	if len(errs) > 0 {
		return fmt.Errorf("%s:\n  %s", path, strings.Join(errs, "\n  "))
	}
	return nil
}

// removedUnderRunner lists removed keys in m's runner: mapping.
func removedUnderRunner(m *yaml.Node, where string) []string {
	var errs []string
	for i := 0; i+1 < len(m.Content); i += 2 {
		v := m.Content[i+1]
		if m.Content[i].Value != "runner" || v.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(v.Content); j += 2 {
			if repl, gone := removedRunnerKeys[v.Content[j].Value]; gone {
				errs = append(errs, fmt.Sprintf("line %d: %srunner.%s was removed in 0.11.0, use %s%s",
					v.Content[j].Line, where, v.Content[j].Value, where, repl))
			}
		}
	}
	return errs
}

// checkRemovedArgs rejects --runner.<old> and --aux.<p>.runner.<old>.
func checkRemovedArgs(args []string) error {
	for _, a := range args {
		if a == "--" {
			break
		}
		name := strings.TrimLeft(a, "-")
		if name == a {
			continue
		}
		name, _, _ = strings.Cut(name, "=")
		where := ""
		if strings.HasPrefix(name, "aux.") {
			p, rest, ok := strings.Cut(strings.TrimPrefix(name, "aux."), ".")
			if !ok {
				continue
			}
			where, name = "aux."+p+".", rest
		}
		if k, ok := strings.CutPrefix(name, "runner."); ok {
			if _, gone := removedRunnerKeys[k]; gone {
				return fmt.Errorf("flag --%srunner.%s was removed in 0.11.0, use --%s%s", where, k, where, removedRunnerKeys[k])
			}
		}
	}
	return nil
}

// CheckRemovedArgs is checkRemovedArgs for cmd/runbox (before parsing).
func CheckRemovedArgs(args []string) error { return checkRemovedArgs(args) }

// checkRemovedEnv rejects <P>RUNNER_<OLD> and <P>AUX_<X>_RUNNER_<OLD> for
// both env prefixes (RUNBOX_, GHA_SCALESET_), naming the replacement under
// the prefix the variable used.
func checkRemovedEnv(environ []string) error {
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		for _, pre := range []string{brand.EnvPrefix, brand.LegacyEnvPrefix} {
			if err := removedEnvKey(k, pre); err != nil {
				return err
			}
		}
	}
	return nil
}

func removedEnvKey(k, pre string) error {
	if !strings.HasPrefix(k, pre) {
		return nil
	}
	for old, repl := range removedRunnerKeys {
		suffix := "RUNNER_" + strings.ToUpper(old)
		if k == pre+suffix || (strings.HasPrefix(k, pre+"AUX_") && strings.HasSuffix(k, "_"+suffix)) {
			return fmt.Errorf("env %s: runner.%s was removed in 0.11.0, use %s (env %s)", k, old, repl,
				strings.Replace(k, suffix, envName(strings.Fields(repl)[0]), 1))
		}
	}
	return nil
}

// envName: runner.resources.max.cpus -> RUNNER_RESOURCES_MAX_CPUS.
func envName(key string) string { return strings.ToUpper(strings.ReplaceAll(key, ".", "_")) }
