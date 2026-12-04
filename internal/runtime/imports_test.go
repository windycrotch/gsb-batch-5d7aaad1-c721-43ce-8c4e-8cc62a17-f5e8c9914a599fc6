package runtime

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDockerSDKOnlyInBackend: rfc GHA-022 - the Docker SDK (and engine
// types) is imported only by the Docker backend package, so the scaler,
// config, metrics and DNS see runners through runtime.Backend alone.
func TestDockerSDKOnlyInBackend(t *testing.T) {
	allowed := filepath.Join("internal", "runtime", "docker")
	root := filepath.Join("..", "..")
	seen := 0
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, im := range f.Imports {
				path, _ := strconv.Unquote(im.Path.Value)
				if !strings.HasPrefix(path, "github.com/docker/") && !strings.HasPrefix(path, "github.com/moby/") {
					continue
				}
				seen++
				if filepath.Dir(rel) != allowed {
					t.Errorf("%s imports %s: only %s may use the Docker SDK", rel, path, allowed)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen == 0 {
		t.Fatal("no Docker SDK import found at all: the guard is not looking at the tree")
	}
}
