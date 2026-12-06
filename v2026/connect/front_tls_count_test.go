package connect_test

// The paths the front counts on its own by TLS version
// (DefaultFrontServerSettings) are the api's routes, so a renamed route
// can't leave its sender counted under other unnoticed.

import (
	"testing"

	"github.com/urnetwork/server/v2026/api"
	"github.com/urnetwork/server/v2026/connect"
)

// Each counted path is a POST or GET route of the api, by its exact pattern,
// and none is counted twice.
func TestFrontTlsVersionCountPathsAreApiRoutes(t *testing.T) {
	routeIds := map[string]bool{}
	for _, route := range api.Routes() {
		routeIds[route.String()] = true
	}
	countPaths := connect.DefaultFrontServerSettings().Front.Tls.VersionCountPaths
	if len(countPaths) == 0 {
		t.Fatal("no path is counted on its own")
	}
	seenCountPaths := map[string]bool{}
	for _, countPath := range countPaths {
		if seenCountPaths[countPath] {
			t.Errorf("%s is counted twice", countPath)
		}
		seenCountPaths[countPath] = true
		if !routeIds["POST ^"+countPath+"$"] && !routeIds["GET ^"+countPath+"$"] {
			t.Errorf("%s is no route of the api", countPath)
		}
	}
}
