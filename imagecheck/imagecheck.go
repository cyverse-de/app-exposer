// Package imagecheck checks container images when a tool is integrated, so
// problems surface while the tool is saved instead of when it's launched.
package imagecheck

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/cyverse-de/app-exposer/imageinfo"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
)

// Codes for the ways an image can fail a check.
const (
	CodeInvalidImage             = "ERR_INVALID_IMAGE"
	CodeImageNotInRegistry       = "ERR_IMAGE_NOT_IN_REGISTRY"
	CodeImageNotFound            = "ERR_IMAGE_NOT_FOUND"
	CodeInvalidWorkingDirectory  = "ERR_INVALID_WORKING_DIRECTORY"
	CodeWorkingDirectoryMismatch = "ERR_WORKING_DIRECTORY_MISMATCH"
)

// Error is a check the image failed, as opposed to a failure to check it.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

func failed(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// AgentImage is an agent image that passed its check.
type AgentImage struct {
	Image            string `json:"image"`
	Digest           string `json:"digest"`
	WorkingDirectory string `json:"working_directory"`
}

// Checker checks images against the registry they're stored in.
type Checker struct {
	getter imageinfo.InfoGetter
}

// New returns a Checker that reads images through getter.
func New(getter imageinfo.InfoGetter) *Checker {
	return &Checker{getter: getter}
}

// CheckAgentImage resolves image, which names a tag rather than a digest, to
// its digest, and checks that workingDir is the image's WORKDIR: Substrate
// starts an agent there and can't change it, so its durable working directory
// has to be mounted there. An empty workingDir takes the image's WORKDIR. A
// failed check returns an *Error.
func (c *Checker) CheckAgentImage(ctx context.Context, image, workingDir string) (*AgentImage, error) {
	if workingDir != "" && !opapi.IsAgentWorkingDir(workingDir) {
		return nil, failed(CodeInvalidWorkingDirectory,
			"the working directory must be a clean absolute path other than /, not %q", workingDir)
	}
	if strings.Contains(image, "@") {
		return nil, failed(CodeInvalidImage,
			"give the image by tag, not digest; the check pins the digest: %q", image)
	}
	if !c.getter.IsInRepo(image) {
		return nil, failed(CodeImageNotInRegistry,
			"agent images must be stored in the DE's registry, and %q isn't", image)
	}
	project, name, tag, err := c.getter.RepoParts(image)
	if err != nil {
		return nil, failed(CodeInvalidImage, "%q isn't a valid image name: %v", image, err)
	}

	info, err := c.getter.GetInfo(ctx, project, name, tag)
	var notFound *imageinfo.NotFoundError
	if errors.As(err, &notFound) {
		return nil, failed(CodeImageNotFound, "image %q wasn't found in the registry", image)
	}
	if err != nil {
		return nil, fmt.Errorf("reading image %q from the registry: %w", image, err)
	}

	if !opapi.IsImageDigest(info.Digest) {
		return nil, fmt.Errorf("the registry reported %q as the digest of image %q, which isn't a sha256 digest", info.Digest, image)
	}

	// Docker reports an image without a WORKDIR as an empty one, which means /.
	imageDir := path.Clean("/" + info.WorkingDir)
	switch {
	case workingDir == "" && !opapi.IsAgentWorkingDir(imageDir):
		return nil, failed(CodeInvalidWorkingDirectory,
			"image %q has no usable WORKDIR; its Dockerfile must set one other than /", image)
	case workingDir == "":
		workingDir = imageDir
	case imageDir != workingDir:
		return nil, failed(CodeWorkingDirectoryMismatch,
			"the working directory %q doesn't match the image's WORKDIR %q", workingDir, imageDir)
	}

	return &AgentImage{Image: image, Digest: info.Digest, WorkingDirectory: workingDir}, nil
}
