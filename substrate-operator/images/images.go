// Package images resolves container images for actor templates: it pins
// references to digests, which Substrate requires because changing an image
// invalidates an actor's snapshots, and reads the settings Substrate takes
// from the image itself.
package images

import (
	"context"
	"fmt"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// resolveTimeout bounds one image's registry lookups.
const resolveTimeout = 30 * time.Second

// Image is a resolved image.
type Image struct {
	// Ref is the reference pinned to the digest its tag named when resolved.
	Ref string
	// WorkingDir is the image's WORKDIR, where Substrate starts its process;
	// empty when the image sets none.
	WorkingDir string
}

// Resolve pins ref to a digest and reads its config. A reference that
// already has a digest keeps it. For a multi-platform image, the config is
// linux/amd64's. Registry credentials come from the default keychain, i.e.
// the Docker config at $DOCKER_CONFIG.
func Resolve(ctx context.Context, ref string) (Image, error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return Image{}, fmt.Errorf("parsing image reference %q: %w", ref, err)
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	desc, err := remote.Get(parsed, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return Image{}, fmt.Errorf("resolving image %s; the tag may not exist, or the operator may lack registry credentials: %w", ref, err)
	}
	img, err := desc.Image()
	if err != nil {
		return Image{}, fmt.Errorf("reading image %s; it may have no linux/amd64 variant: %w", ref, err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return Image{}, fmt.Errorf("reading the config of image %s: %w", ref, err)
	}
	return Image{
		Ref:        parsed.Context().Digest(desc.Digest.String()).String(),
		WorkingDir: cfg.Config.WorkingDir,
	}, nil
}
