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

// Each TLS 1.2 path, the only requests a connection of TLS 1.2 is answered
// for, is a POST route of the api by its exact pattern, and a counted path,
// so the version its sender negotiates shows; none is listed twice, and the
// App Store's notifications are among them, since Apple states only TLS 1.2
// or later. The browser sign-in callbacks and the x402 purchase are not, so a
// browser or buyer without TLS 1.3 gets no answer there.
func TestFrontTls12PathsAreCountedApiRoutes(t *testing.T) {
	routeIds := map[string]bool{}
	for _, route := range api.Routes() {
		routeIds[route.String()] = true
	}
	tlsSettings := connect.DefaultFrontServerSettings().Front.Tls
	countPaths := map[string]bool{}
	for _, countPath := range tlsSettings.VersionCountPaths {
		countPaths[countPath] = true
	}
	seenTls12Paths := map[string]bool{}
	for _, tls12Path := range tlsSettings.Tls12Paths {
		if seenTls12Paths[tls12Path] {
			t.Errorf("%s is listed twice", tls12Path)
		}
		seenTls12Paths[tls12Path] = true
		if !routeIds["POST ^"+tls12Path+"$"] {
			t.Errorf("%s is no POST route of the api", tls12Path)
		}
		if !countPaths[tls12Path] {
			t.Errorf("%s is not counted on its own", tls12Path)
		}
	}
	if !seenTls12Paths["/apple/notification"] {
		t.Error("the App Store's notifications are not answered over TLS 1.2")
	}
	for _, browserPath := range []string{"/auth/apple/callback", "/auth/google/callback", "/auth/microsoft/callback", "/x402/purchase"} {
		if seenTls12Paths[browserPath] {
			t.Errorf("%s is answered over TLS 1.2", browserPath)
		}
	}
}
