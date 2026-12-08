package imageinfo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestIsInRepo(t *testing.T) {
	tests := []struct {
		name string
		repo string
		want bool
	}{
		{name: "harbor repo", repo: "harbor.cyverse.org/de/url-import", want: true},
		{name: "other registry", repo: "docker.io/library/ubuntu", want: false},
		{name: "empty", repo: "", want: false},
		{name: "no path", repo: "harbor.cyverse.org", want: false},
		{name: "harbor host as a prefix of another host", repo: "harbor.cyverse.org.example.com/de/x", want: false},
		{name: "not a host", repo: "not-a-url/foo/bar", want: false},
	}
	h, err := NewHarborInfoGetter("https://harbor.cyverse.org/api/v2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := h.IsInRepo(tt.repo); got != tt.want {
				t.Errorf("IsInRepo(%q) = %v, want %v", tt.repo, got, tt.want)
			}
		})
	}
}

func TestRepoParts(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := []struct {
		name          string
		repo          string
		wantProject   string
		wantImage     string
		wantReference string
		wantErr       string
	}{
		{name: "tag", repo: "harbor.cyverse.org/de/url-import:v1.0",
			wantProject: "de", wantImage: "url-import", wantReference: "v1.0"},
		{name: "no tag", repo: "harbor.cyverse.org/de/url-import",
			wantProject: "de", wantImage: "url-import", wantReference: "latest"},
		{name: "nested repository", repo: "harbor.cyverse.org/de/tools/url-import:v1",
			wantProject: "de", wantImage: "tools/url-import", wantReference: "v1"},
		{name: "digest", repo: "harbor.cyverse.org/de/url-import@" + digest,
			wantProject: "de", wantImage: "url-import", wantReference: digest},
		{name: "tag and digest", repo: "harbor.cyverse.org/de/url-import:v1@" + digest,
			wantProject: "de", wantImage: "url-import", wantReference: digest},
		{name: "too few parts", repo: "harbor.cyverse.org/de",
			wantErr: "harbor.cyverse.org/de does not have enough fields"},
	}
	h, err := NewHarborInfoGetter("https://harbor.cyverse.org/api/v2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project, image, reference, err := h.RepoParts(tt.repo)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("RepoParts() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RepoParts() unexpected error = %v", err)
			}
			if project != tt.wantProject || image != tt.wantImage || reference != tt.wantReference {
				t.Errorf("RepoParts() = (%q, %q, %q), want (%q, %q, %q)",
					project, image, reference, tt.wantProject, tt.wantImage, tt.wantReference)
			}
		})
	}
}

const (
	indexDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	armDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	amdDigest   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	imageDigest = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func imageArtifact(digest, workingDir string) string {
	return fmt.Sprintf(`{"digest":%q,"type":"IMAGE","extra_attrs":{"architecture":"amd64","os":"linux",
		"config":{"Entrypoint":["/bin/agent","serve"],"WorkingDir":%q}}}`, digest, workingDir)
}

// fakeHarbor serves artifacts keyed by escaped request path.
func fakeHarbor(t *testing.T, artifacts map[string]string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic dXNlcjpwYXNz" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		body, ok := artifacts[r.URL.EscapedPath()]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGetInfo(t *testing.T) {
	const base = "/api/v2.0/projects/de/repositories/"
	artifacts := map[string]string{
		base + "agent/artifacts/v1":           imageArtifact(imageDigest, "/home/agent"),
		base + "tools%252Fagent/artifacts/v1": imageArtifact(imageDigest, "/work"),
		base + "multi/artifacts/v1":           `{"digest":"` + indexDigest + `","type":"IMAGE_INDEX","references":[{"child_digest":"` + armDigest + `","platform":{"os":"linux","architecture":"arm64"}},{"child_digest":"` + amdDigest + `","platform":{"os":"linux","architecture":"amd64"}}]}`,
		base + "multi/artifacts/" + amdDigest: imageArtifact(amdDigest, "/home/multi"),
		base + "armonly/artifacts/v1":         `{"digest":"` + indexDigest + `","type":"IMAGE_INDEX","references":[{"child_digest":"` + armDigest + `","platform":{"os":"linux","architecture":"arm64"}}]}`,
		base + "garbled/artifacts/v1":         `{"digest":`,
	}

	tests := []struct {
		name           string
		image          string
		status         int
		wantDigest     string
		wantWorkingDir string
		wantNotFound   bool
		wantErr        bool
	}{
		{name: "image", image: "agent", wantDigest: imageDigest, wantWorkingDir: "/home/agent"},
		{name: "nested repository", image: "tools/agent", wantDigest: imageDigest, wantWorkingDir: "/work"},
		{name: "index reports its own digest and amd64's config", image: "multi", wantDigest: indexDigest, wantWorkingDir: "/home/multi"},
		{name: "index without amd64", image: "armonly", wantErr: true},
		{name: "missing", image: "nope", wantNotFound: true},
		{name: "server error", image: "agent", status: http.StatusInternalServerError, wantErr: true},
		{name: "garbled body", image: "garbled", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeHarbor(t, artifacts, tt.status)
			h, err := NewHarborInfoGetter(srv.URL+"/api/v2.0", "user", "pass")
			if err != nil {
				t.Fatal(err)
			}
			info, err := h.GetInfo(context.Background(), "de", tt.image, "v1")
			var notFound *NotFoundError
			switch {
			case tt.wantNotFound:
				if !errors.As(err, &notFound) {
					t.Fatalf("GetInfo() error = %v, want a NotFoundError", err)
				}
				return
			case tt.wantErr:
				if err == nil || errors.As(err, &notFound) {
					t.Fatalf("GetInfo() error = %v, want a non-NotFound error", err)
				}
				return
			case err != nil:
				t.Fatalf("GetInfo() unexpected error = %v", err)
			}
			if info.Digest != tt.wantDigest || info.WorkingDir != tt.wantWorkingDir {
				t.Errorf("GetInfo() = (%s, %s), want (%s, %s)", info.Digest, info.WorkingDir, tt.wantDigest, tt.wantWorkingDir)
			}
			if info.Entrypoint != "/bin/agent serve" {
				t.Errorf("GetInfo() entrypoint = %q", info.Entrypoint)
			}
		})
	}
}

// Concurrent calls used to share one response struct; -race catches a regression.
func TestGetInfoConcurrent(t *testing.T) {
	const base = "/api/v2.0/projects/de/repositories/"
	srv := fakeHarbor(t, map[string]string{
		base + "a/artifacts/v1": imageArtifact(imageDigest, "/a"),
		base + "b/artifacts/v1": imageArtifact(amdDigest, "/b"),
	}, 0)
	h, err := NewHarborInfoGetter(srv.URL+"/api/v2.0", "user", "pass")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 20 {
		image, wantDir := "a", "/a"
		if i%2 == 1 {
			image, wantDir = "b", "/b"
		}
		wg.Go(func() {
			info, err := h.GetInfo(context.Background(), "de", image, "v1")
			if err != nil {
				t.Error(err)
				return
			}
			if info.WorkingDir != wantDir {
				t.Errorf("GetInfo(%s) working dir = %s, want %s", image, info.WorkingDir, wantDir)
			}
		})
	}
	wg.Wait()
}
