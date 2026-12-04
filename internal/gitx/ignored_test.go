package gitx

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestIgnoredListsWhatBothClonesIgnore(t *testing.T) {
	mk := func(dir, ignore string, files ...string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := (cmd{dir: dir}).git("init", "--quiet", dir); err != nil {
			t.Fatal(err)
		}
		files = append(files, ".gitignore")
		for _, f := range files {
			p := filepath.Join(dir, f)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			body := []byte("x")
			if f == ".gitignore" {
				body = []byte(ignore)
			}
			if err := os.WriteFile(p, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	root := t.TempDir()
	src := mk(filepath.Join(root, "src"), "/Library/\n*.log\nbuild/\n",
		"Library/a/b", "x.log", "sub/build/o", "new.txt")
	// The new clone no longer ignores *.log: x.log would be committed there.
	dest := mk(filepath.Join(root, "dest"), "/Library/\nbuild/\n")

	got, err := Ignored(src, dest)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"Library/", "sub/build/"}; !slices.Equal(got, want) {
		t.Fatalf("ignored: %q, want %q", got, want)
	}

	none := mk(filepath.Join(root, "none"), "")
	if got, err := Ignored(src, none); err != nil || len(got) != 0 {
		t.Fatalf("with a clone that ignores nothing: %q %v", got, err)
	}
}
