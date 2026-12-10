// The smtpedge block's main: it scrubs its logs before anything can log, reads api's and the sockets service's
// base URLs from the block's environment, and confirms api's local_store marker with its quota's tier. What the host
// does is smtpedgehost's tests.

package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// The block's main scrubs its logs before anything can log, as every sidecar block's does.
func TestMainScrubsLogsFirst(t *testing.T) {
	if err := sidecarhost.CheckMainScrubsLogsFirst("main.go"); err != nil {
		t.Fatal(err)
	}
}

// A deployed block is given api's base URL in its environment, $UR_API_URL, from smtpedge.yml's env_vars, which
// -api_url reads as its default (sidecarhost.ServiceUrlFlag).
func TestApiUrlFlagDefaultsToTheBlocksEnvironment(t *testing.T) {
	if err := sidecarhost.CheckServiceUrlFlag(flag.CommandLine, "api_url", sidecarhost.ApiUrlEnvName); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sidecarhost.ApiUrlEnvName, "https://api.example.com")
	if apiUrl.Url() != "https://api.example.com" {
		t.Fatalf("-api_url reads %q", apiUrl.Url())
	}
}

// A deployed block is given the sockets service's base URL in its environment, $UR_SOCKETS_URL, from smtpedge.yml's
// env_vars, which -sockets_url reads as its default (sidecarhost.ServiceUrlFlag).
func TestSocketsUrlFlagDefaultsToTheBlocksEnvironment(t *testing.T) {
	if err := sidecarhost.CheckServiceUrlFlag(flag.CommandLine, "sockets_url", sidecarhost.SocketsUrlEnvName); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sidecarhost.SocketsUrlEnvName, "https://sockets.example.com")
	if socketsUrl.Url() != "https://sockets.example.com" {
		t.Fatalf("-sockets_url reads %q", socketsUrl.Url())
	}
}

// A quota whose limits name each network's tier, and fail for any other network.
type tierTestQuota struct {
	sidecar.Quota
	tiers map[connect.Id]string
}

func (self tierTestQuota) Limits(ctx context.Context, networkId connect.Id) (*sidecar.QuotaLimits, error) {
	tier, ok := self.tiers[networkId]
	if !ok {
		return nil, errors.New("no limits for the network")
	}
	return &sidecar.QuotaLimits{Tier: tier, Limits: map[string]int64{}}, nil
}

// The send authorization source confirms api's local_store marker with the block's quota (owner decision of
// 2026-12-08; storage-community-gates, D-ACL-26): a network whose limits name Community answers a local store, where
// the marker failed every load before; one whose limits name Pro, whose limits fail, or with no quota, fails the load.
func TestSendAuthorizationSourceConfirmsTheMarkerWithTheQuotasTier(t *testing.T) {
	ctx := t.Context()
	bearer := "a test bearer"
	// api's marker for every network, as it answers a Community network's
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bearer {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"` + model.ConfigLogCodeLocalStore + `","error":"The network's log is held by its local store."}`))
	}))
	defer origin.Close()
	communityId, proId, unreadId := sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
	quota := tierTestQuota{tiers: map[connect.Id]string{
		connect.Id(communityId): string(model.NetworkTierFree),
		connect.Id(proId):       string(model.NetworkTierPro),
	}}
	source, err := newSendAuthorizationSource(origin.URL, bearer, quota)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Genesis(ctx, communityId); !errors.Is(err, sidecar.ErrAclGateLocalStore) {
		t.Fatalf("Community: %v", err)
	}
	if _, err := source.Entries(ctx, communityId, nil); !errors.Is(err, sidecar.ErrAclGateLocalStore) {
		t.Fatalf("Community's entries: %v", err)
	}
	if _, err := source.Genesis(ctx, proId); !errors.Is(err, sidecar.ErrAclGateApiReply) || errors.Is(err, sidecar.ErrAclGateLocalStore) {
		t.Fatalf("Pro: %v", err)
	}
	if _, err := source.Genesis(ctx, unreadId); err == nil || errors.Is(err, sidecar.ErrAclGateLocalStore) {
		t.Fatalf("limits that fail: %v", err)
	}
	noQuota, err := newSendAuthorizationSource(origin.URL, bearer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noQuota.Genesis(ctx, communityId); err == nil || errors.Is(err, sidecar.ErrAclGateLocalStore) {
		t.Fatalf("no quota: %v", err)
	}
}
