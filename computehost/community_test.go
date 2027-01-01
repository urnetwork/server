package computehost

// The broker's Community callers at T3 (D-CACL-9; owner decision 816; storage-compute-broker), on the test stack's
// Postgres and Redis: the block's local-store rule follows where the network's storage is,
// its own on Community and on Pro without a compute plan (DESIGN-COMPUTE.md §8.10), and its
// owner read names a personal network's admin_user_id and no one for a team or a network with no row; and the block's
// own auth state, built by newBlockEngine over the gate cache, rev/ and the owners, serves a Community network's svc-
// token as its client counting to the owner, refusing its budget raise approval_refused community, while a compute
// plan's network beside it keeps its projection's rule and fails closed with none loaded.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// A synthetic issuer and svc- signing pair. The verifier gets the pair through the same JWKS format as the block.
func installCommunityServiceTokenKeys(tb testing.TB) *oauth.ServiceTokenVerifier {
	tb.Helper()
	key := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService)
	tb.Cleanup(oauth.Testing_SetIssuer("https://auth.example"))
	tb.Cleanup(oauth.Testing_SetSignerKeys(key))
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
	model.AddTransferBalance(ctx, communityTestProBalance(networkId))
}

// Puts networkId on a compute plan, with the Pro its period adds.
func communityTestComputePlan(ctx context.Context, networkId server.Id, state sidecarmodel.ComputeTierState) {
	model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, state, server.NowUtc().Add(-time.Hour))
}

func communityTestProBalance(networkId server.Id) *model.TransferBalance {
	now := server.NowUtc()
	return &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	}
}

// api holds the log of networkId, a Pro network, from now on, as after an adoption. A binary that links no heads (MG2)
// takes every Pro network's log for api's by its plan alone, and keeps no row of it.
func communityTestHosted(tb testing.TB, ctx context.Context, networkId server.Id) {
	tb.Helper()
	if !server.SidecarMg2Linked() {
		return
	}
	chain := sha256.Sum256([]byte("a hosted head"))
	if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 3, chain[:], false); err != nil {
		tb.Fatal(err)
	}
}

