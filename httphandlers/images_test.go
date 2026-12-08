package httphandlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/imagecheck"
	"github.com/cyverse-de/app-exposer/imageinfo"
	"github.com/labstack/echo/v4"
)

const imagesTestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// stubInfoGetter answers for every image in harbor.example.org's de project
// with a WORKDIR of /home/agent, unless it's told to fail.
type stubInfoGetter struct {
	err error
}

func (s stubInfoGetter) IsInRepo(repo string) bool {
	return strings.HasPrefix(repo, "harbor.example.org/")
}

func (s stubInfoGetter) RepoParts(repo string) (string, string, string, error) {
	return "de", "agent", "v1", nil
}

func (s stubInfoGetter) GetInfo(context.Context, string, string, string) (*imageinfo.ImageInfo, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &imageinfo.ImageInfo{Digest: imagesTestDigest, WorkingDir: "/home/agent"}, nil
}

func TestCheckAgentImageHandler(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		getterErr  error
		wantStatus int
		wantCode   string
		wantBody   string
	}{
		{name: "passes", body: `{"image":"harbor.example.org/de/agent:v1","working_directory":"/home/agent"}`,
			wantStatus: http.StatusOK,
			wantBody:   `{"image":"harbor.example.org/de/agent:v1","digest":"` + imagesTestDigest + `","working_directory":"/home/agent"}`},
		{name: "fails its check", body: `{"image":"harbor.example.org/de/agent:v1","working_directory":"/home/other"}`,
			wantStatus: http.StatusBadRequest, wantCode: imagecheck.CodeWorkingDirectoryMismatch},
		{name: "missing image", body: `{"image":"harbor.example.org/de/agent:v1","working_directory":"/home/agent"}`,
			getterErr:  &imageinfo.NotFoundError{Project: "de", Image: "agent", Reference: "v1"},
			wantStatus: http.StatusBadRequest, wantCode: imagecheck.CodeImageNotFound},
		{name: "registry failure", body: `{"image":"harbor.example.org/de/agent:v1","working_directory":"/home/agent"}`,
			getterErr: errors.New("connection refused"), wantStatus: http.StatusBadGateway},
		{name: "malformed body", body: `{"image":`, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(nil, nil, nil, nil, nil, imagecheck.New(stubInfoGetter{err: tt.getterErr}), 1)
			req := httptest.NewRequest(http.MethodPost, "/agent-images/check", strings.NewReader(tt.body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			err := h.CheckAgentImageHandler(echo.New().NewContext(req, rec))

			var errResp common.ErrorResponse
			var httpErr *echo.HTTPError
			switch {
			case errors.As(err, &errResp):
				// app-exposer's error handler answers an ErrorResponse with a 400.
				if tt.wantStatus != http.StatusBadRequest || errResp.ErrorCode != tt.wantCode {
					t.Errorf("got ErrorResponse %+v, want status %d code %q", errResp, tt.wantStatus, tt.wantCode)
				}
			case errors.As(err, &httpErr):
				if httpErr.Code != tt.wantStatus || tt.wantCode != "" {
					t.Errorf("got HTTPError %d, want status %d code %q", httpErr.Code, tt.wantStatus, tt.wantCode)
				}
			case err != nil:
				t.Fatalf("unexpected error %v", err)
			default:
				if rec.Code != tt.wantStatus || strings.TrimSpace(rec.Body.String()) != tt.wantBody {
					t.Errorf("got %d %s, want %d %s", rec.Code, rec.Body.String(), tt.wantStatus, tt.wantBody)
				}
			}
		})
	}
}
