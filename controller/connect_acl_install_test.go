package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A missing host before its first verified load cannot turn on legacy reach
// for an enabled gate. Disabling enforcement restores the legacy contract.
func TestContractGateRolloutWaitsForItsVerifiedHost(t *testing.T) {
	defer SetAclContractGate(nil)()
	host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
	t.Setenv(sidecarhost.ApiUrlEnvName, "https://api.example")
	t.Cleanup(server.Vault.PushSimpleResource(server.InternalGateCredentialFileName(server.InternalGateCallerConnect), []byte("bearer: missing")))

	disable := server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: false}\n")
	stop := InstallConnectAuthorization(t.Context(), host)
	if gate := ActiveAclContractGate(); gate != nil {
		t.Fatal("the disabled gate changed the legacy path")
	}
	stop()
	disable()
	t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: true}\n"))
	defer InstallConnectAuthorization(t.Context(), host)()
	gate := ActiveAclContractGate()
	if gate == nil {
		t.Fatal("the enabled gate selects legacy reach before the host is ready")
	}
	if verdict := gate.Decide(&sidecar.AclContractRequest{}, server.NowUtc()); verdict.Allowed() || verdict.Reason != sidecar.AclContractReasonHeadsUnknown {
		t.Fatalf("contract before the first state: %v", verdict)
	}
	if view := gate.PeerView(sidecar.NewId()); view.Listing != sidecar.AclPeerListingUnavailable {
		t.Fatalf("peer list before the first state: %v", view.Listing)
	}
}

// The tier fact beside api's local_store marker (owner decision of 2026-12-08; storage-community-gates, D-ACL-26):
// connect's source reads the network's tier from Postgres (model.AclGateCommunityTier), so api's marker for a
// Community network loads it as a local store, where the marker failed every load before. The marker for a Pro
// network, a misanswer, still fails the load. A network whose log api holds loads through the same source as before
// (TestConnectHostLoadsTheSignedProjectionFromTheInternalApi).
func TestConnectSourceReadsACommunityNetworkAsALocalStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		communityId := server.NewId()
		proId := server.NewId()
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             proId,
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: model.Gib,
			BalanceByteCount:      model.Gib,
			NetRevenue:            model.UsdToNanoCents(5),
			Paid:                  true,
			Pro:                   true,
		})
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
		source, err := newConnectAclGateApiSource(origin.URL, func() (string, error) { return bearer, nil })
		if err != nil {
			t.Fatal(err)
		}

		type gateLoad struct {
			networkId sidecar.Id
			err       error
		}
		loads := make(chan gateLoad, 16)
		gateSettings := sidecar.DefaultAclGateSettings()
		gateSettings.PollInterval = 0
		gateSettings.FailureBackoff = 0
		gateSettings.Log = sidecar.NewNoopLogger()
		gateSettings.OnLoad = func(networkId sidecar.Id, _ *bridge.AuthPin, err error) {
			select {
			case loads <- gateLoad{networkId: networkId, err: err}:
			default:
			}
		}
		cache := sidecar.NewAclGateCache(ctx, source, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), gateSettings)
		defer cache.Close()
		load := func(networkId server.Id) (sidecar.AclGateStatus, error) {
			t.Helper()
			cache.Changed(sidecar.Id(networkId))
			deadline := time.After(time.Minute)
			for {
				select {
				case load := <-loads:
					if load.networkId == sidecar.Id(networkId) {
						_, status := cache.State(sidecar.Id(networkId))
						return status, load.err
					}
				case <-deadline:
					t.Fatalf("the cache never loaded %s", networkId)
				}
			}
		}
		if status, err := load(communityId); err != nil || status != sidecar.AclGateLocalStore {
			t.Fatalf("the Community network: %v, %v", status, err)
		}
		if status, err := load(proId); !errors.Is(err, sidecar.ErrAclGateApiReply) || status == sidecar.AclGateLocalStore {
			t.Fatalf("the Pro network: %v, %v", status, err)
		}
	})
}
