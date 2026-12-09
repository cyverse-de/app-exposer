package v1

import (
	"context"
	"regexp"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// TestOpenAPIDocument validates openapi.yaml and checks that every route the
// Go code shares with servers and clients is documented.
func TestOpenAPIDocument(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromData(OpenAPI)
	if err != nil {
		t.Fatalf("loading openapi.yaml: %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("openapi.yaml is invalid: %v", err)
	}

	echoParam := regexp.MustCompile(`:([a-z-]+)`)
	toOpenAPI := func(route string) string { return echoParam.ReplaceAllString(route, "{$1}") }

	routes := []string{RouteInfo, RouteCapacity, RouteAnalyses, RouteAnalysis, RouteImageCache, RouteImageCacheRefresh, RouteImageCacheEntry}
	for _, sub := range []string{
		RouteSaveAndExit, RouteDownloadInputFiles, RouteSaveOutputFiles, RouteSuspend, RouteResume, RouteResumeHold,
		RouteURLReady, RoutePermissions, RouteSessions, RouteLogoutUser, RouteLogs, RouteInstances,
	} {
		routes = append(routes, RouteAnalysis+sub)
	}
	for _, r := range routes {
		if doc.Paths.Find(toOpenAPI(r)) == nil {
			t.Errorf("route %s is not documented in openapi.yaml", r)
		}
	}
	if got, want := doc.Paths.Len(), len(routes); got != want {
		t.Errorf("openapi.yaml documents %d paths but the Go routes define %d", got, want)
	}
}
