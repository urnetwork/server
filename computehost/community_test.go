package computehost

// The broker's Community callers at T3 (D-CACL-9; owner decision 816; storage-compute-broker), on the test stack's
// Postgres and Redis: the block's local-store rule follows model's Community switch and the network's tier, and its
// owner read names a personal network's admin_user_id and no one for a team or a network with no row; and the block's
// own auth state, built by newBlockEngine over the gate cache, rev/ and the owners, serves a Community network's svc-
// token as its client counting to the owner, refusing its budget raise approval_refused community, while a Pro
// network beside it keeps its projection's rule and fails closed with none loaded.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// The test's issuer and svc- key in place of auth.yml's, and a verifier of that key, as the block's mounted jwks gives
// it.
func installCommunityServiceTokenKeys(tb testing.TB) *oauth.ServiceTokenVerifier {
	tb.Helper()
	key := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService)
	revocationKey := oauth.Testing_NewSignerKeyEs256(oauth.SignerKeySetService)
	tb.Cleanup(oauth.Testing_SetIssuer("https://auth.example"))
	tb.Cleanup(oauth.Testing_SetSignerKeys(key, revocationKey))
	verifier, err := oauth.NewServiceTokenVerifier(&oauth.PublicJwksDocument{
		Issuer: "https://auth.example",
		Keys:   oauth.PublicJwks(oauth.SignerKeySetService).Keys,
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(oauth.Testing_SetServiceTokenVerifier(verifier))
	return verifier
}

// Makes networkId Pro for a month from an hour ago, its tier refreshed.
func communityTestPro(ctx context.Context, networkId server.Id) {
	now := server.NowUtc()
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
	model.UpdateProNetwork(ctx, networkId)
}

// Off, no network is local; on, a free network is and a Pro network is not. A personal network's owner is its
// admin_user_id; a network with no row names none, and so does a team where this binary links its table.
func TestComputeHostCommunityLocalStoreAndOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		free := server.NewId()
		freeOwnerId := server.NewId()
		model.Testing_CreateNetwork(ctx, free, "community-free", freeOwnerId)
		pro := server.NewId()
		model.Testing_CreateNetwork(ctx, pro, "community-pro", server.NewId())
		communityTestPro(ctx, pro)

		tb.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false}))
		for _, networkId := range []server.Id{free, pro} {
			if local, err := hostLocalStore(ctx, sidecar.Id(networkId)); local || err != nil {
				tb.Fatalf("with the switch off %v is local %v, %v", networkId, local, err)
			}
		}
		model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})
		if local, err := hostLocalStore(ctx, sidecar.Id(free)); !local || err != nil {
			tb.Fatalf("a free network with the switch on: %v, %v", local, err)
		}
		if local, err := hostLocalStore(ctx, sidecar.Id(pro)); local || err != nil {
			tb.Fatalf("a Pro network with the switch on: %v, %v", local, err)
		}

		if ownerId, err := hostNetworkOwner(ctx, sidecar.Id(free)); err != nil || ownerId != sidecar.Id(freeOwnerId) {
			tb.Fatalf("a personal network's owner: %v, %v", ownerId, err)
		}
		if ownerId, err := hostNetworkOwner(ctx, sidecar.NewId()); !errors.Is(err, computeservice.ErrComputeNetworkOwnerNone) || ownerId != (sidecar.Id{}) {
			tb.Fatalf("a network with no row: %v, %v", ownerId, err)
		}
		if server.SidecarMg6Linked() {
			team := server.NewId()
			model.Testing_CreateNetwork(ctx, team, "community-team", server.NewId())
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, team))
			})
			if ownerId, err := hostNetworkOwner(ctx, sidecar.Id(team)); !errors.Is(err, computeservice.ErrComputeNetworkOwnerNone) || ownerId != (sidecar.Id{}) {
				tb.Fatalf("a team's owner of record: %v, %v", ownerId, err)
			}
		}
	})
}

// Waits for a load of networkId on loads, failing the test past hostTestStepTimeout.
func awaitCommunityLoad(tb testing.TB, loads chan sidecar.Id, networkId sidecar.Id, what string) {
	tb.Helper()
	guard := time.After(hostTestStepTimeout)
	for {
		select {
		case loaded := <-loads:
			if loaded == networkId {
				return
			}
		case <-guard:
			tb.Fatalf("%s of %v never landed", what, networkId)
		}
	}
}

