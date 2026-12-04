package config

// Volume mount flags (rfc GHA-032 follow-up, owner 2026-11-20): how a
// volume is attached in the runner, the same for every source. mode (r, w,
// x) stays the short form for ro/noexec; flags add the rest. Restricting
// flags are always allowed; loosening ones lift a hardening default and
// need unsafe: true.

import (
	"fmt"
	"sort"
)

// MountFlags: the allowlist. true = restricting, false = loosening.
var MountFlags = map[string]bool{
	"ro": true, "noexec": true, "nosuid": true, "nodev": true,
	"suid": false, "dev": false,
}

// MountFlagNames lists the allowed flags, sorted (schema enum, help).
func MountFlagNames() []string {
	out := make([]string, 0, len(MountFlags))
	for f := range MountFlags {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

var flagOpposite = map[string]string{"suid": "nosuid", "nosuid": "suid", "dev": "nodev", "nodev": "dev"}

// validateFlags: known flags, no contradictions, loosening needs unsafe.
func validateFlags(key string, x Volume) []error {
	var errs []error
	seen := map[string]bool{}
	for _, f := range x.Flags {
		restricting, ok := MountFlags[f]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s.flags: %q is not one of %v", key, f, MountFlagNames()))
			continue
		case !restricting && !x.Unsafe:
			errs = append(errs, fmt.Errorf("%s.flags: %q lifts a hardening default; set %s.unsafe: true to allow it deliberately", key, f, key))
		case seen[flagOpposite[f]]:
			errs = append(errs, fmt.Errorf("%s.flags: %q contradicts %q", key, f, flagOpposite[f]))
		}
		seen[f] = true
	}
	return errs
}

// MountOpts is how a volume is mounted in the runner.
type MountOpts struct {
	ReadOnly, NoExec, NoSuid, NoDev bool
}

// Mount resolves a volume's mount options from mode, flags and the
// defaults: managed volumes (predefined, cloned) get nosuid,nodev unless
// flags lift them (unsafe); extra directory volumes get what mode and
// flags say.
func (x Volume) Mount(managed bool) (MountOpts, error) {
	perm, err := ParseMode(x.Mode)
	if err != nil {
		return MountOpts{}, err
	}
	o := MountOpts{ReadOnly: !perm.Write, NoExec: !perm.Exec, NoSuid: managed, NoDev: managed}
	for _, f := range x.Flags {
		switch f {
		case "ro":
			o.ReadOnly = true
		case "noexec":
			o.NoExec = true
		case "nosuid":
			o.NoSuid = true
		case "nodev":
			o.NoDev = true
		case "suid":
			o.NoSuid = false
		case "dev":
			o.NoDev = false
		}
	}
	return o, nil
}
