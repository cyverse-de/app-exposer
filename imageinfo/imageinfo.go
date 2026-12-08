package imageinfo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// requestTimeout bounds each Harbor API call.
const requestTimeout = 30 * time.Second

// The platform whose image config is read when a reference names an image index.
const (
	indexOS           = "linux"
	indexArchitecture = "amd64"
)

const artifactTypeIndex = "IMAGE_INDEX"

// ImageInfo describes an image as Harbor reports it.
type ImageInfo struct {
	// Digest is the digest the reference resolved to; for an image index, the
	// index's own digest.
	Digest       string
	Architecture string
	Author       string
	Entrypoint   string
	Env          []string
	Labels       map[string]string
	WorkingDir   string
	Created      string
	OS           string
}

// NotFoundError means Harbor has no artifact for the reference.
type NotFoundError struct {
	Project   string
	Image     string
	Reference string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("image %s/%s:%s not found in the registry", e.Project, e.Image, e.Reference)
}

// HarborInfoGetter reads image information from a Harbor API.
type HarborInfoGetter struct {
	url    *url.URL
	auth   string
	client *http.Client
}

// InfoGetter reads image information from a registry.
type InfoGetter interface {
	GetInfo(ctx context.Context, project, image, reference string) (*ImageInfo, error)
	IsInRepo(repo string) bool
	RepoParts(repo string) (project, image, reference string, err error)
}

// NewHarborInfoGetter returns a HarborInfoGetter for the Harbor API at server,
// e.g. "https://harbor.cyverse.org/api/v2.0".
func NewHarborInfoGetter(server, user, password string) (*HarborInfoGetter, error) {
	harborURL, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	authString := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s:%s", user, password))
	return &HarborInfoGetter{
		url:    harborURL,
		auth:   authString,
		client: &http.Client{Timeout: requestTimeout},
	}, nil
}

// artifact is the part of Harbor's artifact response that ImageInfo needs.
type artifact struct {
	Digest     string `json:"digest"`
	Type       string `json:"type"`
	ExtraAttrs struct {
		Architecture string `json:"architecture"`
		Author       string `json:"author"`
		Config       struct {
			Entrypoint []string          `json:"Entrypoint"`
			WorkingDir string            `json:"WorkingDir"`
			Env        []string          `json:"Env"`
			Labels     map[string]string `json:"Labels"`
		} `json:"config"`
		OS      string `json:"os"`
		Created string `json:"created"`
	} `json:"extra_attrs"`
	References []struct {
		ChildDigest string `json:"child_digest"`
		Platform    struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	} `json:"references"`
}

// IsInRepo returns whether the provided repo names the configured registry's
// host. Does not hit the repo API.
func (h *HarborInfoGetter) IsInRepo(repo string) bool {
	host, _, found := strings.Cut(repo, "/")
	return found && host == h.url.Host
}

// RepoParts splits a repo such as "harbor.cyverse.org/de/url-import:latest"
// into its project, image and reference. The reference is the digest when
// there is one, then the tag, then "latest".
func (h *HarborInfoGetter) RepoParts(repo string) (project, image, reference string, err error) {
	parts := strings.SplitN(repo, "/", 3)
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("%s does not have enough fields", repo)
	}
	project = parts[1]
	reference = "latest"

	image, digest, hasDigest := strings.Cut(parts[2], "@")
	if i := strings.LastIndex(image, ":"); i >= 0 {
		reference = image[i+1:]
		image = image[:i]
	}
	if hasDigest {
		reference = digest
	}
	return project, image, reference, nil
}

// GetInfo retrieves an image's information from Harbor. For an image index it
// reads the config of the index's linux/amd64 image but reports the index's
// digest, which is what a pull by digest should use.
func (h *HarborInfoGetter) GetInfo(ctx context.Context, project, image, reference string) (*ImageInfo, error) {
	a, err := h.getArtifact(ctx, project, image, reference)
	if err != nil {
		return nil, err
	}
	digest := a.Digest
	if a.Type == artifactTypeIndex {
		child := ""
		for _, r := range a.References {
			if r.Platform.OS == indexOS && r.Platform.Architecture == indexArchitecture {
				child = r.ChildDigest
				break
			}
		}
		if child == "" {
			return nil, fmt.Errorf("image index %s/%s:%s has no %s/%s image", project, image, reference, indexOS, indexArchitecture)
		}
		if a, err = h.getArtifact(ctx, project, image, child); err != nil {
			return nil, err
		}
	}

	return &ImageInfo{
		Digest:       digest,
		Architecture: a.ExtraAttrs.Architecture,
		Author:       a.ExtraAttrs.Author,
		Entrypoint:   strings.Join(a.ExtraAttrs.Config.Entrypoint, " "),
		WorkingDir:   a.ExtraAttrs.Config.WorkingDir,
		Env:          a.ExtraAttrs.Config.Env,
		Labels:       a.ExtraAttrs.Config.Labels,
		Created:      a.ExtraAttrs.Created,
		OS:           a.ExtraAttrs.OS,
	}, nil
}

func (h *HarborInfoGetter) getArtifact(ctx context.Context, project, image, reference string) (*artifact, error) {
	// Harbor wants a repository name's slashes encoded twice. JoinPath takes
	// escaped segments, so the name is escaped twice before it.
	repository := url.PathEscape(url.PathEscape(image))
	endpoint := h.url.JoinPath("projects", project, "repositories", repository, "artifacts", reference)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	req.Header.Set("Authorization", "Basic "+h.auth)
	req.Header.Set("Accept", "application/json")

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error requesting %s from Harbor: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }() //nolint:errcheck // nothing to do with a close error on a read-only body

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, &NotFoundError{Project: project, Image: image, Reference: reference}
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("harbor returned %s for %s; the Harbor credentials may be wrong or Harbor may be unavailable", resp.Status, endpoint)
	}

	var a artifact
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return nil, fmt.Errorf("error decoding Harbor's response for %s: %w", endpoint, err)
	}
	return &a, nil
}
