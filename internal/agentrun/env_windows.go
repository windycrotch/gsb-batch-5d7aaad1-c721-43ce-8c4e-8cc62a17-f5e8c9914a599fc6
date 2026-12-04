//go:build windows

package agentrun

import (
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// userPath is the PATH that a new process of the user gets now: the
// system's Path and the user's Path from the registry, then the folders of
// this process's PATH that are not in them. A process keeps the PATH it
// started with, and the app starts at logon (a scheduled task): an
// installer that adds its folder later (Claude Code's own: %USERPROFILE%\.local\bin;
// WinGet: %LOCALAPPDATA%\Microsoft\WinGet\Links; npm: %APPDATA%\npm)
// changes the registry only. "" when the registry cannot be read.
func userPath() string {
	keys := []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
		{registry.CURRENT_USER, `Environment`},
	}
	var parts []string
	for _, k := range keys {
		key, err := registry.OpenKey(k.root, k.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := key.GetStringValue("Path")
		key.Close()
		if err != nil || v == "" {
			continue
		}
		if x, err := registry.ExpandString(v); err == nil {
			v = x
		}
		parts = append(parts, v)
	}
	if len(parts) == 0 {
		return ""
	}
	return mergePath(strings.Join(parts, ";"), os.Getenv("PATH"), ";")
}
