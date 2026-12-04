package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Tree renders the resolved configuration as the effective tree consumers
// read and subscribe to (rfc GHA-029 §2): root-only keys at the top,
// every profile's effective values under profiles.<id>. Values are the
// option table's text form (as -print-config). A secret is never in the
// tree: it is replaced by a short hash, so a changed secret is still a
// changed key (the profile reconnects with it) without exposing it.
func (r *Resolved) Tree() map[string]any {
	t := map[string]any{"global": map[string]any{"minRunners": itoa(r.GlobalMin), "maxRunners": itoa(r.GlobalMax)}}
	if r.rootCfg != nil {
		for _, o := range options {
			if o.rootOnly && !o.cliOnlyKey { // config.*: the source, not the config (rfc GHA-029)
				setDotted(t, o.key, treeValue(o, r.rootCfg))
			}
		}
	}
	profiles := map[string]any{}
	for _, p := range r.Profiles {
		pt := map[string]any{}
		for _, o := range options {
			if !o.rootOnly {
				setDotted(pt, o.key, treeValue(o, p.Config))
			}
		}
		vols := map[string]any{}
		for n, v := range p.Volumes {
			e := map[string]any{"hostPath": v.HostPath, "mountPath": v.MountPath, "mode": v.Mode, "unsafe": boolText(v.Unsafe)}
			if len(v.Flags) > 0 {
				e["flags"] = strings.Join(v.Flags, ",")
			}
			if c := v.Source.Clone; c != nil { // rfc GHA-032
				w, _ := json.Marshal(c.Refresh)
				e["maxSize"] = v.MaxSize
				cl := map[string]any{"backend": c.Backend, "uri": c.URI, "maxSize": c.MaxSize, "refresh": string(w)}
				if c.Managed() {
					cl["image"] = map[string]any{"size": c.Image.Size, "file": c.ImageFile(), "preallocate": boolText(c.Image.Preallocate)}
				}
				e["source"] = map[string]any{"clone": cl}
			}
			vols[n] = e
		}
		pt["volumes"] = vols
		profiles[p.ID] = pt
	}
	t["profiles"] = profiles
	return t
}

func treeValue(o option, c *Config) string {
	v := o.get(c)
	if o.secret && v != "" {
		sum := sha256.Sum256([]byte(v))
		return "sha256:" + hex.EncodeToString(sum[:6])
	}
	return v
}

func setDotted(t map[string]any, key string, v any) {
	parts := strings.Split(key, ".")
	cur := t
	for _, p := range parts[:len(parts)-1] {
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = v
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// IsSecretKey reports whether an effective-tree key holds a secret hash
// (profiles.<id>.<key> or a root key), for masking in diffs.
func IsSecretKey(key string) bool {
	k := key
	if strings.HasPrefix(k, "profiles.") {
		if i := strings.Index(k[len("profiles."):], "."); i >= 0 {
			k = k[len("profiles.")+i+1:]
		}
	}
	o, ok := optionByKey(k)
	return ok && o.secret
}
