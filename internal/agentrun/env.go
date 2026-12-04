package agentrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// agentEnv is the environment of the agent: this process's, with the user's
// PATH as it is now (userPath). An app started from the Dock, Finder or a
// LaunchAgent gets a short PATH (/usr/bin:/bin:...), without the tools a task
// needs (go, node, git from Homebrew); on Windows the app keeps the PATH it
// had when it started, without a tool installed after that (Claude Code
// after imece). Variables that tell Claude Code it runs inside another
// Claude Code are left out.
func agentEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "CLAUDECODE" || k == "CLAUDE_CODE_ENTRYPOINT" {
			continue
		}
		env = append(env, kv)
	}
	if p := userPath(); p != "" {
		env = setEnv(env, "PATH", p)
	}
	return env
}

func setEnv(env []string, key, value string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != key {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+value)
}

func getEnv(env []string, key string) string {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v
		}
	}
	return ""
}

// mergePath gives the folders of fresh, then those of old that are not in
// fresh; sep divides the folders. Folders are compared with case ignored and
// without a last separator (Windows paths).
func mergePath(fresh, old, sep string) string {
	key := func(dir string) string { return strings.ToLower(strings.TrimRight(dir, `/\`)) }
	seen := map[string]bool{}
	var out []string
	for _, dir := range append(strings.Split(fresh, sep), strings.Split(old, sep)...) {
		if dir == "" || seen[key(dir)] {
			continue
		}
		seen[key(dir)] = true
		out = append(out, dir)
	}
	return strings.Join(out, sep)
}

// findCommand gives the command of an agent (what, for messages; name, its
// usual command): given, a path or a name on the PATH of env; else name on
// that PATH; else the first of usual that is there.
func findCommand(what, name, given string, env []string, usual []string) (string, error) {
	if given != "" {
		if strings.ContainsAny(given, `/\`) {
			if isExec(given) {
				return given, nil
			}
			return "", errors.New(what + " is not at " + given)
		}
		if p := lookIn(given, getEnv(env, "PATH")); p != "" {
			return p, nil
		}
		return "", errors.New(what + " (" + given + ") is not on the PATH")
	}
	if p := lookIn(name, getEnv(env, "PATH")); p != "" {
		return p, nil
	}
	for _, p := range usual {
		if p = execAt(p); p != "" {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s (%s) is not installed, or not on the PATH; install it, or give the path of its command", what, name)
}

// usualCommands are the places where installers put the command name in the
// user's home: ~/.local/bin (Claude Code's own installer, on every system),
// and on Windows the links of WinGet's packages and the folder of npm's
// global commands.
func usualCommands(name string) []string {
	var out []string
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin", name))
	}
	if runtime.GOOS == "windows" {
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			out = append(out, filepath.Join(local, "Microsoft", "WinGet", "Links", name))
		}
		if appData := os.Getenv("APPDATA"); appData != "" {
			out = append(out, filepath.Join(appData, "npm", name))
		}
	}
	return out
}

// wingetPackage gives the command file (with its extension) in the folder of
// the WinGet package id, as WinGet installs it for the user
// (%LOCALAPPDATA%\Microsoft\WinGet\Packages\<id>_<source>\<file>); nil
// when it is not there or not on Windows.
func wingetPackage(id, file string) []string {
	local := os.Getenv("LOCALAPPDATA")
	if runtime.GOOS != "windows" || local == "" {
		return nil
	}
	found, _ := filepath.Glob(filepath.Join(local, "Microsoft", "WinGet", "Packages", id+"_*", file))
	return found
}

// lookIn finds name in the folders of path.
func lookIn(name, path string) string {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		if p := execAt(filepath.Join(dir, name)); p != "" {
			return p
		}
	}
	return ""
}

// execAt gives the command at p: p itself, or on Windows p with the
// extension of a command (claude.exe, codex.cmd); "" if there is none.
func execAt(p string) string {
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = []string{".exe", ".cmd", ".bat", ""}
	}
	for _, ext := range exts {
		if isExec(p + ext) {
			return p + ext
		}
	}
	return ""
}

func isExec(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || st.Mode()&0o111 != 0
}
