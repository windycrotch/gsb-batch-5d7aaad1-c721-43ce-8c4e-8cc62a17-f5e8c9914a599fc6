package docker

import (
	"context"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// OCI version labels: images from before 0.21.1 have only these.
const (
	labelOCIVersion  = "org.opencontainers.image.version"
	labelOCIRevision = "org.opencontainers.image.revision"
)

// ImageInfo implements runtime.ImageInspector: the container's image
// reference and ID, and the image's version labels. Images from before
// 0.21.1 have only the OCI labels of a release build (or none).
func (d *Docker) ImageInfo(ctx context.Context, id string) (runtime.ImageInfo, error) {
	c, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		return runtime.ImageInfo{}, err
	}
	out := runtime.ImageInfo{ID: c.Image}
	var labels map[string]string
	if c.Config != nil {
		out.Ref, labels = c.Config.Image, c.Config.Labels
	}
	out.Version = first(labels, LabelRunnerVersion, legacyKey(LabelRunnerVersion), labelOCIVersion)
	out.Revision = first(labels, LabelRunnerRevision, legacyKey(LabelRunnerRevision), labelOCIRevision)
	return out, nil
}

// first: the first non-empty label of keys.
func first(labels map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return ""
}
