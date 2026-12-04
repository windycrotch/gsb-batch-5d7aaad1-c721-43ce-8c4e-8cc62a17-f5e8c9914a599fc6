package docker

import (
	"context"
	"testing"

	"github.com/docker/docker/api/types/container"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// The image a runner actually runs: reference, resolved ID, and the image's
// own version (0.21.1+ labels; release images before that only have the OCI
// labels; a local build of an old image has none).
func TestImageInfo(t *testing.T) {
	e, d := newFakeEngine(t)
	insp := func(labels map[string]string) container.InspectResponse {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{Image: "sha256:abc"},
			Config: &container.Config{Image: "ghcr.io/x/gha-runner:0.21.1", Labels: labels}}
	}
	e.onJSON("GET /containers/new/json", insp(map[string]string{LabelRunnerVersion: "0.21.1", LabelRunnerRevision: "a51c9cc",
		labelOCIVersion: "0.21.1", labelOCIRevision: "a51c9cc75f11"}))
	e.onJSON("GET /containers/old/json", insp(map[string]string{labelOCIVersion: "0.21.0", labelOCIRevision: "b50ba7c"}))
	e.onJSON("GET /containers/none/json", insp(nil))
	b := &Backend{name: SysboxName, docker: d}
	ctx := context.Background()
	for id, want := range map[string]runtime.ImageInfo{
		"new":  {Ref: "ghcr.io/x/gha-runner:0.21.1", ID: "sha256:abc", Version: "0.21.1", Revision: "a51c9cc"},
		"old":  {Ref: "ghcr.io/x/gha-runner:0.21.1", ID: "sha256:abc", Version: "0.21.0", Revision: "b50ba7c"},
		"none": {Ref: "ghcr.io/x/gha-runner:0.21.1", ID: "sha256:abc"},
	} {
		got, err := b.ImageInfo(ctx, runtime.Handle{ID: id})
		if err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", id, got, err, want)
		}
	}
	if _, err := b.ImageInfo(ctx, runtime.Handle{ID: "missing"}); err == nil {
		t.Fatal("unknown container")
	}
}
