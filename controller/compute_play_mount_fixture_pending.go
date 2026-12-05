//go:build sidecar_pending

package controller

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"testing"

	"github.com/urnetwork/server"
)

// Testing_UseComputePlayFixture directs the two mounted Play paths to synthetic
// loopback endpoints. The production handlers still validate verified claims
// against their configured publisher and audience.
func Testing_UseComputePlayFixture(t testing.TB, publisherUrl string, tokenInfoUrl string, packageName string, token string) func() {
	t.Helper()
	if !testing.Testing() {
		panic("the synthetic Play adapter requires a test binary")
	}
	parseLoopback := func(raw string) *url.URL {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		address, err := netip.ParseAddrPort(target.Host)
		if err != nil || !address.Addr().IsLoopback() || target.Scheme != "http" {
			t.Fatal("the Play test endpoints must be local HTTP listeners")
		}
		return target
	}
	parseLoopback(publisherUrl)
	tokenInfo := parseLoopback(tokenInfoUrl)
	previousBaseUrl, previousPackageName := playPublisherApiBaseUrl, playPackageNameFunc
	previousAuth, previousClaims := playAuthHeaderFunc, playIdTokenClaims
	previousStore := computePlayStoreProcess
	playPublisherApiBaseUrl = publisherUrl
	playPackageNameFunc = func() string { return packageName }
	playAuthHeaderFunc = func(_ context.Context, header http.Header) {
		header.Set("Authorization", "Bearer "+token)
	}
	playIdTokenClaims = func(ctx context.Context, idToken string) (map[string]any, error) {
		target := *tokenInfo
		query := target.Query()
		query.Set("id_token", idToken)
		target.RawQuery = query.Encode()
		return server.HttpGetRequireStatusOk(ctx, target.String(), server.NoCustomHeaders, server.ResponseJsonObject[map[string]any])
	}
	store := NewComputePlayStore(nil, nil, nil)
	computePlayStoreProcess = func() *ComputePlayStore { return store }
	return func() {
		computePlayStoreProcess = previousStore
		playIdTokenClaims = previousClaims
		playAuthHeaderFunc = previousAuth
		playPackageNameFunc = previousPackageName
		playPublisherApiBaseUrl = previousBaseUrl
	}
}
