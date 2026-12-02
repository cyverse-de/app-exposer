// Package images pins container image references to digests, which Substrate
// requires because changing an image invalidates an actor's snapshots.
package images

import (
	"context"
	"fmt"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// resolveTimeout bounds one registry lookup.
const resolveTimeout = 30 * time.Second

// Pin returns ref pinned to the digest its tag currently names. A reference
// that already has a digest is returned unchanged. Registry credentials come
// from the default keychain, i.e. the Docker config at $DOCKER_CONFIG.
func Pin(ctx context.Context, ref string) (string, error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return "", fmt.Errorf("parsing image reference %q: %w", ref, err)
	}
	if d, ok := parsed.(name.Digest); ok {
		return d.String(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	desc, err := remote.Head(parsed, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return "", fmt.Errorf("resolving image %s; the tag may not exist, or the operator may lack registry credentials: %w", ref, err)
	}
	return parsed.Context().Digest(desc.Digest.String()).String(), nil
}
