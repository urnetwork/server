//go:build sidecar_pending

package controller

// The App Store Server API at a test's own endpoint.

import (
	"net/netip"
	"net/url"
	"testing"
)

// Directs the App Store Server API's client to a
// synthetic loopback endpoint in both environments. The client still signs its
// bearer with the apple.yml credentials, which the endpoint checks.
func Testing_UseAppleServerApi(t testing.TB, serverApiUrl string) func() {
	t.Helper()
	if !testing.Testing() {
		panic("the synthetic App Store Server API requires a test binary")
	}
	target, err := url.Parse(serverApiUrl)
	if err != nil {
		t.Fatal(err)
	}
	address, err := netip.ParseAddrPort(target.Host)
	if err != nil || !address.Addr().IsLoopback() || target.Scheme != "http" {
		t.Fatal("the App Store Server API test endpoint must be a local HTTP listener")
	}
	previous, previousSandbox := appleAppStoreServerApiBaseUrl, appleAppStoreServerApiSandboxBaseUrl
	appleAppStoreServerApiBaseUrl, appleAppStoreServerApiSandboxBaseUrl = serverApiUrl, serverApiUrl
	return func() {
		appleAppStoreServerApiBaseUrl, appleAppStoreServerApiSandboxBaseUrl = previous, previousSandbox
	}
}