// The block's own auth state at T3: a Community network's caller waits for the gate cache to mark it local and for
// its owner's read, answering 503 meanwhile, then reaches the raise route's gate, which refuses it approval_refused
// community; a free network with no row names no owner and is refused 403; and a Pro network, whose proj/ holds no log,
// stays 503.
func TestComputeBlockServesCommunityCallers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(tb.Context())
		defer cancel()
		verifier := installCommunityServiceTokenKeys(tb)
		tb.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
		community := server.NewId()
		ownerId := server.NewId()
		model.Testing_CreateNetwork(ctx, community, "community-block", ownerId)
		pro := server.NewId()
		model.Testing_CreateNetwork(ctx, pro, "community-block-pro", server.NewId())
		communityTestPro(ctx, pro)
		unknown := server.NewId()
		networks := []string{community.String(), pro.String(), unknown.String()}
		tb.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  compute: {enabled: true, networks: [" + strings.Join(networks, ", ") + "], percent: 0}\n"))

		gateLoads := make(chan sidecar.Id, 64)
		ownerLoads := make(chan sidecar.Id, 64)
		settings := DefaultHostSettings()
		gateSettings := *sidecar.DefaultAclGateSettings()
		gateSettings.PollInterval = 0
		gateSettings.FailureBackoff = 0
		gateSettings.OnLoad = func(networkId sidecar.Id, pin *bridge.AuthPin, err error) {
			select {
			case gateLoads <- networkId:
			default:
			}
		}
		settings.Compute.AclGate = &gateSettings
		settings.Owners.OnLoad = func(networkId sidecar.Id, err error) {
			select {
			case ownerLoads <- networkId:
			default:
			}
		}
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		clusters := &hostTestClusters{FakeBlobs: sidecartest.NewFakeBlobs(clock, nil, nil, nil)}
		engine := newBlockEngine(ctx, settings, &HostDeps{
			Clusters:      clusters,
			Clock:         clock,
			ServiceTokens: verifier,
			GroupLinked:   func(group computeservice.ComputeMigrationGroup) bool { return true },
			SecretFile:    func(name string) ([]byte, error) { return []byte("throwaway " + name), nil },
		})
		computeHost, ok := engine.(*Host)
		if !ok {
			tb.Fatalf("the block did not start: %T", engine)
		}
		defer computeHost.Close()

		raise := func(networkId server.Id) (int, string, string) {
			tb.Helper()
			sidecarId := server.NewId()
			token, _, err := oauth.MintServiceToken(&oauth.MintServiceTokenArgs{
				NetworkId: networkId,
				ClientId:  server.NewId(),
				SidecarId: &sidecarId,
				Audience:  computeservice.ComputeAudience,
			})
			if err != nil {
				tb.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "http://compute.example/v1/budget/raise", nil)
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Set(computeservice.ComputeIdempotencyKeyHeader, "effect-key-1")
			recorder := httptest.NewRecorder()
			computeHost.Handler().ServeHTTP(recorder, request)
			refusal := &struct {
				Code   string `json:"code"`
				Reason string `json:"reason"`
			}{}
			if err := json.Unmarshal(recorder.Body.Bytes(), refusal); err != nil {
				tb.Fatalf("the answer %d %q: %v", recorder.Code, recorder.Body.String(), err)
			}
			return recorder.Code, refusal.Code, refusal.Reason
		}
		requireAnswer := func(label string, networkId server.Id, status int, code string, reason string) {
			tb.Helper()
			if gotStatus, gotCode, gotReason := raise(networkId); gotStatus != status || gotCode != code || gotReason != reason {
				tb.Fatalf("%s: %d %s %s, want %d %s %s", label, gotStatus, gotCode, gotReason, status, code, reason)
			}
		}

		requireAnswer("the Community network before its load", community, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(community), "the gate cache's load")
		requireAnswer("the Community network before its owner's read", community, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, ownerLoads, sidecar.Id(community), "the owner's read")
		requireAnswer("the Community caller's raise", community, http.StatusForbidden, "approval_refused", "community")

		requireAnswer("a network with no row before its load", unknown, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(unknown), "the gate cache's load")
		requireAnswer("a network with no row before its owner's read", unknown, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, ownerLoads, sidecar.Id(unknown), "the owner's read")
		requireAnswer("a network with no row", unknown, http.StatusForbidden, "scope", "")

		requireAnswer("the Pro network before its load", pro, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(pro), "the gate cache's load")
		requireAnswer("the Pro network with no projection", pro, http.StatusServiceUnavailable, "unavailable", "")
	})
}