// A free network is local and a Pro network is, until it takes a compute plan, whose log is api's in every state but
// ended, or our servers hold its log. A personal network's owner is its admin_user_id; a network with no row names none, and so does a team where
// this binary links its table.
func TestComputeHostCommunityLocalStoreAndOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		free := server.NewId()
		freeOwnerId := server.NewId()
		model.Testing_CreateNetwork(ctx, free, "community-free", freeOwnerId)
		pro := server.NewId()
		model.Testing_CreateNetwork(ctx, pro, "community-pro", server.NewId())
		communityTestPro(ctx, pro)
		hostedPro := server.NewId()
		model.Testing_CreateNetwork(ctx, hostedPro, "community-hosted-pro", server.NewId())
		communityTestPro(ctx, hostedPro)
		communityTestHosted(tb, ctx, hostedPro)

		if local, err := hostLocalStore(ctx, sidecar.Id(free)); !local || err != nil {
			tb.Fatalf("a free network: %v, %v", local, err)
		}
		if local, err := hostLocalStore(ctx, sidecar.Id(pro)); local != server.SidecarMgC1Linked() || err != nil {
			tb.Fatalf("a Pro network: %v, %v", local, err)
		}
		if local, err := hostLocalStore(ctx, sidecar.Id(hostedPro)); local || err != nil {
			tb.Fatalf("a Pro network whose log our servers hold: %v, %v", local, err)
		}
		if server.SidecarMgC1Linked() {
			for state := sidecarmodel.ComputeTierStateActive; state.Valid(); state += 1 {
				communityTestComputePlan(ctx, pro, state)
				if local, err := hostLocalStore(ctx, sidecar.Id(pro)); local != (state == sidecarmodel.ComputeTierStateEnded) || err != nil {
					tb.Fatalf("a compute plan %s: %v, %v", state, local, err)
				}
			}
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
// community, on Pro with a store of its own devices' as on Community; a free network with no row names no owner and is
// refused 403; and a Pro network whose log api holds, and whose proj/ did not load, stays 503.
func TestComputeBlockServesCommunityCallers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(tb.Context())
		defer cancel()
		verifier := installCommunityServiceTokenKeys(tb)
		community := server.NewId()
		ownerId := server.NewId()
		model.Testing_CreateNetwork(ctx, community, "community-block", ownerId)
		pro := server.NewId()
		model.Testing_CreateNetwork(ctx, pro, "community-block-pro", server.NewId())
		communityTestPro(ctx, pro)
		hosted := server.NewId()
		model.Testing_CreateNetwork(ctx, hosted, "community-block-hosted", server.NewId())
		communityTestPro(ctx, hosted)
		communityTestComputePlan(ctx, hosted, sidecarmodel.ComputeTierStateActive)
		hostedPro := server.NewId()
		model.Testing_CreateNetwork(ctx, hostedPro, "community-block-hosted-pro", server.NewId())
		communityTestPro(ctx, hostedPro)
		communityTestHosted(tb, ctx, hostedPro)
		team := server.NewId()
		model.Testing_CreateNetwork(ctx, team, "community-block-team", server.NewId())
		unknown := server.NewId()
		networks := []string{community.String(), pro.String(), hosted.String(), hostedPro.String(), team.String(), unknown.String()}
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

		warmCommunity := func(networkId server.Id) {
			tb.Helper()
			requireAnswer("the Community network before its load", networkId, http.StatusServiceUnavailable, "unavailable", "")
			awaitCommunityLoad(tb, gateLoads, sidecar.Id(networkId), "the gate cache's load")
			requireAnswer("the Community network before its owner's read", networkId, http.StatusServiceUnavailable, "unavailable", "")
			awaitCommunityLoad(tb, ownerLoads, sidecar.Id(networkId), "the owner's read")
			requireAnswer("the Community caller's raise", networkId, http.StatusForbidden, "approval_refused", "community")
		}
		warmCommunity(community)

		// The purchase has committed, but a broker on another process may still hold the free-tier cache entry.
		if tier := model.NetworkTierOf(ctx, community); tier != model.NetworkTierFree {
			tb.Fatalf("the initial Community tier: %v", tier)
		}
		balance := communityTestProBalance(community)
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddTransferBalanceInTx(ctx, tx, balance)
		})
		if server.SidecarMgC1Linked() {
			// Pro alone changes nothing at the broker: the network keeps its own storage
			requireAnswer("Pro bought beside a warm Community cache", community, http.StatusForbidden, "approval_refused", "community")
			communityTestComputePlan(ctx, community, sidecarmodel.ComputeTierStateActive)
		}
		requireAnswer("paid before the gate reload", community, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(community), "the failed hosted load")
		requireAnswer("paid without a hosted Genesis", community, http.StatusServiceUnavailable, "unavailable", "")
		if answer := hostCheckComputeTier(ctx, sidecar.Id(community), nil); answer != computeservice.ComputeAuthAllowed {
			tb.Fatalf("the paid tier did not confirm hosted authorization: %v", answer)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE balance_id = $1`, balance.BalanceId, server.NowUtc().Add(-time.Minute)))
		})
		communityTestComputePlan(ctx, community, sidecarmodel.ComputeTierStateEnded)
		if answer := hostCheckComputeTier(ctx, sidecar.Id(community), nil); answer != computeservice.ComputeAuthUnknown {
			tb.Fatalf("the lapsed tier confirmed hosted authorization: %v", answer)
		}
		requireAnswer("Community after the paid balance expires", community, http.StatusForbidden, "approval_refused", "community")

		if server.SidecarMg6Linked() {
			warmCommunity(team)
			// The conversion changes ownership while the network stays free and the old owner's cache is still warm.
			ownerOfRecord := server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_user (user_id, user_name, auth_type, credential_change_time)
					VALUES ($1, 'team', $2, now())
				`, ownerOfRecord, model.AuthTypeTeamOwnerOfRecord))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET admin_user_id = $2 WHERE network_id = $1`, team, ownerOfRecord))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, team))
			})
			requireAnswer("the warm network after Team conversion", team, http.StatusForbidden, "scope", "")
		}

		requireAnswer("a network with no row before its load", unknown, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(unknown), "the gate cache's load")
		requireAnswer("a network with no row before its owner's read", unknown, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, ownerLoads, sidecar.Id(unknown), "the owner's read")
		requireAnswer("a network with no row", unknown, http.StatusForbidden, "scope", "")

		if server.SidecarMgC1Linked() {
			warmCommunity(pro)
		}
		requireAnswer("the hosted network before its load", hosted, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(hosted), "the gate cache's load")
		requireAnswer("the hosted network with no projection", hosted, http.StatusServiceUnavailable, "unavailable", "")
		requireAnswer("the hosted Pro network before its load", hostedPro, http.StatusServiceUnavailable, "unavailable", "")
		awaitCommunityLoad(tb, gateLoads, sidecar.Id(hostedPro), "the gate cache's load")
		requireAnswer("the hosted Pro network with no projection", hostedPro, http.StatusServiceUnavailable, "unavailable", "")
	})
}

// A compute plan's network whose own devices still hold its log is local at the broker, and its calls count to its
// owner. A device enrolled on the plan alone makes it none, and once api holds the log it is hosted.
func TestComputeHostPlanBoughtWhileTheDevicesHoldTheLog(t *testing.T) {
	if !server.SidecarMgC1Linked() || !server.SidecarMg1Linked() {
		t.Skip("this binary links no compute plan or no identities")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		for _, before := range []bool{true, false} {
			networkId, ownerId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "plan-at-home-"+networkId.String(), ownerId)
			enrollTime := server.NowUtc()
			if before {
				enrollTime = enrollTime.Add(-3 * time.Hour)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, $4, 'active', $5)
				`, server.NewId(), networkId, []byte("broker-at-home-identity-key-0000"), model.SidecarIdentityAlgDouble, enrollTime))
			})
			communityTestPro(ctx, networkId)
			communityTestComputePlan(ctx, networkId, sidecarmodel.ComputeTierStateActive)
			wantOwner, wantHosted := computeservice.ComputeAuthUnknown, computeservice.ComputeAuthAllowed
			if before {
				wantOwner, wantHosted = computeservice.ComputeAuthAllowed, computeservice.ComputeAuthUnknown
			}
			owner := sidecar.Id(ownerId)
			if local, err := hostLocalStore(ctx, sidecar.Id(networkId)); local != before || err != nil {
				tb.Errorf("enrolled before the plan %t: local %t, %v", before, local, err)
			}
			if answer := hostCheckComputeTier(ctx, sidecar.Id(networkId), &owner); answer != wantOwner {
				tb.Errorf("enrolled before the plan %t: its owner's calls %v", before, answer)
			}
			if answer := hostCheckComputeTier(ctx, sidecar.Id(networkId), nil); answer != wantHosted {
				tb.Errorf("enrolled before the plan %t: a hosted policy %v", before, answer)
			}
			if !before {
				continue
			}
			stranger := sidecar.NewId()
			if answer := hostCheckComputeTier(ctx, sidecar.Id(networkId), &stranger); answer != computeservice.ComputeAuthDenied {
				tb.Errorf("another person as its owner: %v", answer)
			}
			if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 3, make([]byte, 32), false); err != nil {
				tb.Fatal(err)
			}
			if local, err := hostLocalStore(ctx, sidecar.Id(networkId)); local || err != nil {
				tb.Errorf("with its log here: local %t, %v", local, err)
			}
			if answer := hostCheckComputeTier(ctx, sidecar.Id(networkId), nil); answer != computeservice.ComputeAuthAllowed {
				tb.Errorf("with its log here: a hosted policy %v", answer)
			}
		}
	})
}
