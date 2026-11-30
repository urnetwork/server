//go:build sidecar_pending

package controller

// QD-1421's egress windows at CreateContract (owner decision 797; DESIGN.md 20.8, 8.10; FETCH-M13-01): a declared
// no-egress sidecar's window minted for its compute tools takes a Public contract, while the sidecar's own client and its
// bridge window, which inherit the declaration, are refused as no permission. The clients are minted through
// model.AuthNetworkClient as production mints them. MG0 holds the owner row, so this runs under -tags sidecar_pending,
// through .stack/server-test.sh.

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Mints a client with args as caller, requiring that it succeeds.
func testingEgressMint(t testing.TB, caller *session.ClientSession, args *model.AuthNetworkClientArgs) *model.AuthNetworkClientResult {
	t.Helper()
	result, err := model.AuthNetworkClient(args, caller)
	if err != nil {
		t.Fatal(err)
	}
	if result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("auth-client = %+v, error = %+v", result, result.Error)
	}
	return result
}

func TestEgressWindowGetsPublicContract(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		if !server.SidecarMg0Linked() {
			t.Fatal("a pending build does not link MG0")
		}
		sidecarNetwork, providerNetwork, userId := server.NewId(), server.NewId(), server.NewId()
		networkName := "egress-window-" + sidecarNetwork.String()
		model.Testing_CreateNetwork(ctx, sidecarNetwork, networkName, userId)
		model.Testing_CreateNetwork(ctx, providerNetwork, "egress-provider-"+providerNetwork.String(), server.NewId())
		t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", sidecarNetwork)))
		server.Raise(model.AddBasicTransferBalance(ctx, sidecarNetwork, 64*1024*1024, server.NowUtc(), server.NowUtc().Add(time.Hour)))

		root := session.NewLocalClientSession(ctx, "192.0.2.1:1", session.NewByJwt(sidecarNetwork, userId, networkName, false, false))
		t.Cleanup(root.Cancel)
		sidecar := testingEgressMint(t, root, &model.AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		byJwt, err := session.ParseByJwt(ctx, *sidecar.ByClientJwt)
		if err != nil {
			t.Fatal(err)
		}
		sidecarSession := session.NewLocalClientSession(ctx, "192.0.2.2:1", byJwt)
		t.Cleanup(sidecarSession.Cancel)
		bridge := testingEgressMint(t, sidecarSession, &model.AuthNetworkClientArgs{
			SourceClientId: sidecar.ClientId, Description: "ur bridge link", DeviceSpec: "ur-bridge", DeclaresNoEgress: true,
		})
		egress := testingEgressMint(t, sidecarSession, &model.AuthNetworkClientArgs{
			SourceClientId: sidecar.ClientId, Description: "ur egress", DeviceSpec: "ur-egress", EgressWindow: true,
		})
		provider := testingDeclaredClient(t, ctx, providerNetwork, false, false)
		model.SetProvide(ctx, provider, map[model.ProvideMode][]byte{model.ProvideModePublic: bytes.Repeat([]byte{42}, 32)})

		for _, c := range []struct {
			name     string
			clientId server.Id
		}{
			{name: "the sidecar's own client", clientId: *sidecar.ClientId},
			{name: "its bridge window", clientId: *bridge.ClientId},
		} {
			result := testingCreateContractResult(t, ctx, c.clientId, provider)
			if result.Contract != nil || result.Error == nil || *result.Error != protocol.ContractError_NoPermission {
				t.Errorf("%s got %+v", c.name, result)
			}
		}
		result := testingCreateContractResult(t, ctx, *egress.ClientId, provider)
		if result.Error != nil && *result.Error == protocol.ContractError_NoPermission {
			t.Fatalf("the egress window was refused: %+v", result)
		}
	})
}
