package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheLibraryIsChosenNeverSearchedFor(t *testing.T) {
	exeDir, modDir, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	put := func(dir string) string {
		p := filepath.Join(dir, libName())
		if err := os.WriteFile(p, []byte("lib"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	put(cwd) // a planted library in the working directory is never a candidate
	t.Chdir(cwd)

	if _, err := chooseLibrary("", exeDir, modDir); err == nil || !strings.Contains(err.Error(), "beside the imece executable") {
		t.Fatalf("no library anywhere: %v", err)
	}
	mod := put(modDir)
	if got, err := chooseLibrary("", exeDir, modDir); err != nil || got != mod {
		t.Fatalf("the module's library: %q %v", got, err)
	}
	beside := put(exeDir)
	if got, err := chooseLibrary("", exeDir, modDir); err != nil || got != beside {
		t.Fatalf("the library beside the executable comes first: %q %v", got, err)
	}
	if got, err := chooseLibrary(mod, exeDir, modDir); err != nil || got != mod {
		t.Fatalf("STOOLAP_LIB comes first: %q %v", got, err)
	}
	if _, err := chooseLibrary(libName(), exeDir, modDir); err == nil {
		t.Fatal("a relative STOOLAP_LIB was taken")
	}
	if _, err := chooseLibrary("", "", ""); err == nil {
		t.Fatal("a -trimpath build with nothing beside it found a library")
	}
	if _, err := chooseLibrary("", "relative", ""); err == nil {
		t.Fatal("a relative directory was searched")
	}
}
