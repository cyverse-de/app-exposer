package imagecheck

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cyverse-de/app-exposer/imageinfo"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// newTestChecker returns a Checker over a fake Harbor and the registry host
// that images must name.
func newTestChecker(t *testing.T) (*Checker, string) {
	t.Helper()
	artifacts := map[string]string{
		"agent":     fmt.Sprintf(`{"digest":%q,"type":"IMAGE","extra_attrs":{"config":{"WorkingDir":"/home/agent"}}}`, testDigest),
		"slashed":   fmt.Sprintf(`{"digest":%q,"type":"IMAGE","extra_attrs":{"config":{"WorkingDir":"/home/agent/"}}}`, testDigest),
		"noworkdir": fmt.Sprintf(`{"digest":%q,"type":"IMAGE","extra_attrs":{"config":{}}}`, testDigest),
		"nodigest":  `{"type":"IMAGE","extra_attrs":{"config":{"WorkingDir":"/home/agent"}}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v2.0/projects/de/repositories/")
		repo, _, _ := strings.Cut(name, "/artifacts/")
		switch body, ok := artifacts[repo]; {
		case repo == "broken":
			w.WriteHeader(http.StatusInternalServerError)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)

	getter, err := imageinfo.NewHarborInfoGetter(srv.URL+"/api/v2.0", "user", "pass")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return New(getter), u.Host
}

func TestCheckAgentImage(t *testing.T) {
	checker, host := newTestChecker(t)

	tests := []struct {
		name           string
		image          string
		workingDir     string
		wantCode       string
		wantErr        bool
		wantWorkingDir string
	}{
		{name: "matching WORKDIR", image: host + "/de/agent:v1", workingDir: "/home/agent"},
		{name: "WORKDIR with a trailing slash", image: host + "/de/slashed:v1", workingDir: "/home/agent"},
		{name: "working dir from the image", image: host + "/de/agent:v1", workingDir: "",
			wantWorkingDir: "/home/agent"},
		{name: "working dir from an image without a WORKDIR", image: host + "/de/noworkdir:v1", workingDir: "",
			wantCode: CodeInvalidWorkingDirectory},
		{name: "WORKDIR mismatch", image: host + "/de/agent:v1", workingDir: "/home/other",
			wantCode: CodeWorkingDirectoryMismatch},
		{name: "image without a WORKDIR", image: host + "/de/noworkdir:v1", workingDir: "/home/agent",
			wantCode: CodeWorkingDirectoryMismatch},
		{name: "relative working dir", image: host + "/de/agent:v1", workingDir: "home/agent",
			wantCode: CodeInvalidWorkingDirectory},
		{name: "root working dir", image: host + "/de/agent:v1", workingDir: "/",
			wantCode: CodeInvalidWorkingDirectory},
		{name: "unclean working dir", image: host + "/de/agent:v1", workingDir: "/home/agent/",
			wantCode: CodeInvalidWorkingDirectory},
		{name: "image by digest", image: host + "/de/agent@" + testDigest, workingDir: "/home/agent",
			wantCode: CodeInvalidImage},
		{name: "another registry", image: "docker.io/library/agent:v1", workingDir: "/home/agent",
			wantCode: CodeImageNotInRegistry},
		{name: "too few fields", image: host + "/agent", workingDir: "/home/agent",
			wantCode: CodeInvalidImage},
		{name: "missing image", image: host + "/de/nope:v1", workingDir: "/home/agent",
			wantCode: CodeImageNotFound},
		{name: "registry failure", image: host + "/de/broken:v1", workingDir: "/home/agent",
			wantErr: true},
		{name: "registry reports no digest", image: host + "/de/nodigest:v1", workingDir: "/home/agent",
			wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := checker.CheckAgentImage(context.Background(), tt.image, tt.workingDir)
			var failed *Error
			switch {
			case tt.wantCode != "":
				if !errors.As(err, &failed) || failed.Code != tt.wantCode {
					t.Fatalf("CheckAgentImage() error = %v, want code %s", err, tt.wantCode)
				}
				return
			case tt.wantErr:
				if err == nil || errors.As(err, &failed) {
					t.Fatalf("CheckAgentImage() error = %v, want a failure to check", err)
				}
				return
			case err != nil:
				t.Fatalf("CheckAgentImage() unexpected error = %v", err)
			}
			wantDir := tt.workingDir
			if tt.wantWorkingDir != "" {
				wantDir = tt.wantWorkingDir
			}
			want := AgentImage{Image: tt.image, Digest: testDigest, WorkingDirectory: wantDir}
			if *got != want {
				t.Errorf("CheckAgentImage() = %+v, want %+v", *got, want)
			}
		})
	}
}
