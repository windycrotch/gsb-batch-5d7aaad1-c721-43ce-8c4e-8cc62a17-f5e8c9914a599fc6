package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// Stoolap's driver loads a native library at the first Open. Left alone it
// looks in the working directory first, so running imece in a directory that
// holds a planted libstoolap would load it. imece chooses the file itself and
// passes it in STOOLAP_LIB, which the driver takes before any search:
//
//  1. STOOLAP_LIB when it is already set (it must be an absolute path);
//  2. the library beside the imece executable (how a release is shipped);
//  3. the library in the stoolap module this binary was built from (go build
//     and go test on a developer's machine; empty in a -trimpath build).
//
// Nothing else, so a missing library is an error and never a search.

var (
	libOnce sync.Once
	libErr  error
)

// useLibrary sets STOOLAP_LIB once per process.
func useLibrary() error {
	libOnce.Do(func() {
		exeDir := ""
		if exe, err := os.Executable(); err == nil {
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				exeDir = filepath.Dir(real)
			}
		}
		var path string
		path, libErr = chooseLibrary(os.Getenv("STOOLAP_LIB"), exeDir, moduleLibDir())
		if libErr == nil {
			libErr = os.Setenv("STOOLAP_LIB", path)
		}
	})
	return libErr
}

// libName is the library's file name on this system.
func libName() string {
	switch runtime.GOOS {
	case "darwin":
		return "libstoolap.dylib"
	case "windows":
		return "stoolap.dll"
	}
	return "libstoolap.so"
}

// chooseLibrary picks the library file; see the order above.
func chooseLibrary(fromEnv, exeDir, moduleDir string) (string, error) {
	if fromEnv != "" {
		if !filepath.IsAbs(fromEnv) {
			return "", fmt.Errorf("store: STOOLAP_LIB must be an absolute path, got %q", fromEnv)
		}
		if _, err := os.Stat(fromEnv); err != nil {
			return "", fmt.Errorf("store: STOOLAP_LIB: %w", err)
		}
		return fromEnv, nil
	}
	var tried []string
	for _, dir := range []string{exeDir, moduleDir} {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, libName())
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
		tried = append(tried, p)
	}
	if len(tried) == 0 {
		return "", errors.New("store: cannot find " + libName() + ": keep it beside the imece executable or set STOOLAP_LIB")
	}
	return "", fmt.Errorf("store: %s not found (looked at %q): keep it beside the imece executable or set STOOLAP_LIB", libName(), tried)
}
